package main

// Phase 2i — WireGuard VPN peer management.
//
// The host runs `wg0` with a fixed subnet (10.99.0.0/24). This module:
//   * issues short-lived enrollment codes (admin UI / tenant admin API),
//   * accepts enrollment from the app (POST /api/vpn/enroll) with its
//     client-generated public key,
//   * assigns an IP (via SQL function vpn_next_free_ip()),
//   * pushes the peer into wg0 by shelling out to `wg set`, and
//   * polls `wg show wg0 dump` for last_handshake freshness.
//
// The server NEVER stores a client private key.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// --------------- public-key + peer helpers ----------------

var b64PubKey = regexp.MustCompile(`^[A-Za-z0-9+/]{42}[A-Za-z0-9+/=]{2}$`)

func validPubKey(k string) bool {
	if !b64PubKey.MatchString(k) {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(k)
	return err == nil && len(raw) == 32
}

// --------------- wg CLI wrapper ----------------
//
// We expect the admin API container to run with `--network host` OR the host
// to expose a side-channel. In our deploy, tenant-admin-api is bridged, so we
// instead invoke `nsenter` into the host netns via a unix socket helper —
// here we keep it simple: the container is given host PID+network via the
// Docker run flags documented in README. If WG_CLI env is set it overrides.

var wgCLI = func() []string {
	if v := os.Getenv("WG_CLI"); v != "" {
		return strings.Fields(v)
	}
	// Default assumes the container runs with --network host --cap-add NET_ADMIN
	// so `wg` sees wg0 directly. Override via WG_CLI if that setup changes.
	return []string{"wg"}
}()

func wgRun(ctx context.Context, args ...string) ([]byte, error) {
	cmdLine := append(append([]string{}, wgCLI...), args...)
	cmd := exec.CommandContext(ctx, cmdLine[0], cmdLine[1:]...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("wg %s: %w — %s", strings.Join(args, " "), err, string(out))
	}
	return out, nil
}

func wgAddPeer(ctx context.Context, pub, ip string) error {
	_, err := wgRun(ctx, "set", "wg0", "peer", pub, "allowed-ips", ip+"/32", "persistent-keepalive", "25")
	return err
}

func wgRemovePeer(ctx context.Context, pub string) error {
	_, err := wgRun(ctx, "set", "wg0", "peer", pub, "remove")
	return err
}

// --------------- wg show dump cache (last_handshake) ----------------

type wgState struct {
	mu          sync.Mutex
	at          time.Time
	byPublicKey map[string]time.Time
}

var wgStateCache = &wgState{byPublicKey: map[string]time.Time{}}

func (c *wgState) refresh(ctx context.Context) {
	c.mu.Lock()
	if time.Since(c.at) < 20*time.Second {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	out, err := wgRun(ctx, "show", "wg0", "dump")
	if err != nil {
		return
	}
	m := map[string]time.Time{}
	for i, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if i == 0 {
			// First line is the interface itself.
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) < 5 {
			continue
		}
		pub := cols[0]
		// cols[4] = latest handshake (unix seconds, 0 if never).
		if sec, err := strconv.ParseInt(cols[4], 10, 64); err == nil && sec > 0 {
			m[pub] = time.Unix(sec, 0)
		}
	}
	c.mu.Lock()
	c.at = time.Now()
	c.byPublicKey = m
	c.mu.Unlock()
}

func (c *wgState) lookup(pub string) *time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.byPublicKey[pub]; ok {
		return &t
	}
	return nil
}

// --------------- server public config (written by wg-setup.sh) ----------------

type wgServerCfg struct {
	ServerPublicKey string `json:"server_public_key"`
	Endpoint        string `json:"endpoint"`
	VPNSubnet       string `json:"vpn_subnet"`
	ServerVPNIP     string `json:"server_vpn_ip"`
	SIPServer       string `json:"sip_server"`
	SIPTLSServer    string `json:"sip_tls_server"`
	DNS             string `json:"dns"`
}

func loadWGServerCfg() (*wgServerCfg, error) {
	path := os.Getenv("WG_PUBLIC_JSON")
	if path == "" {
		path = "/etc/pbx/wg-public.json"
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c wgServerCfg
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// --------------- types ----------------

type vpnPeerRow struct {
	ID            int        `json:"id"`
	TenantID      int        `json:"tenant_id"`
	ExtNumber     *string    `json:"ext_number"`
	DeviceName    string     `json:"device_name"`
	PublicKey     string     `json:"public_key"`
	AllowedIP     string     `json:"allowed_ip"`
	Enabled       bool       `json:"enabled"`
	CreatedAt     time.Time  `json:"created_at"`
	RevokedAt     *time.Time `json:"revoked_at"`
	LastHandshake *time.Time `json:"last_handshake,omitempty"`
	Online        bool       `json:"online"`
}

// --------------- sub-dispatcher under /api/tenants/:id/vpn ----------------

func (s *server) handleTenantVPN(w http.ResponseWriter, r *http.Request, tenantID int, se *session, parts []string) {
	if se.Role != "superadmin" && se.Role != "tenant_admin" {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}
	// Enforce vpn_peers_max > 0 for create paths.
	// RBAC: supervisor and end user are never here (admin UI only).
	sub := ""
	if len(parts) > 0 {
		sub = parts[0]
	}
	switch sub {
	case "peers":
		if len(parts) > 1 {
			switch parts[1] {
			case "generate":
				s.vpnGenerateServerSide(w, r, tenantID, se)
				return
			}
			peerID, err := strconv.Atoi(parts[1])
			if err != nil {
				writeErr(w, http.StatusBadRequest, "bad peer id")
				return
			}
			s.vpnPeerItem(w, r, tenantID, se, peerID, parts[2:])
			return
		}
		switch r.Method {
		case http.MethodGet:
			s.vpnListPeers(w, r, tenantID)
		case http.MethodPost:
			s.vpnCreateCode(w, r, tenantID, se)
		default:
			writeErr(w, http.StatusMethodNotAllowed, "method")
		}
	case "codes":
		s.vpnListCodes(w, r, tenantID)
	default:
		writeErr(w, http.StatusNotFound, "unknown vpn subroute")
	}
}

// --------------- list peers ----------------

func (s *server) vpnListPeers(w http.ResponseWriter, r *http.Request, tenantID int) {
	ctx := r.Context()
	rows, err := s.db.Query(ctx, `
		SELECT id, tenant_id, ext_number, device_name, public_key, allowed_ip,
		       enabled, created_at, revoked_at
		FROM vpn_peers
		WHERE tenant_id = $1
		ORDER BY revoked_at IS NULL DESC, id DESC
	`, tenantID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	wgStateCache.refresh(ctx)
	out := []vpnPeerRow{}
	for rows.Next() {
		var p vpnPeerRow
		var ip net.IP
		if err := rows.Scan(&p.ID, &p.TenantID, &p.ExtNumber, &p.DeviceName,
			&p.PublicKey, &ip, &p.Enabled, &p.CreatedAt, &p.RevokedAt); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		p.AllowedIP = ip.String()
		if t := wgStateCache.lookup(p.PublicKey); t != nil {
			p.LastHandshake = t
			if time.Since(*t) < 3*time.Minute {
				p.Online = true
			}
		}
		out = append(out, p)
	}
	writeJSON(w, 200, out)
}

// --------------- create provisioning code ----------------

type vpnCodeCreateReq struct {
	ExtNumber  string `json:"ext_number"`
	DeviceName string `json:"device_name"`
}

func (s *server) vpnCreateCode(w http.ResponseWriter, r *http.Request, tenantID int, se *session) {
	var in vpnCodeCreateReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	// quota check
	if ok, reason := s.vpnQuotaOK(r.Context(), tenantID); !ok {
		writeErr(w, http.StatusConflict, reason)
		return
	}
	// Generate human-readable code: 3-3-3 base32-ish.
	code := humanCode()
	hash := sha256.Sum256([]byte(code))
	codeHash := hex.EncodeToString(hash[:])
	expires := time.Now().Add(15 * time.Minute)
	var id int
	err := s.db.QueryRow(r.Context(), `
		INSERT INTO vpn_provision_codes (tenant_id, ext_number, code_hash, device_name, created_by, expires_at)
		VALUES ($1, NULLIF($2,''), $3, NULLIF($4,''), $5, $6)
		RETURNING id
	`, tenantID, in.ExtNumber, codeHash, in.DeviceName, se.UserID, expires).Scan(&id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditFromSession(r, se, "vpn.code.create", "tenant", strconv.Itoa(tenantID),
		map[string]any{"ext_number": in.ExtNumber, "code_id": id})
	// Build the enroll JSON for QR display.
	cfg, _ := loadWGServerCfg()
	slug := s.tenantSlug(r.Context(), tenantID)
	qr := map[string]any{
		"url":    "https://td1.tekomi.vn/pbx-admin/api/vpn/enroll",
		"code":   code,
		"ext":    in.ExtNumber,
		"tenant": slug,
	}
	writeJSON(w, 201, map[string]any{
		"id":         id,
		"code":       code,
		"expires_at": expires,
		"qr_payload": qr,
		"server":     cfg,
	})
}

// --------------- revoke / toggle peer ----------------

func (s *server) vpnPeerItem(w http.ResponseWriter, r *http.Request, tenantID int, se *session, peerID int, extra []string) {
	switch r.Method {
	case http.MethodDelete:
		// Revoke peer: unlink from wg0, mark revoked.
		var pub string
		err := s.db.QueryRow(r.Context(), `
			SELECT public_key FROM vpn_peers WHERE id=$1 AND tenant_id=$2
		`, peerID, tenantID).Scan(&pub)
		if err != nil {
			writeErr(w, http.StatusNotFound, "peer not found")
			return
		}
		if werr := wgRemovePeer(r.Context(), pub); werr != nil {
			// Still mark DB-revoked — we don't want a dangling admin state.
			writeErr(w, http.StatusInternalServerError, werr.Error())
		}
		_, err = s.db.Exec(r.Context(), `
			UPDATE vpn_peers SET revoked_at=NOW(), enabled=FALSE
			WHERE id=$1 AND tenant_id=$2
		`, peerID, tenantID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.auditFromSession(r, se, "vpn.peer.revoke", "vpn_peer", strconv.Itoa(peerID), nil)
		writeJSON(w, 200, map[string]any{"ok": true})
	case http.MethodPatch:
		var in struct {
			Enabled *bool `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeErr(w, http.StatusBadRequest, "bad json")
			return
		}
		if in.Enabled == nil {
			writeErr(w, http.StatusBadRequest, "enabled required")
			return
		}
		var pub, ip string
		err := s.db.QueryRow(r.Context(), `
			SELECT public_key, allowed_ip::text FROM vpn_peers
			WHERE id=$1 AND tenant_id=$2 AND revoked_at IS NULL
		`, peerID, tenantID).Scan(&pub, &ip)
		if err != nil {
			writeErr(w, http.StatusNotFound, "peer not found")
			return
		}
		if *in.Enabled {
			if werr := wgAddPeer(r.Context(), pub, ip); werr != nil {
				writeErr(w, http.StatusInternalServerError, werr.Error())
				return
			}
		} else {
			if werr := wgRemovePeer(r.Context(), pub); werr != nil {
				writeErr(w, http.StatusInternalServerError, werr.Error())
				return
			}
		}
		_, err = s.db.Exec(r.Context(), `
			UPDATE vpn_peers SET enabled=$1 WHERE id=$2 AND tenant_id=$3
		`, *in.Enabled, peerID, tenantID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.auditFromSession(r, se, "vpn.peer.toggle", "vpn_peer",
			strconv.Itoa(peerID), map[string]any{"enabled": *in.Enabled})
		writeJSON(w, 200, map[string]any{"ok": true, "enabled": *in.Enabled})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method")
	}
}

// --------------- admin-side .conf generator (fallback flow) ----------------

type vpnGenerateReq struct {
	ExtNumber  string `json:"ext_number"`
	DeviceName string `json:"device_name"`
}

func (s *server) vpnGenerateServerSide(w http.ResponseWriter, r *http.Request, tenantID int, se *session) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method")
		return
	}
	var in vpnGenerateReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if ok, reason := s.vpnQuotaOK(r.Context(), tenantID); !ok {
		writeErr(w, http.StatusConflict, reason)
		return
	}
	priv, pub, err := wgGenKeyPair(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	cfg, err := loadWGServerCfg()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "wg not ready")
		return
	}
	peer, err := s.vpnPersistPeer(r.Context(), tenantID, in.ExtNumber, in.DeviceName, pub)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if werr := wgAddPeer(r.Context(), pub, peer.AllowedIP); werr != nil {
		// Roll back row so the pool isn't corrupted.
		_, _ = s.db.Exec(r.Context(), `DELETE FROM vpn_peers WHERE id=$1`, peer.ID)
		writeErr(w, http.StatusInternalServerError, werr.Error())
		return
	}
	s.auditFromSession(r, se, "vpn.peer.generate", "vpn_peer", strconv.Itoa(peer.ID),
		map[string]any{"ext": in.ExtNumber, "device": in.DeviceName})
	conf := fmt.Sprintf(`# miPhone WireGuard — tenant %d / ext %s / device %s
# Generated ONCE at %s — the server does NOT keep this private key.
[Interface]
PrivateKey = %s
Address    = %s/32
DNS        = %s

[Peer]
PublicKey           = %s
Endpoint            = %s
AllowedIPs          = %s
PersistentKeepalive = 25
`, tenantID, in.ExtNumber, in.DeviceName, time.Now().UTC().Format(time.RFC3339),
		priv, peer.AllowedIP, cfg.DNS,
		cfg.ServerPublicKey, cfg.Endpoint, cfg.ServerVPNIP+"/32")
	writeJSON(w, 201, map[string]any{
		"peer_id":     peer.ID,
		"allowed_ip":  peer.AllowedIP,
		"wg_conf":     conf,
		"server":      cfg,
		"ext_number":  in.ExtNumber,
		"device_name": in.DeviceName,
	})
}

func wgGenKeyPair(ctx context.Context) (priv, pub string, err error) {
	cmd := exec.CommandContext(ctx, "wg", "genkey")
	out, e := cmd.Output()
	if e != nil {
		return "", "", e
	}
	priv = strings.TrimSpace(string(out))
	cmd2 := exec.CommandContext(ctx, "wg", "pubkey")
	cmd2.Stdin = strings.NewReader(priv)
	out2, e := cmd2.Output()
	if e != nil {
		return "", "", e
	}
	pub = strings.TrimSpace(string(out2))
	return priv, pub, nil
}

// --------------- helpers: quota, persist, humanCode ----------------

func (s *server) vpnQuotaOK(ctx context.Context, tenantID int) (bool, string) {
	var maxN, nowN int
	err := s.db.QueryRow(ctx, `
		SELECT COALESCE(t.vpn_peers_max, 0),
		       (SELECT count(*)::int FROM vpn_peers WHERE tenant_id=$1 AND revoked_at IS NULL)
		FROM tenants t WHERE t.id=$1
	`, tenantID).Scan(&maxN, &nowN)
	if err != nil {
		return false, "db error"
	}
	if maxN == 0 {
		return false, "vpn_disabled_for_tenant"
	}
	if nowN >= maxN {
		return false, "vpn_quota_reached"
	}
	return true, ""
}

func (s *server) vpnPersistPeer(ctx context.Context, tenantID int, ext, dev, pub string) (*vpnPeerRow, error) {
	var p vpnPeerRow
	var ip net.IP
	err := s.db.QueryRow(ctx, `
		INSERT INTO vpn_peers (tenant_id, ext_number, device_name, public_key, allowed_ip)
		VALUES ($1, NULLIF($2,''), COALESCE(NULLIF($3,''),'device'), $4, vpn_next_free_ip())
		RETURNING id, tenant_id, ext_number, device_name, public_key, allowed_ip, enabled, created_at
	`, tenantID, ext, dev, pub).Scan(&p.ID, &p.TenantID, &p.ExtNumber, &p.DeviceName,
		&p.PublicKey, &ip, &p.Enabled, &p.CreatedAt)
	if err != nil {
		return nil, err
	}
	p.AllowedIP = ip.String()
	return &p, nil
}

func (s *server) tenantSlug(ctx context.Context, tenantID int) string {
	var slug string
	_ = s.db.QueryRow(ctx, `SELECT slug FROM tenants WHERE id=$1`, tenantID).Scan(&slug)
	return slug
}

// tenantSIPDomain returns the tenant's first directory_domain name (its SIP
// identity domain, the @host in From/To). Default tenant resolves to
// td1.tekomi.vn; other tenants return their own (e.g. demo.local). Used by
// enroll so the VPN variant routes the right account through the tunnel.
func (s *server) tenantSIPDomain(ctx context.Context, tenantID int) string {
	var d string
	err := s.db.QueryRow(ctx,
		`SELECT name FROM directory_domains WHERE tenant_id=$1 ORDER BY id LIMIT 1`,
		tenantID).Scan(&d)
	if err != nil || d == "" {
		return "td1.tekomi.vn"
	}
	return d
}

func humanCode() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	var b [9]byte
	_, _ = io.ReadFull(rand.Reader, b[:])
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return fmt.Sprintf("%s-%s-%s", b[0:3], b[3:6], b[6:9])
}

// --------------- /api/vpn/enroll (public, rate-limited) ----------------

type enrollReq struct {
	Code      string `json:"code"`
	PublicKey string `json:"public_key"`
}

var enrollRate = newRateBucket(10, time.Minute)

func (s *server) handleVPNEnroll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method")
		return
	}
	src := clientIP(r)
	if !enrollRate.allow(src) {
		writeErr(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	var in enrollReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request")
		return
	}
	if !validPubKey(in.PublicKey) {
		writeErr(w, http.StatusBadRequest, "invalid_public_key")
		return
	}
	in.Code = strings.ToUpper(strings.TrimSpace(in.Code))
	if in.Code == "" {
		writeErr(w, http.StatusBadRequest, "bad_request")
		return
	}
	hash := sha256.Sum256([]byte(in.Code))
	codeHash := hex.EncodeToString(hash[:])
	// Resolve code.
	var codeID, tenantID int
	var ext *string
	var expires time.Time
	var used *time.Time
	var dev *string
	err := s.db.QueryRow(r.Context(), `
		SELECT id, tenant_id, ext_number, device_name, expires_at, used_at
		FROM vpn_provision_codes WHERE code_hash=$1
	`, codeHash).Scan(&codeID, &tenantID, &ext, &dev, &expires, &used)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "code_not_found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "server_error")
		return
	}
	if used != nil {
		writeErr(w, http.StatusGone, "code_already_used")
		return
	}
	if time.Now().After(expires) {
		writeErr(w, http.StatusGone, "code_expired")
		return
	}
	// Quota.
	if ok, reason := s.vpnQuotaOK(r.Context(), tenantID); !ok {
		code := http.StatusForbidden
		if reason == "vpn_quota_reached" {
			code = http.StatusConflict
		}
		writeErr(w, code, reason)
		return
	}
	devName := "device"
	if dev != nil && *dev != "" {
		devName = *dev
	}
	if dh := r.Header.Get("X-Device-Name"); dh != "" {
		devName = dh
	}
	extStr := ""
	if ext != nil {
		extStr = *ext
	}
	peer, err := s.vpnPersistPeer(r.Context(), tenantID, extStr, devName, in.PublicKey)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "assignment_failed: "+err.Error())
		return
	}
	if werr := wgAddPeer(r.Context(), in.PublicKey, peer.AllowedIP); werr != nil {
		_, _ = s.db.Exec(r.Context(), `DELETE FROM vpn_peers WHERE id=$1`, peer.ID)
		writeErr(w, http.StatusInternalServerError, "assignment_failed")
		return
	}
	_, _ = s.db.Exec(r.Context(), `
		UPDATE vpn_provision_codes SET used_at=NOW(), used_peer_id=$1 WHERE id=$2
	`, peer.ID, codeID)

	cfg, _ := loadWGServerCfg()
	slug := s.tenantSlug(r.Context(), tenantID)
	sipDomain := s.tenantSIPDomain(r.Context(), tenantID)
	// Audit as system (no session).
	s.writeAudit(r.Context(), auditEntry{
		Action: "vpn.enroll", TargetKind: "vpn_peer", TargetID: strconv.Itoa(peer.ID),
		ActorName: "enroll:" + src,
		Detail:    map[string]any{"tenant": slug, "ext": extStr, "src": src},
	})
	// Response shape accepted by miPhone: fields mirrored at top level AND
	// nested under "wireguard"/"sip" so either parser works. "address" is the
	// assigned client IP in CIDR form. "sip_host" = VPN server IP because
	// liblinphone sets REGISTER R-URI from the account server (and skips Route
	// for REGISTER). From/To @td1.tekomi.vn stays the tenant/realm.
	resp := map[string]any{
		"address":                  peer.AllowedIP + "/32",
		"assigned_ip":              peer.AllowedIP + "/32",
		"server_public_key":        cfg.ServerPublicKey,
		"endpoint":                 cfg.Endpoint,
		"allowed_ips":              cfg.ServerVPNIP + "/32",
		"dns":                      cfg.DNS,
		"persistent_keepalive":     25,
		"persistent_keepalive_sec": 25,
		"sip_host":                 cfg.ServerVPNIP,
		"sip_transport":            "tcp",
		"sip_port":                 5060,
		"domain":                   sipDomain,
		"ext":                      extStr,
		"wireguard": map[string]any{
			"address":              peer.AllowedIP + "/32",
			"server_public_key":    cfg.ServerPublicKey,
			"endpoint":             cfg.Endpoint,
			"allowed_ips":          cfg.ServerVPNIP + "/32",
			"dns":                  cfg.DNS,
			"persistent_keepalive": 25,
		},
		"sip": map[string]any{
			"server":      cfg.ServerVPNIP,
			"host":        cfg.ServerVPNIP,
			"udp_port":    5060,
			"tcp_port":    5060,
			"tls_port":    5061,
			"transport":   "tcp",
			"port":        5060,
			"tenant_slug": slug,
			"ext_number":  extStr,
			"ext":         extStr,
			"sip_domain":  sipDomain,
			"domain":      sipDomain,
		},
	}
	resp["config"] = fmt.Sprintf("[Interface]\nAddress = %s/32\nDNS = %s\n\n[Peer]\nPublicKey = %s\nEndpoint = %s\nAllowedIPs = %s/32\nPersistentKeepalive = 25\n",
		peer.AllowedIP, cfg.DNS, cfg.ServerPublicKey, cfg.Endpoint, cfg.ServerVPNIP)
	writeJSON(w, 200, resp)
}

// --------------- /api/vpn/status (superadmin) ----------------

func (s *server) handleVPNStatus(w http.ResponseWriter, r *http.Request) {
	se := sessionFromCtx(r)
	if se.Role != "superadmin" {
		writeErr(w, http.StatusForbidden, "superadmin only")
		return
	}
	ctx := r.Context()
	wgStateCache.refresh(ctx)
	var totalPeers, activePeers int
	err := s.db.QueryRow(ctx, `
		SELECT (SELECT count(*)::int FROM vpn_peers),
		       (SELECT count(*)::int FROM vpn_peers WHERE revoked_at IS NULL)
	`).Scan(&totalPeers, &activePeers)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Per-tenant breakdown.
	rows, err := s.db.Query(ctx, `
		SELECT t.id, t.slug, t.name, t.vpn_peers_max, t.require_tls,
		       (SELECT count(*)::int FROM vpn_peers WHERE tenant_id=t.id AND revoked_at IS NULL)
		FROM tenants t ORDER BY t.id
	`)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	type tenantVPN struct {
		ID          int    `json:"id"`
		Slug        string `json:"slug"`
		Name        string `json:"name"`
		PeersMax    int    `json:"vpn_peers_max"`
		RequireTLS  bool   `json:"require_tls"`
		ActivePeers int    `json:"active_peers"`
	}
	breakdown := []tenantVPN{}
	for rows.Next() {
		var t tenantVPN
		if err := rows.Scan(&t.ID, &t.Slug, &t.Name, &t.PeersMax, &t.RequireTLS, &t.ActivePeers); err == nil {
			breakdown = append(breakdown, t)
		}
	}
	cfg, _ := loadWGServerCfg()
	writeJSON(w, 200, map[string]any{
		"server":          cfg,
		"total_peers":     totalPeers,
		"active_peers":    activePeers,
		"handshake_cache": wgStateCache.at,
		"tenants":         breakdown,
	})
}

// --------------- PATCH /api/tenants/:id/vpn-settings (superadmin) ----------------

type vpnSettingsReq struct {
	VPNPeersMax *int  `json:"vpn_peers_max"`
	RequireTLS  *bool `json:"require_tls"`
}

func (s *server) handleVPNSettings(w http.ResponseWriter, r *http.Request, tenantID int, se *session) {
	if se.Role != "superadmin" {
		writeErr(w, http.StatusForbidden, "superadmin only")
		return
	}
	if r.Method != http.MethodPatch {
		writeErr(w, http.StatusMethodNotAllowed, "method")
		return
	}
	var in vpnSettingsReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if in.VPNPeersMax != nil && *in.VPNPeersMax < 0 {
		writeErr(w, http.StatusBadRequest, "vpn_peers_max < 0")
		return
	}
	// Build dynamic SET clause the lazy way — small field set.
	sets := []string{}
	args := []any{}
	if in.VPNPeersMax != nil {
		args = append(args, *in.VPNPeersMax)
		sets = append(sets, fmt.Sprintf("vpn_peers_max=$%d", len(args)))
	}
	if in.RequireTLS != nil {
		args = append(args, *in.RequireTLS)
		sets = append(sets, fmt.Sprintf("require_tls=$%d", len(args)))
	}
	if len(sets) == 0 {
		writeErr(w, http.StatusBadRequest, "nothing to update")
		return
	}
	args = append(args, tenantID)
	q := "UPDATE tenants SET " + strings.Join(sets, ",") + fmt.Sprintf(" WHERE id=$%d", len(args))
	if _, err := s.db.Exec(r.Context(), q, args...); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditFromSession(r, se, "vpn.settings.patch", "tenant", strconv.Itoa(tenantID),
		map[string]any{"vpn_peers_max": in.VPNPeersMax, "require_tls": in.RequireTLS})
	writeJSON(w, 200, map[string]any{"ok": true})
}

// --------------- helpers: rate-limit bucket, clientIP ----------------

type rateBucket struct {
	mu     sync.Mutex
	window time.Duration
	limit  int
	seen   map[string][]time.Time
}

func newRateBucket(limit int, window time.Duration) *rateBucket {
	return &rateBucket{limit: limit, window: window, seen: map[string][]time.Time{}}
}

func (b *rateBucket) allow(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	hits := b.seen[key]
	cutoff := now.Add(-b.window)
	filtered := hits[:0]
	for _, t := range hits {
		if t.After(cutoff) {
			filtered = append(filtered, t)
		}
	}
	if len(filtered) >= b.limit {
		b.seen[key] = filtered
		return false
	}
	b.seen[key] = append(filtered, now)
	return true
}

func clientIP(r *http.Request) string {
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		if i := strings.Index(v, ","); i > 0 {
			return strings.TrimSpace(v[:i])
		}
		return strings.TrimSpace(v)
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if host == "" {
		return r.RemoteAddr
	}
	return host
}

// --------------- list codes ----------------

func (s *server) vpnListCodes(w http.ResponseWriter, r *http.Request, tenantID int) {
	rows, err := s.db.Query(r.Context(), `
		SELECT id, ext_number, device_name, created_at, expires_at, used_at
		FROM vpn_provision_codes WHERE tenant_id=$1
		ORDER BY id DESC LIMIT 50
	`, tenantID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	type codeRow struct {
		ID         int        `json:"id"`
		ExtNumber  *string    `json:"ext_number"`
		DeviceName *string    `json:"device_name"`
		CreatedAt  time.Time  `json:"created_at"`
		ExpiresAt  time.Time  `json:"expires_at"`
		UsedAt     *time.Time `json:"used_at"`
	}
	out := []codeRow{}
	for rows.Next() {
		var c codeRow
		if err := rows.Scan(&c.ID, &c.ExtNumber, &c.DeviceName, &c.CreatedAt, &c.ExpiresAt, &c.UsedAt); err == nil {
			out = append(out, c)
		}
	}
	writeJSON(w, 200, out)
}

// --------------- portal: end-user requests a code for own ext ----------------

func (s *server) handlePortalVPNCode(w http.ResponseWriter, r *http.Request, ps *portalSession) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method")
		return
	}
	tenantID := ps.TenantID
	// Quota.
	if ok, reason := s.vpnQuotaOK(r.Context(), tenantID); !ok {
		writeErr(w, http.StatusConflict, reason)
		return
	}
	code := humanCode()
	hash := sha256.Sum256([]byte(code))
	codeHash := hex.EncodeToString(hash[:])
	expires := time.Now().Add(15 * time.Minute)
	var id int
	err := s.db.QueryRow(r.Context(), `
		INSERT INTO vpn_provision_codes (tenant_id, ext_number, code_hash, device_name, expires_at)
		VALUES ($1, $2, $3, 'self-service', $4)
		RETURNING id
	`, tenantID, ps.ExtName, codeHash, expires).Scan(&id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	cfg, _ := loadWGServerCfg()
	slug := s.tenantSlug(r.Context(), tenantID)
	qr := map[string]any{
		"url":    "https://td1.tekomi.vn/pbx-admin/api/vpn/enroll",
		"code":   code,
		"ext":    ps.ExtName,
		"tenant": slug,
	}
	writeJSON(w, 201, map[string]any{
		"code":       code,
		"expires_at": expires,
		"qr_payload": qr,
		"server":     cfg,
	})
}



// vpnHandshakeSweeper writes wg show handshake values into vpn_peers so the UI
// and Grafana see offline/online state without having to shell out live.
func (s *server) vpnHandshakeSweeper(ctx context.Context) {
	t := time.NewTicker(45 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		wgStateCache.refresh(ctx)
		wgStateCache.mu.Lock()
		batch := make(map[string]time.Time, len(wgStateCache.byPublicKey))
		for k, v := range wgStateCache.byPublicKey {
			batch[k] = v
		}
		wgStateCache.mu.Unlock()
		for pub, ts := range batch {
			_, _ = s.db.Exec(ctx,
				`UPDATE vpn_peers SET last_handshake=$1 WHERE public_key=$2 AND (last_handshake IS NULL OR last_handshake < $1)`,
				ts, pub)
		}
	}
}
