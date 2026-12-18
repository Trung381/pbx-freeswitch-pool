package main

// Minimal read-only ESL (FreeSWITCH event socket) client.
//
// Scope: open TCP to freeswitch-host:8021, authenticate with ClueCon, run
// `api sofia status` and `api sofia status gateway external::<name>` for
// each gateway the caller is allowed to see, close. Only read-only
// commands cross the wire; no bgapi / no sendevent / no subscribe.
//
// Why two commands: `sofia status` alone returns State but NOT Status/Ping.
// For an IP-authenticated gateway (register=false) the State is always
// NOREG — that is not "down", it is "we don't register, we're IP-auth".
// The real liveness signal on those gateways is OPTIONS ping, which only
// shows up in `sofia status gateway <name>` as the Status / PingState /
// PingTime fields. So the badge is computed from both outputs together,
// and the UI tooltip shows the raw numbers so an operator can tell.
//
// Trunk status endpoint:
//   GET /api/tenants/:id/trunks/status
// Output: one record per allowed gateway with the badge + the fields the
// SPA renders in its tooltip.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type eslClient struct {
	host, port, password string
}

func newESL() *eslClient {
	return &eslClient{
		host:     envDefault("ESL_HOST", "freeswitch-host"),
		port:     envDefault("ESL_PORT", "8021"),
		password: envDefault("ESL_PASSWORD", "ClueCon"),
	}
}

// api runs a single `api …` command and returns the body after the
// `api/response` header. Caller keeps the connection for one command.
func (c *eslClient) api(cmd string) (string, error) {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(c.host, c.port), 3*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)

	if _, err := readUntilBlank(br); err != nil {
		return "", err
	}
	if _, err := fmt.Fprintf(conn, "auth %s\n\n", c.password); err != nil {
		return "", err
	}
	hdr, err := readUntilBlank(br)
	if err != nil {
		return "", err
	}
	if !strings.Contains(hdr, "+OK") {
		return "", errors.New("esl auth failed: " + strings.TrimSpace(hdr))
	}
	if _, err := fmt.Fprintf(conn, "api %s\n\n", cmd); err != nil {
		return "", err
	}
	hdr, err = readUntilBlank(br)
	if err != nil {
		return "", err
	}
	n := parseContentLength(hdr)
	if n <= 0 {
		return "", nil
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(br, body); err != nil {
		return "", err
	}
	return string(body), nil
}

func readUntilBlank(r *bufio.Reader) (string, error) {
	b := strings.Builder{}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return b.String(), err
		}
		if line == "\n" || line == "\r\n" {
			return b.String(), nil
		}
		b.WriteString(line)
	}
}

func parseContentLength(header string) int {
	for _, l := range strings.Split(header, "\n") {
		if strings.HasPrefix(strings.ToLower(l), "content-length:") {
			var n int
			_, _ = fmt.Sscanf(strings.TrimSpace(l[len("content-length:"):]), "%d", &n)
			return n
		}
	}
	return 0
}

// ---- gateway list parsing from `sofia status` -----------------------------

type gatewayRow struct {
	Gateway string
	Profile string
	Data    string
	State   string // the one and only field this first pass gives us
}

func parseSofiaStatus(out string) []gatewayRow {
	rows := []gatewayRow{}
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "=") || strings.HasPrefix(l, "-") {
			continue
		}
		fields := strings.Fields(l)
		if len(fields) < 4 || fields[1] != "gateway" {
			continue
		}
		gw := fields[0]
		prof := ""
		if i := strings.Index(gw, "::"); i >= 0 {
			prof = gw[:i]
			gw = gw[i+2:]
		}
		rows = append(rows, gatewayRow{
			Gateway: gw, Profile: prof,
			Data: fields[2], State: strings.Join(fields[3:], " "),
		})
	}
	return rows
}

// ---- detail parsing from `sofia status gateway external::<name>` ---------

// gatewayDetail is a strict subset of the fields sofia prints — the ones
// that drive the badge.
type gatewayDetail struct {
	Name          string
	Profile       string
	State         string // REGED, NOREG, TRYING, FAIL_WAIT, ...
	Status        string // UP, DOWN, "" if not present
	HasPing       bool   // true if PingFreq > 0
	PingFreq      int
	PingTimeMS    float64
	PingState     string // raw "x/y/z"
	UptimeSec     int64
	CallsIn       int64
	CallsOut      int64
	FailedCallsIn int64
	FailedCallsOut int64
	Register      bool   // password != "no" — a weak proxy; Register is a param name, not in status
	Raw           map[string]string
}

func parseGatewayDetail(out string) *gatewayDetail {
	d := &gatewayDetail{Raw: map[string]string{}}
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "=") {
			continue
		}
		// Lines look like  "Name\t\tt3_demo_trunk_1" or "PingTime\t3.40".
		idx := strings.IndexAny(l, "\t ")
		if idx < 0 {
			continue
		}
		key := strings.TrimSpace(l[:idx])
		val := strings.TrimSpace(l[idx:])
		d.Raw[key] = val
		switch key {
		case "Name":
			d.Name = val
		case "Profile":
			d.Profile = val
		case "State":
			d.State = val
		case "Status":
			d.Status = val
		case "PingFreq":
			n, _ := strconv.Atoi(val)
			d.PingFreq = n
			if n > 0 {
				d.HasPing = true
			}
		case "PingTime":
			f, _ := strconv.ParseFloat(val, 64)
			d.PingTimeMS = f
		case "PingState":
			d.PingState = val
		case "Uptime":
			// "347199s"
			if strings.HasSuffix(val, "s") {
				n, _ := strconv.ParseInt(val[:len(val)-1], 10, 64)
				d.UptimeSec = n
			}
		case "CallsIN":
			d.CallsIn, _ = strconv.ParseInt(val, 10, 64)
		case "CallsOUT":
			d.CallsOut, _ = strconv.ParseInt(val, 10, 64)
		case "FailedCallsIN":
			d.FailedCallsIn, _ = strconv.ParseInt(val, 10, 64)
		case "FailedCallsOUT":
			d.FailedCallsOut, _ = strconv.ParseInt(val, 10, 64)
		}
	}
	if d.Name == "" && d.State == "" {
		return nil
	}
	return d
}

// ---- badge computation ---------------------------------------------------
//
// Precedence:
//   up      — Status=UP or State=REGED           (truly healthy)
//   trying  — State=TRYING + no failed calls yet (transient initial)
//   down    — Status=DOWN with ping configured   (ping fails, real fail)
//   down    — State=FAIL_WAIT                    (last ping failed, retrying later)
//   unreg   — State=NOREG + no ping configured   (IP-auth, no liveness probe)
//   unknown — everything else
type badgeResult struct {
	Badge  string
	Reason string
}

func classifyBadge(d *gatewayDetail) badgeResult {
	s := strings.ToUpper(strings.TrimSpace(d.State))
	st := strings.ToUpper(strings.TrimSpace(d.Status))
	switch {
	case st == "UP" || strings.HasPrefix(s, "REGED"):
		why := "registered"
		if st == "UP" && !strings.HasPrefix(s, "REGED") {
			why = fmt.Sprintf("IP-auth, ping UP (%.2fms, every %ds)", d.PingTimeMS, d.PingFreq)
		}
		return badgeResult{Badge: "up", Reason: why}
	case strings.HasPrefix(s, "FAIL"):
		return badgeResult{Badge: "down", Reason: "ping failing — " + d.State}
	case strings.HasPrefix(s, "TRYING"):
		// A fresh gateway that hasn't completed its first ping yet.
		if d.FailedCallsOut == 0 && d.UptimeSec == 0 {
			return badgeResult{Badge: "trying", Reason: "first ping pending"}
		}
		return badgeResult{Badge: "down", Reason: "stuck in TRYING with failed calls"}
	case strings.HasPrefix(st, "DOWN") && d.HasPing:
		return badgeResult{Badge: "down", Reason: fmt.Sprintf(
			"ping DOWN (last PingState %s)", d.PingState)}
	case strings.HasPrefix(s, "NOREG") && !d.HasPing:
		return badgeResult{Badge: "unreg",
			Reason: "IP-auth, no OPTIONS ping configured — liveness unknown"}
	}
	return badgeResult{Badge: "unknown", Reason: fmt.Sprintf("state %q status %q", d.State, d.Status)}
}

// ---- cache ---------------------------------------------------------------

type statusCacheEntry struct {
	details map[string]*gatewayDetail
	at      time.Time
}

var (
	cacheMu    sync.Mutex
	cacheEntry statusCacheEntry
	cacheTTL   = 5 * time.Second
)

// snapshotGateways returns a name -> detail map for EVERY gateway on the
// `external` profile, fetched from FS at most once per cacheTTL. Response-
// level role filtering happens in the handler, not here; caching the full
// set keeps the cache sound across callers with different allow-lists.
func snapshotGateways() (map[string]*gatewayDetail, error) {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	if time.Since(cacheEntry.at) < cacheTTL && cacheEntry.details != nil {
		return cacheEntry.details, nil
	}
	esl := newESL()
	listOut, err := esl.api("sofia status")
	if err != nil {
		return nil, err
	}
	rows := parseSofiaStatus(listOut)
	out := map[string]*gatewayDetail{}
	for _, r := range rows {
		detailOut, err := esl.api("sofia status gateway " + r.Profile + "::" + r.Gateway)
		if err != nil {
			out[r.Gateway] = &gatewayDetail{
				Name: r.Gateway, Profile: r.Profile, State: r.State,
			}
			continue
		}
		d := parseGatewayDetail(detailOut)
		if d != nil {
			if d.Name == "" {
				d.Name = r.Gateway
			}
			if d.Profile == "" {
				d.Profile = r.Profile
			}
			out[r.Gateway] = d
		}
	}
	cacheEntry = statusCacheEntry{details: out, at: time.Now()}
	return out, nil
}

// ---- HTTP handler --------------------------------------------------------

func (s *server) tenantTrunkStatus(w http.ResponseWriter, r *http.Request, tenantID int, se *session) {
	allowed, err := s.allowedGatewaysForTenant(r, tenantID, se)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	rows, err := snapshotGateways()
	if err != nil {
		writeErr(w, http.StatusBadGateway, "esl: "+err.Error())
		return
	}
	out := []map[string]any{}
	for name, d := range rows {
		// Extra belt-and-braces role filter on the way out.
		if se.Role != "superadmin" {
			if _, ok := allowed[name]; !ok {
				continue
			}
		}
		b := classifyBadge(d)
		out = append(out, map[string]any{
			"gateway":          name,
			"profile":          d.Profile,
			"state":            d.State,
			"status":           d.Status,
			"ping_freq":        d.PingFreq,
			"ping_time_ms":     d.PingTimeMS,
			"ping_state":       d.PingState,
			"uptime_s":         d.UptimeSec,
			"calls_out":        d.CallsOut,
			"failed_calls_out": d.FailedCallsOut,
			"badge":            b.Badge,
			"reason":           b.Reason,
		})
	}
	writeJSON(w, 200, out)
}

func (s *server) allowedGatewaysForTenant(r *http.Request, tenantID int, se *session) (map[string]struct{}, error) {
	allowed := map[string]struct{}{}
	rows, err := s.db.Query(r.Context(),
		`SELECT gateway_name FROM tenant_trunks WHERE tenant_id = $1 AND gateway_name IS NOT NULL`,
		tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err == nil {
			allowed[g] = struct{}{}
		}
	}
	var shared []string
	_ = s.db.QueryRow(r.Context(),
		`SELECT allowed_shared_gateways FROM tenants WHERE id = $1`, tenantID).Scan(&shared)
	for _, g := range shared {
		allowed[g] = struct{}{}
	}
	return allowed, nil
}
