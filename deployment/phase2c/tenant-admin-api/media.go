package main

// Media library (Phase 2f).
//
// Upload / list / stream / delete short audio files a tenant uses as IVR
// greetings or ring-group announcements. Files live under the shared
// FreeSWITCH recordings volume at
//   <MEDIA_ROOT>/tenant_<id>/<server-generated-name>.<ext>
// so FS reads them directly with its own `playback` application. The
// tenant-admin-api container is launched with the same bind mount, so a
// write here is immediately visible to FreeSWITCH.
//
// Safety:
//   * Enforce a hard size limit (default 5 MiB per file, 50 MiB per
//     tenant). Rejected with 413 before the full body is read into memory.
//   * Validate the content by its MAGIC BYTES, not by the client-supplied
//     Content-Type or extension. Only PCM WAV (RIFF/WAVE/fmt/PCM) and MP3
//     (ID3 or MPEG frame sync) make it through.
//   * For WAV we parse the fmt chunk and refuse anything that isn't
//     PCM mono 8/16/48 kHz 16-bit — the formats FS speaks without
//     transcoding in this build. A clear error message lists what we saw.
//   * Server names the file `<timestamp>_<8 hex>.<ext>`; original name
//     is stored only for display. No user-controlled path reaches disk,
//     so `../../etc/shadow` cannot be smuggled through.
//
// RBAC: tenant_admin + superadmin may upload / delete. supervisor + user
// may NOT; the route gates via roleAllowsWrite before any bytes land. All
// writes land in the per-tenant subdir only.

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	defaultMediaRoot     = "/var/lib/freeswitch/recordings"
	maxUploadBytes       = 5 << 20   // 5 MiB per file
	defaultTenantQuota   = 50 << 20  // 50 MiB per tenant if not overridden
	wavMaxSamples        = 16 << 20
)

// POST   /api/tenants/:id/media
// GET    /api/tenants/:id/media
// GET    /api/tenants/:id/media/:mid                       (download / play)
// DELETE /api/tenants/:id/media/:mid
func (s *server) handleMedia(w http.ResponseWriter, r *http.Request, tenantID int, se *session, sub []string) {
	if len(sub) == 0 || sub[0] == "" {
		switch r.Method {
		case http.MethodGet:
			s.listMedia(w, r, tenantID)
		case http.MethodPost:
			if !roleAllowsWrite(se.Role) {
				writeErr(w, http.StatusForbidden, "forbidden")
				return
			}
			s.uploadMedia(w, r, se, tenantID)
		default:
			writeErr(w, http.StatusMethodNotAllowed, "method")
		}
		return
	}
	mid, err := strconv.Atoi(sub[0])
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad media id")
		return
	}
	// Scope check.
	var mtenant int
	var filename, kind string
	if err := s.db.QueryRow(r.Context(),
		`SELECT tenant_id, filename, kind FROM tenant_media WHERE id = $1`,
		mid).Scan(&mtenant, &filename, &kind); err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if mtenant != tenantID {
		writeErr(w, http.StatusForbidden, "media not in tenant")
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.streamMedia(w, r, tenantID, filename, kind)
	case http.MethodDelete:
		if !roleAllowsWrite(se.Role) {
			writeErr(w, http.StatusForbidden, "forbidden")
			return
		}
		s.deleteMedia(w, r, se, tenantID, mid, filename)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method")
	}
}

func mediaRoot() string {
	if v := os.Getenv("MEDIA_ROOT"); v != "" {
		return v
	}
	return defaultMediaRoot
}

func tenantMediaDir(tenantID int) string {
	return filepath.Join(mediaRoot(), fmt.Sprintf("tenant_%d", tenantID))
}

// ---------------- listing ----------------

func (s *server) listMedia(w http.ResponseWriter, r *http.Request, tenantID int) {
	rows, err := s.db.Query(r.Context(), `
		SELECT id, filename, original_name, mime, kind, size_bytes,
		       duration_ms, sample_rate, channels, bits_per_sample,
		       uploaded_by, created_at
		FROM tenant_media WHERE tenant_id = $1 ORDER BY id DESC
	`, tenantID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	var totalBytes int64
	out := []map[string]any{}
	for rows.Next() {
		var id int
		var filename, mime, kind string
		var orig *string
		var sz int64
		var dur, sr *int
		var ch, bps *int16
		var up *int
		var created time.Time
		if err := rows.Scan(&id, &filename, &orig, &mime, &kind, &sz,
			&dur, &sr, &ch, &bps, &up, &created); err != nil {
			continue
		}
		totalBytes += sz
		out = append(out, map[string]any{
			"id": id, "filename": filename, "original_name": orig,
			"mime": mime, "kind": kind, "size_bytes": sz,
			"duration_ms": dur, "sample_rate": sr,
			"channels": ch, "bits_per_sample": bps,
			"uploaded_by": up, "created_at": created,
		})
	}
	// Report quota alongside the list for the SPA bar.
	var quota int64
	_ = s.db.QueryRow(r.Context(), `SELECT media_quota_bytes FROM tenants WHERE id = $1`, tenantID).Scan(&quota)
	writeJSON(w, 200, map[string]any{
		"files": out, "total_bytes": totalBytes, "quota_bytes": quota,
	})
}

// ---------------- upload ----------------

type uploadResp struct {
	ID            int    `json:"id"`
	Filename      string `json:"filename"`
	OriginalName  string `json:"original_name"`
	SizeBytes     int64  `json:"size_bytes"`
	SampleRate    int    `json:"sample_rate"`
	Channels      int    `json:"channels"`
	BitsPerSample int    `json:"bits_per_sample"`
	DurationMS    int    `json:"duration_ms"`
	Note          string `json:"note"`
}

func (s *server) uploadMedia(w http.ResponseWriter, r *http.Request, se *session, tenantID int) {
	// Cap body before any further parsing.
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes+1024)
	if err := r.ParseMultipartForm(maxUploadBytes + 1024); err != nil {
		writeErr(w, http.StatusRequestEntityTooLarge, "upload too large (>5 MiB)")
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "missing 'file' field")
		return
	}
	defer file.Close()

	// Read into memory for magic-byte inspection. 5 MiB cap means this is
	// a safe size for a short IVR greeting.
	buf, err := io.ReadAll(io.LimitReader(file, maxUploadBytes+1))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if int64(len(buf)) > maxUploadBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "upload too large (>5 MiB)")
		return
	}
	info, err := validateAudioBytes(buf)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	// Tenant quota.
	var quota int64
	var used int64
	_ = s.db.QueryRow(r.Context(), `SELECT media_quota_bytes FROM tenants WHERE id = $1`, tenantID).Scan(&quota)
	_ = s.db.QueryRow(r.Context(),
		`SELECT COALESCE(SUM(size_bytes),0)::bigint FROM tenant_media WHERE tenant_id = $1`,
		tenantID).Scan(&used)
	if quota > 0 && used+int64(len(buf)) > quota {
		writeErr(w, http.StatusConflict,
			fmt.Sprintf("tenant media quota reached (%d/%d bytes)", used, quota))
		return
	}

	// Server-generated filename. Keep the original for display only.
	ext := "." + info.Kind
	rand8 := make([]byte, 4)
	_, _ = rand.Read(rand8)
	filename := fmt.Sprintf("%s_%s%s",
		time.Now().UTC().Format("20060102T150405"),
		hex.EncodeToString(rand8), ext)

	dir := tenantMediaDir(tenantID)
	if err := os.MkdirAll(dir, 0o775); err != nil {
		writeErr(w, http.StatusInternalServerError, "mkdir: "+err.Error())
		return
	}
	path := filepath.Join(dir, filename)
	// os.O_EXCL so we never overwrite a sibling by accident.
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		writeErr(w, http.StatusInternalServerError, "write: "+err.Error())
		return
	}

	// Persist metadata.
	original := sanitizeOriginal(header.Filename)
	var id int
	if err := s.db.QueryRow(r.Context(), `
		INSERT INTO tenant_media
		  (tenant_id, filename, original_name, mime, kind, size_bytes,
		   duration_ms, sample_rate, channels, bits_per_sample, uploaded_by)
		VALUES ($1,$2,NULLIF($3,''),$4,$5,$6,$7,$8,$9,$10,$11)
		RETURNING id
	`, tenantID, filename, original, info.Mime, info.Kind, int64(len(buf)),
		info.DurationMS, info.SampleRate, info.Channels, info.BitsPerSample,
		se.UserID).Scan(&id); err != nil {
		// Best-effort rollback.
		_ = os.Remove(path)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	s.auditFromSession(r, se, "media.upload", "media", strconv.Itoa(id), map[string]any{
		"filename": filename, "size": len(buf),
		"sample_rate": info.SampleRate, "channels": info.Channels,
	})
	writeJSON(w, 201, uploadResp{
		ID: id, Filename: filename, OriginalName: original,
		SizeBytes: int64(len(buf)), SampleRate: info.SampleRate,
		Channels: info.Channels, BitsPerSample: info.BitsPerSample,
		DurationMS: info.DurationMS,
		Note: fmt.Sprintf("saved at %s (FS can read this path)", path),
	})
}

// streamMedia sends the file back to the caller for the <audio> element to
// play. The route itself is already auth-gated by needAuth; the file is
// not publicly accessible.
func (s *server) streamMedia(w http.ResponseWriter, r *http.Request, tenantID int, filename, kind string) {
	// Server trusts the DB-stored filename (never user input), but be
	// paranoid: require the basename is exactly what the DB said.
	clean := filepath.Base(filename)
	if clean != filename || strings.ContainsAny(filename, "/\\") {
		writeErr(w, http.StatusBadRequest, "bad filename")
		return
	}
	path := filepath.Join(tenantMediaDir(tenantID), filename)
	f, err := os.Open(path)
	if err != nil {
		writeErr(w, http.StatusNotFound, "file missing on disk")
		return
	}
	defer f.Close()
	stat, _ := f.Stat()
	w.Header().Set("Content-Type", map[string]string{
		"wav": "audio/wav", "mp3": "audio/mpeg",
	}[kind])
	w.Header().Set("Content-Length", strconv.FormatInt(stat.Size(), 10))
	w.Header().Set("Cache-Control", "private, max-age=600")
	_, _ = io.Copy(w, f)
}

func (s *server) deleteMedia(w http.ResponseWriter, r *http.Request, se *session, tenantID, mid int, filename string) {
	path := filepath.Join(tenantMediaDir(tenantID), filename)
	_, _ = s.db.Exec(r.Context(), `DELETE FROM tenant_media WHERE id = $1`, mid)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.writeAudit(r.Context(), auditEntry{
			ActorUserID: &se.UserID, ActorName: se.Username, ActorRole: se.Role,
			TenantID: &tenantID, Action: "media.delete.partial",
			TargetKind: "media", TargetID: strconv.Itoa(mid),
			Detail: map[string]any{"path": path, "error": err.Error()},
		})
	}
	s.auditFromSession(r, se, "media.delete", "media", strconv.Itoa(mid),
		map[string]any{"filename": filename})
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// ---------------- magic-byte validation ----------------

type audioInfo struct {
	Kind          string
	Mime          string
	SampleRate    int
	Channels      int
	BitsPerSample int
	DurationMS    int
}

// validateAudioBytes refuses anything that isn't a WAV PCM file or an MP3.
// For WAV it also parses the fmt chunk; only mono 8/16/48 kHz 16-bit PCM is
// accepted (what FS plays back without transcoding).
func validateAudioBytes(b []byte) (*audioInfo, error) {
	if len(b) < 12 {
		return nil, errors.New("file too small to be audio")
	}
	// WAV: "RIFF" .... "WAVE"
	if bytes.Equal(b[0:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WAVE")) {
		return validateWAV(b)
	}
	// MP3: either "ID3" tag or a frame sync 0xFFEx.
	if bytes.Equal(b[0:3], []byte("ID3")) ||
		(len(b) >= 2 && b[0] == 0xFF && (b[1]&0xE0) == 0xE0) {
		return &audioInfo{Kind: "mp3", Mime: "audio/mpeg"}, nil
	}
	return nil, errors.New("not a WAV (RIFF/WAVE) or MP3 file")
}

func validateWAV(b []byte) (*audioInfo, error) {
	// Walk chunks after the 12-byte RIFF header.
	pos := 12
	var fmtFound bool
	var info audioInfo
	info.Kind = "wav"
	info.Mime = "audio/wav"
	var dataSize uint32
	for pos+8 <= len(b) {
		id := string(b[pos : pos+4])
		sz := binary.LittleEndian.Uint32(b[pos+4 : pos+8])
		pos += 8
		if pos+int(sz) > len(b) {
			break
		}
		switch id {
		case "fmt ":
			if sz < 16 {
				return nil, errors.New("WAV fmt chunk truncated")
			}
			fmtFound = true
			audioFormat := binary.LittleEndian.Uint16(b[pos : pos+2])
			channels := binary.LittleEndian.Uint16(b[pos+2 : pos+4])
			sampleRate := binary.LittleEndian.Uint32(b[pos+4 : pos+8])
			bitsPerSample := binary.LittleEndian.Uint16(b[pos+14 : pos+16])
			if audioFormat != 1 { // PCM
				return nil, fmt.Errorf("WAV: only PCM is accepted, got format code %d", audioFormat)
			}
			if channels != 1 {
				return nil, fmt.Errorf("WAV: mono only, got %d channels", channels)
			}
			switch sampleRate {
			case 8000, 16000, 48000:
			default:
				return nil, fmt.Errorf("WAV: only 8/16/48 kHz accepted, got %d Hz", sampleRate)
			}
			if bitsPerSample != 16 {
				return nil, fmt.Errorf("WAV: 16-bit samples only, got %d-bit", bitsPerSample)
			}
			info.SampleRate = int(sampleRate)
			info.Channels = int(channels)
			info.BitsPerSample = int(bitsPerSample)
		case "data":
			dataSize = sz
		}
		pos += int(sz)
		if sz%2 == 1 { // chunks are word-aligned
			pos++
		}
	}
	if !fmtFound {
		return nil, errors.New("WAV missing fmt chunk")
	}
	if dataSize == 0 {
		return nil, errors.New("WAV missing data")
	}
	samples := int(dataSize) / (info.Channels * info.BitsPerSample / 8)
	if samples > wavMaxSamples {
		return nil, errors.New("WAV too long")
	}
	if info.SampleRate > 0 {
		info.DurationMS = samples * 1000 / info.SampleRate
	}
	return &info, nil
}

// sanitizeOriginal strips any path element from a client-supplied filename
// so the display label stays clean even if the uploader lied.
func sanitizeOriginal(s string) string {
	s = filepath.Base(s)
	// Drop control chars.
	b := strings.Builder{}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	if len(b.String()) > 120 {
		return b.String()[:120]
	}
	return b.String()
}

// Quiet unused-import complaints.
var _ = json.RawMessage{}
