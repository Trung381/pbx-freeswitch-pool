package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestBcryptRoundTrip(t *testing.T) {
	pw := "s0mething-l0ngish!"
	h, err := bcrypt.GenerateFromPassword([]byte(pw), 10)
	if err != nil {
		t.Fatal(err)
	}
	if err := bcrypt.CompareHashAndPassword(h, []byte(pw)); err != nil {
		t.Fatalf("compare: %v", err)
	}
	if err := bcrypt.CompareHashAndPassword(h, []byte(pw+"x")); err == nil {
		t.Fatalf("expected mismatch")
	}
}

func TestTenantScope_RolePinning(t *testing.T) {
	id := 7
	cases := []struct {
		name string
		se   *session
		q    string
		want int
		err  bool
	}{
		{"super_no_filter", &session{Role: "superadmin"}, "", 0, false},
		{"super_with_filter", &session{Role: "superadmin"}, "?tenant_id=42", 42, false},
		{"super_bad_filter", &session{Role: "superadmin"}, "?tenant_id=abc", 0, true},
		{"tenant_pinned", &session{Role: "tenant_admin", TenantID: &id}, "?tenant_id=42", 7, false},
		{"tenant_no_id", &session{Role: "tenant_admin"}, "", 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/x"+c.q, nil)
			got, err := tenantScope(r, c.se)
			if c.err && err == nil {
				t.Fatalf("want err, got %d", got)
			}
			if !c.err && err != nil {
				t.Fatalf("unexpected err %v", err)
			}
			if got != c.want {
				t.Fatalf("got %d want %d", got, c.want)
			}
		})
	}
}

func TestRoleWriteGate(t *testing.T) {
	cases := []struct {
		role string
		want bool
	}{
		{"superadmin", true},
		{"tenant_admin", true},
		{"supervisor", false},
		{"user", false},
		{"", false},
	}
	for _, c := range cases {
		if got := roleAllowsWrite(c.role); got != c.want {
			t.Fatalf("role %q: got %v want %v", c.role, got, c.want)
		}
	}
}

func TestProtectedDefaultExt(t *testing.T) {
	for _, ext := range []string{"1001", "1002", "1003", "1004", "1098", "1099"} {
		if !isProtectedDefaultExt(ext) {
			t.Errorf("expected %q to be protected", ext)
		}
	}
	for _, ext := range []string{"1000", "1100", "2000", "abc"} {
		if isProtectedDefaultExt(ext) {
			t.Errorf("expected %q NOT to be protected", ext)
		}
	}
}

func TestGeneratePassword(t *testing.T) {
	a := generatePassword()
	b := generatePassword()
	if a == b {
		t.Fatalf("passwords collided: %s / %s", a, b)
	}
	if len(a) < 12 {
		t.Fatalf("short: %d (%q)", len(a), a)
	}
}

func TestParseRange(t *testing.T) {
	r := httptest.NewRequest("GET", "/x", nil)
	from, to, err := parseRange(r)
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	if to.Before(from) {
		t.Fatalf("to %v before from %v", to, from)
	}
	r2 := httptest.NewRequest("GET", "/x?days=today", nil)
	from2, to2, _ := parseRange(r2)
	if to2.Sub(from2).Hours() > 25 {
		t.Fatalf("today range too wide: %v", to2.Sub(from2))
	}
	r3 := httptest.NewRequest("GET", "/x?from=2026-01-01&to=2026-01-31", nil)
	from3, to3, _ := parseRange(r3)
	if from3.Year() != 2026 || to3.Year() != 2026 {
		t.Fatalf("explicit range lost: from=%v to=%v", from3, to3)
	}
}

// ---------- Phase 2e: SSRF / trunk-host guard ----------

func TestSafeOutboundHost(t *testing.T) {
	bad := []string{
		"127.0.0.1", "127.1.2.3", "::1",
		"10.0.0.1", "172.16.0.1", "172.31.255.1", "192.168.1.5",
		"169.254.169.254", // AWS metadata
		"localhost.local", "pbx.internal",
		"", " ",
	}
	for _, h := range bad {
		if err := safeOutboundHost(h); err == nil {
			t.Errorf("expected refusal for %q", h)
		}
	}
	good := []string{
		"8.8.8.8", "1.1.1.1",
		"125.212.225.105", "103.69.97.113",
	}
	for _, h := range good {
		if err := safeOutboundHost(h); err != nil {
			t.Errorf("expected accept for %q, got %v", h, err)
		}
	}
}

func TestTrunkNameSanitize(t *testing.T) {
	cases := map[string]string{
		"demo":        "demo",
		"Demo-Trunk1": "Demo-Trunk1",
		"a b c":       "abc",
		"<script>":    "script",
		"../etc":      "etc",
	}
	for in, want := range cases {
		if got := trunkNameSanitize(in); got != want {
			t.Errorf("sanitize(%q) = %q want %q", in, got, want)
		}
	}
}

// ---------- Phase 2e: XML escape ----------

func TestXMLEscape(t *testing.T) {
	cases := map[string]string{
		`hello`:                 `hello`,
		`<script>alert(1)</script>`: `&lt;script&gt;alert(1)&lt;/script&gt;`,
		`a & b`:                 `a &amp; b`,
		`"q"`:                   `&quot;q&quot;`,
		`'s`:                    `&apos;s`,
	}
	for in, want := range cases {
		if got := xmlEscape(in); got != want {
			t.Errorf("xmlEscape(%q) = %q want %q", in, got, want)
		}
	}
}

func TestTemplateSlug(t *testing.T) {
	cases := map[string]string{
		"Morning IVR":      "MorningIVR",
		"ring group #1":    "ringgroup1",
		"../../etc/passwd": "etcpasswd",
		"":                 "t",
	}
	for in, want := range cases {
		if got := templateSlug(in); got != want {
			t.Errorf("slug(%q) = %q want %q", in, got, want)
		}
	}
}

// ---------- Phase 2e: validateTrunkReq ----------

func TestValidateTrunkReq(t *testing.T) {
	// Good minimal.
	g := trunkReq{Name: "demo", Host: "8.8.8.8"}
	if err := validateTrunkReq(&g); err != nil {
		t.Fatalf("expected ok, got %v", err)
	}
	if g.Port != 5060 {
		t.Errorf("port default = %d", g.Port)
	}
	if g.Transport != "udp" {
		t.Errorf("transport default = %q", g.Transport)
	}
	// Bad transport.
	b := trunkReq{Name: "demo", Host: "8.8.8.8", Transport: "sctp"}
	if err := validateTrunkReq(&b); err == nil {
		t.Errorf("expected transport error")
	}
	// Bad name characters.
	b2 := trunkReq{Name: "demo trunk", Host: "8.8.8.8"}
	if err := validateTrunkReq(&b2); err == nil {
		t.Errorf("expected name error")
	}
	// Missing host.
	b3 := trunkReq{Name: "demo"}
	if err := validateTrunkReq(&b3); err == nil {
		t.Errorf("expected host error")
	}
}

// ---------- Phase 2e: template trigger regex quoting ----------

func TestTemplateTrigger(t *testing.T) {
	cfg := json.RawMessage(`{"did":"02899962638"}`)
	trig, err := templateTrigger("did_forward", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(trig, "02899962638") {
		t.Errorf("trigger missing did: %q", trig)
	}
	// Reject raw XML/regex meta sneaking through.
	bad := json.RawMessage(`{"did":".*"}`)
	if _, err := templateTrigger("did_forward", bad); err == nil {
		t.Errorf("expected rejection of regex meta")
	}
	badSlug := json.RawMessage(`{"trigger":"../etc"}`)
	if _, err := templateTrigger("ring_group", badSlug); err == nil {
		t.Errorf("expected ring_group slug refusal")
	}
	goodSlug := json.RawMessage(`{"trigger":"sales_queue"}`)
	trig2, err := templateTrigger("ring_group", goodSlug)
	if err != nil {
		t.Fatal(err)
	}
	if trig2 != "^sales_queue$" {
		t.Errorf("trigger: %q", trig2)
	}
}

func TestFirstNonZero(t *testing.T) {
	if firstNonZero(0, 5060) != 5060 {
		t.Fail()
	}
	if firstNonZero(5080, 5060) != 5080 {
		t.Fail()
	}
}

// ---------- Phase 2f: media validator ----------

// Minimal valid WAV header builder for tests. fmt chunk with PCM mono 8kHz
// 16-bit + a small data chunk.
func makeWAV(ch, sr, bps int, samples int) []byte {
	byteRate := sr * ch * bps / 8
	blockAlign := ch * bps / 8
	dataBytes := samples * blockAlign
	buf := make([]byte, 0, 44+dataBytes)
	le16 := func(v int) []byte { return []byte{byte(v), byte(v >> 8)} }
	le32 := func(v int) []byte {
		return []byte{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}
	}
	buf = append(buf, []byte("RIFF")...)
	buf = append(buf, le32(36+dataBytes)...)
	buf = append(buf, []byte("WAVE")...)
	buf = append(buf, []byte("fmt ")...)
	buf = append(buf, le32(16)...)
	buf = append(buf, le16(1)...)      // PCM
	buf = append(buf, le16(ch)...)
	buf = append(buf, le32(sr)...)
	buf = append(buf, le32(byteRate)...)
	buf = append(buf, le16(blockAlign)...)
	buf = append(buf, le16(bps)...)
	buf = append(buf, []byte("data")...)
	buf = append(buf, le32(dataBytes)...)
	for i := 0; i < dataBytes; i++ {
		buf = append(buf, 0)
	}
	return buf
}

func TestValidateAudio_GoodWAV(t *testing.T) {
	cases := []struct{ sr int }{{8000}, {16000}, {48000}}
	for _, c := range cases {
		info, err := validateAudioBytes(makeWAV(1, c.sr, 16, c.sr/4)) // ~250ms
		if err != nil {
			t.Fatalf("sr=%d expected ok: %v", c.sr, err)
		}
		if info.Kind != "wav" || info.SampleRate != c.sr || info.Channels != 1 || info.BitsPerSample != 16 {
			t.Errorf("sr=%d got %+v", c.sr, info)
		}
	}
}

func TestValidateAudio_RejectsBadWAV(t *testing.T) {
	bad := [][]byte{
		[]byte("not a wav"),
		makeWAV(2, 8000, 16, 100),  // stereo
		makeWAV(1, 22050, 16, 100), // bad sample rate
		makeWAV(1, 8000, 24, 100),  // 24-bit
		[]byte{},
	}
	for i, b := range bad {
		if _, err := validateAudioBytes(b); err == nil {
			t.Errorf("case %d: expected rejection", i)
		}
	}
}

func TestValidateAudio_MP3(t *testing.T) {
	// ID3 tag
	mp3 := append([]byte("ID3\x04\x00\x00"), make([]byte, 100)...)
	info, err := validateAudioBytes(mp3)
	if err != nil || info.Kind != "mp3" {
		t.Fatalf("id3: %v %+v", err, info)
	}
	// Frame sync — pad to >=12 bytes to clear the generic too-small guard.
	syn := append([]byte{0xFF, 0xFB, 0x90, 0x00}, make([]byte, 16)...)
	info, err = validateAudioBytes(syn)
	if err != nil || info.Kind != "mp3" {
		t.Fatalf("syn: %v %+v", err, info)
	}
}

func TestSanitizeOriginal(t *testing.T) {
	cases := map[string]string{
		"hello.wav":       "hello.wav",
		"../../etc/passwd":"passwd",
		"/root/foo":       "foo",
		"a\x00b":          "ab",
	}
	for in, want := range cases {
		if got := sanitizeOriginal(in); got != want {
			t.Errorf("sanitize(%q)=%q want %q", in, got, want)
		}
	}
}

// ---------- Phase 2f: ESL sofia-status parser ----------

func TestParseSofiaStatus(t *testing.T) {
	out := `
                 Name	   Type	                                  Data	State
======================================================================================
                 external	profile	 sip:mod_sofia@43.240.117.122:15080	RUNNING (0)
        external::t3_demo_trunk_1	gateway	 sip:demo@203.0.113.5:5060	TRYING (retry: 19s)
        external::callbot	gateway	 sip:FreeSWITCH@103.69.97.113:5080	NOREG
     external::oneconnect	gateway	 sip:oneconnect@125.212.225.105:33333	NOREG
                 internal	profile	 sip:mod_sofia@43.240.117.122:15060	RUNNING (10)
`
	rows := parseSofiaStatus(out)
	if len(rows) != 3 {
		t.Fatalf("want 3 gateway rows, got %d: %+v", len(rows), rows)
	}
	wantGW := map[string]string{
		"t3_demo_trunk_1": "external",
		"callbot":         "external",
		"oneconnect":      "external",
	}
	for _, r := range rows {
		if wantGW[r.Gateway] != r.Profile {
			t.Errorf("row %+v: want profile %q", r, wantGW[r.Gateway])
		}
	}
}

// Real captures from the VPS, abbreviated.
const gwOneConnect = `=============================================================
Name    	oneconnect
Profile 	external
Scheme  	Digest
State   	NOREG
Status  	UP
PingFreq	25
PingTime	3.40
PingState	1/1/1
Uptime  	347199s
CallsIN 	0
CallsOUT	11
FailedCallsIN	0
FailedCallsOUT	6
=============================================================`

const gwCallbot = `Name	callbot
Profile	external
State	NOREG
Status	DOWN (ping)
PingFreq	25
PingTime	0.00
PingState	1/0/1
Uptime	0s
CallsOUT	0
FailedCallsOUT	2`

const gwTrying = `Name	t3_demo_trunk_1
Profile	external
State	TRYING
Status	DOWN
PingFreq	25
PingTime	0.00
PingState	1/0/1
Uptime	0s
CallsOUT	0
FailedCallsOUT	0`

const gwReged = `Name	acme_real
Profile	external
State	REGED
Status	UP
PingFreq	0
PingTime	0.00
Uptime	120s`

const gwFailWait = `Name	gone
Profile	external
State	FAIL_WAIT (retry: 15s)
Status	DOWN
PingFreq	25
PingTime	0.00
PingState	1/0/1
Uptime	0s`

const gwIPAuthNoPing = `Name	legacy_ipauth
Profile	external
State	NOREG
Status	DOWN
PingFreq	0
PingTime	0.00
Uptime	0s`

// Classify cases: (text, expectedBadge, substring of reason)
func TestClassifyBadge(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"oneconnect NOREG+pingUP", gwOneConnect, "up"},
		{"callbot NOREG+pingDOWN", gwCallbot, "down"},
		{"demo_trunk TRYING fresh", gwTrying, "trying"},
		{"acme REGED", gwReged, "up"},
		{"FAIL_WAIT", gwFailWait, "down"},
		{"IP-auth without ping", gwIPAuthNoPing, "unreg"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := parseGatewayDetail(c.raw)
			if d == nil {
				t.Fatalf("parse returned nil")
			}
			got := classifyBadge(d)
			if got.Badge != c.want {
				t.Errorf("badge = %q (%s) want %q", got.Badge, got.Reason, c.want)
			}
			if got.Reason == "" {
				t.Errorf("reason empty")
			}
		})
	}
}

func TestParseGatewayDetail_Fields(t *testing.T) {
	d := parseGatewayDetail(gwOneConnect)
	if d.Name != "oneconnect" || d.State != "NOREG" || d.Status != "UP" {
		t.Errorf("name/state/status: %+v", d)
	}
	if d.PingFreq != 25 || !d.HasPing {
		t.Errorf("ping: %+v", d)
	}
	if d.PingTimeMS < 3 || d.PingTimeMS > 4 {
		t.Errorf("ping_time: %v", d.PingTimeMS)
	}
	if d.UptimeSec != 347199 {
		t.Errorf("uptime: %v", d.UptimeSec)
	}
	if d.CallsOut != 11 || d.FailedCallsOut != 6 {
		t.Errorf("calls: %+v", d)
	}
}

func TestParseContentLength(t *testing.T) {
	h := "Content-Type: api/response\nContent-Length: 42\n"
	if parseContentLength(h) != 42 {
		t.Fail()
	}
	if parseContentLength("Content-Type: foo\n") != 0 {
		t.Fail()
	}
}

// ---------------- Phase 2h ----------------

func TestRecordingPathFromRel_Safe(t *testing.T) {
	os.Setenv("MEDIA_ROOT", "/tmp/rec-test-safe")
	defer os.Unsetenv("MEDIA_ROOT")

	// Legit: tenant 3 asking for its own file.
	p, err := recordingPathFromRel(3, "tenant_3/2026-12-02/u.wav")
	if err != nil || p != "/tmp/rec-test-safe/tenant_3/2026-12-02/u.wav" {
		t.Fatalf("legit path: err=%v p=%q", err, p)
	}
}

func TestRecordingPathFromRel_RejectsTraversal(t *testing.T) {
	os.Setenv("MEDIA_ROOT", "/tmp/rec-test-trav")
	defer os.Unsetenv("MEDIA_ROOT")

	cases := []string{
		"../etc/passwd",
		"tenant_3/../tenant_4/u.wav",
		"tenant_3/../../etc/passwd",
		"/etc/passwd",
		"tenant_3/sub/../../../etc/passwd",
		"",
		".",
	}
	for _, rel := range cases {
		if _, err := recordingPathFromRel(3, rel); err == nil {
			t.Errorf("expected rejection for %q", rel)
		}
	}
}

func TestRecordingPathFromRel_RejectsOtherTenant(t *testing.T) {
	os.Setenv("MEDIA_ROOT", "/tmp/rec-test-other")
	defer os.Unsetenv("MEDIA_ROOT")
	// tenant 3 asking for tenant_4's file.
	if _, err := recordingPathFromRel(3, "tenant_4/2026-12-02/u.wav"); err == nil {
		t.Fatalf("tenant leak must be rejected")
	}
}

func TestRecordingUUIDParsing(t *testing.T) {
	m := recordingUUIDRe.FindString("20261201T082203_b4a198e3-1111-2222-3333-444455556666.wav")
	if m != "b4a198e3-1111-2222-3333-444455556666" {
		t.Fatalf("got %q", m)
	}
	m = recordingUUIDRe.FindString("nope_no_uuid_here.wav")
	if m != "" {
		t.Fatalf("expected no match, got %q", m)
	}
}

func TestTenantRecordingDir(t *testing.T) {
	os.Setenv("MEDIA_ROOT", "/var/lib/freeswitch/recordings")
	defer os.Unsetenv("MEDIA_ROOT")
	got := tenantRecordingDir(7)
	want := "/var/lib/freeswitch/recordings/tenant_7"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}
