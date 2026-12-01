package main

// Minimal read-only ESL (FreeSWITCH event socket) client.
//
// We open a TCP connection to freeswitch-host:8021, authenticate, send
// `api sofia status`, read the reply, and close. The server ONLY exposes
// read-only `api sofia status …` commands to the outside, so this file
// deliberately has no bgapi, no sendevent, and no subscribe path — any of
// those would be a privilege boundary we would then need to police.
//
// Trunk status endpoint:
//   GET /api/tenants/:id/trunks/status  (tenant_admin+ sees own tenant's
//                                       trunks + shared gateways allowed
//                                       for that tenant; superadmin sees
//                                       every gateway).
//
// Output is one JSON record per gateway with the fields the SPA renders:
//   gateway, profile, state, status, ping, uptime (raw text passthrough).

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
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

// api runs a single `api …` command and returns the body FreeSWITCH
// writes after Content-Type: api/response.
func (c *eslClient) api(cmd string) (string, error) {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(c.host, c.port), 3*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)

	// Expect: Content-Type: auth/request
	if _, err := readUntilBlank(br); err != nil {
		return "", err
	}
	if _, err := fmt.Fprintf(conn, "auth %s\n\n", c.password); err != nil {
		return "", err
	}
	// Expect: Reply-Text: +OK accepted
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
	// Expect: Content-Type: api/response, Content-Length: N, blank line, N bytes body.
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

// ---- parsing `sofia status` output ----
//
//                Name	   Type	                                  Data	State
//    =======================================================================
//                external profile	 sip:mod_sofia@43.240...:15080	RUNNING (0)
//        external::callbot gateway	 sip:FreeSWITCH@103.69.97.113	NOREG
//     external::oneconnect gateway	 sip:oneconnect@125.212.225	NOREG
//                internal profile	 sip:mod_sofia@43.240...:15060	RUNNING (10)

type gatewayStatus struct {
	Gateway string `json:"gateway"`
	Profile string `json:"profile"`
	Data    string `json:"data"`
	State   string `json:"state"`
}

func parseSofiaStatus(out string) []gatewayStatus {
	rows := []gatewayStatus{}
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "=") || strings.HasPrefix(l, "-") {
			continue
		}
		// Expect columns: Name<tabs>Type<tabs>Data<tabs>State
		// But the output is actually space-padded with tabs mixed in; split
		// on any whitespace and keep track of fields.
		fields := strings.Fields(l)
		if len(fields) < 4 {
			continue
		}
		if fields[1] != "gateway" {
			continue
		}
		gw := fields[0]
		prof := ""
		if i := strings.Index(gw, "::"); i >= 0 {
			prof = gw[:i]
			gw = gw[i+2:]
		}
		data := fields[2]
		state := strings.Join(fields[3:], " ")
		rows = append(rows, gatewayStatus{Gateway: gw, Profile: prof, Data: data, State: state})
	}
	return rows
}

// Tag rows the SPA will use for color.
func stateToBadge(state string) string {
	s := strings.ToUpper(state)
	switch {
	case strings.HasPrefix(s, "REGED"), strings.HasPrefix(s, "UP"):
		return "up"
	case strings.HasPrefix(s, "TRYING"):
		return "trying"
	case strings.HasPrefix(s, "NOREG"), strings.HasPrefix(s, "FAIL"), strings.HasPrefix(s, "DOWN"):
		return "down"
	}
	return "unknown"
}

// ---- cache (rate-limit how often we hit FS) ----

type statusCache struct {
	mu    sync.Mutex
	at    time.Time
	rows  []gatewayStatus
	stale time.Duration
}

var trunkStatusCache = &statusCache{stale: 5 * time.Second}

func (c *statusCache) load(fetch func() ([]gatewayStatus, error)) ([]gatewayStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.at) < c.stale && c.rows != nil {
		return c.rows, nil
	}
	rows, err := fetch()
	if err != nil {
		return nil, err
	}
	c.rows = rows
	c.at = time.Now()
	return rows, nil
}

// ---- HTTP handler ----

// GET /api/tenants/:id/trunks/status
func (s *server) tenantTrunkStatus(w http.ResponseWriter, r *http.Request, tenantID int, se *session) {
	// Resolve the gateway names we are allowed to report for this caller.
	allowed, err := s.allowedGatewaysForTenant(r, tenantID, se)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	rows, err := trunkStatusCache.load(func() ([]gatewayStatus, error) {
		esl := newESL()
		out, err := esl.api("sofia status")
		if err != nil {
			return nil, err
		}
		return parseSofiaStatus(out), nil
	})
	if err != nil {
		writeErr(w, http.StatusBadGateway, "esl: "+err.Error())
		return
	}
	out := []map[string]any{}
	for _, row := range rows {
		if _, ok := allowed[row.Gateway]; !ok && se.Role != "superadmin" {
			continue
		}
		out = append(out, map[string]any{
			"gateway": row.Gateway, "profile": row.Profile,
			"data": row.Data, "state": row.State,
			"badge": stateToBadge(row.State),
		})
	}
	writeJSON(w, 200, out)
}

func (s *server) allowedGatewaysForTenant(r *http.Request, tenantID int, se *session) (map[string]struct{}, error) {
	allowed := map[string]struct{}{}
	// Own trunks.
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
	// Shared gateways allowed for this tenant.
	var shared []string
	_ = s.db.QueryRow(r.Context(),
		`SELECT allowed_shared_gateways FROM tenants WHERE id = $1`,
		tenantID).Scan(&shared)
	for _, g := range shared {
		allowed[g] = struct{}{}
	}
	return allowed, nil
}

// Keep os import live even if a future edit drops the file-system uses.
var _ = os.Getenv
