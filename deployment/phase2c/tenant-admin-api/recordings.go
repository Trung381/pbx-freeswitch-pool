package main

// Phase 2h — per-tenant call recordings.
//
// FS writes call recordings to
//   <MEDIA_ROOT>/tenant_<id>/<yyyy-mm-dd>/<uuid>.wav
// and the dialplan writer in extensions.go already emits that path. This
// file owns:
//
//   * /api/tenants/:id/recordings            — list + filter
//   * /api/tenants/:id/recordings/:rid       — GET: stream, DELETE: delete
//   * /api/tenants/:id/recordings/scan       — POST (superadmin): re-index
//                                              files on disk into the DB
//   * /api/tenants/:id/recordings/cleanup    — POST: run retention now
//                                              (admins: dry_run only;
//                                               superadmin: also live)
//   * /api/portal/recordings                 — end-user portal list
//   * /api/portal/recordings/:rid            — end-user stream (own ext only)
//
// It also runs a background cleanup goroutine (recordingSweeper) every
// hour that enforces retention, deletes CDR rows older than
// cdr_retention_days and prunes orphan files. It serializes across any
// future replica via tenant_recording_job_lock.
//
// Security:
//   * Every filesystem path is resolved with filepath.Clean + a prefix
//     check against the tenant directory — no traversal.
//   * A recording row and its file can only be deleted by superadmin or the
//     owning tenant_admin.
//   * The end-user portal is scoped by its session's ext number; a user
//     NEVER sees another user's recording.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// recordingSweepInterval is how often the background job runs.
// Overridable so tests can tick it faster.
var recordingSweepInterval = time.Hour

// --- path helpers ---

// recordingRoot returns the base dir that holds tenant_<id>/...
// Shares the same env var as media so tenants only have one tree on disk.
func recordingRoot() string { return mediaRoot() }

func tenantRecordingDir(tenantID int) string {
	return filepath.Join(recordingRoot(), fmt.Sprintf("tenant_%d", tenantID))
}

// recordingPathFromRel resolves rel (e.g. "tenant_3/2026-12-02/u.wav") against
// MEDIA_ROOT and refuses anything that escapes the tenant dir.
func recordingPathFromRel(tenantID int, rel string) (string, error) {
	// Treat "/foo" as-is from root only after cleaning. filepath.Clean handles
	// "..", repeated slashes, trailing slashes, and keeps it platform-safe.
	clean := filepath.Clean("/" + rel)
	clean = strings.TrimPrefix(clean, "/")
	if clean == "" || clean == "." {
		return "", errors.New("empty path")
	}
	full := filepath.Join(recordingRoot(), clean)
	tdir := tenantRecordingDir(tenantID) + string(os.PathSeparator)
	if !strings.HasPrefix(full+string(os.PathSeparator), tdir) &&
		full != strings.TrimSuffix(tdir, string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes tenant dir: %s", rel)
	}
	return full, nil
}

// --- list / filter ---

type recordingRow struct {
	ID         int       `json:"id"`
	CallUUID   *string   `json:"call_uuid"`
	ExtNumber  *string   `json:"ext_number"`
	CallerNum  *string   `json:"caller_num"`
	DestNum    *string   `json:"dest_num"`
	Direction  *string   `json:"direction"`
	DurationS  *int      `json:"duration_s"`
	Bytes      int64     `json:"bytes"`
	RelPath    string    `json:"rel_path"`
	RecordedAt time.Time `json:"recorded_at"`
}

// GET /api/tenants/:id/recordings?from=YYYY-MM-DD&to=YYYY-MM-DD&ext=1001
func (s *server) listRecordings(w http.ResponseWriter, r *http.Request, tenantID int, se *session, extFilter string) {
	ctx := r.Context()
	q := `SELECT id, call_uuid::text, ext_number, caller_num, dest_num,
	             direction, duration_s, bytes, rel_path, recorded_at
	      FROM tenant_recordings
	      WHERE tenant_id = $1 AND deleted_at IS NULL`
	args := []any{tenantID}
	i := 2
	if v := r.URL.Query().Get("from"); v != "" {
		q += fmt.Sprintf(" AND recorded_at >= $%d", i)
		args = append(args, v)
		i++
	}
	if v := r.URL.Query().Get("to"); v != "" {
		q += fmt.Sprintf(" AND recorded_at < ($%d::date + 1)", i)
		args = append(args, v)
		i++
	}
	ext := extFilter
	if ext == "" {
		ext = r.URL.Query().Get("ext")
	}
	if ext != "" {
		q += fmt.Sprintf(" AND ext_number = $%d", i)
		args = append(args, ext)
		i++
	}
	q += " ORDER BY recorded_at DESC LIMIT 500"
	rows, err := s.db.Query(ctx, q, args...)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []recordingRow{}
	var total int64
	for rows.Next() {
		var rr recordingRow
		var callUUID *string
		if err := rows.Scan(&rr.ID, &callUUID, &rr.ExtNumber,
			&rr.CallerNum, &rr.DestNum, &rr.Direction,
			&rr.DurationS, &rr.Bytes, &rr.RelPath, &rr.RecordedAt); err != nil {
			continue
		}
		rr.CallUUID = callUUID
		total += rr.Bytes
		out = append(out, rr)
	}
	// Report quota + usage alongside the list so the UI can show a bar.
	var quota, used int64
	var retention int
	var enabled bool
	var overflow string
	_ = s.db.QueryRow(ctx, `
		SELECT recording_quota_bytes, recording_retention_days,
		       recording_enabled, recording_overflow
		FROM tenants WHERE id = $1`, tenantID,
	).Scan(&quota, &retention, &enabled, &overflow)
	_ = s.db.QueryRow(ctx, `
		SELECT COALESCE(SUM(bytes),0) FROM tenant_recordings
		WHERE tenant_id = $1 AND deleted_at IS NULL`, tenantID).Scan(&used)
	writeJSON(w, 200, map[string]any{
		"recordings":     out,
		"filter_total":   total,
		"used_bytes":     used,
		"quota_bytes":    quota,
		"retention_days": retention,
		"enabled":        enabled,
		"overflow":       overflow,
	})
}

// --- streaming / delete ---

func (s *server) streamRecording(w http.ResponseWriter, r *http.Request, tenantID, rid int) {
	var rel string
	if err := s.db.QueryRow(r.Context(),
		`SELECT rel_path FROM tenant_recordings
		 WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL`,
		rid, tenantID).Scan(&rel); err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	full, err := recordingPathFromRel(tenantID, rel)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	f, err := os.Open(full)
	if err != nil {
		writeErr(w, http.StatusNotFound, "file missing on disk")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	// Content-Disposition inline so <audio> can play; filename gives save-as.
	w.Header().Set("Content-Disposition",
		fmt.Sprintf("inline; filename=%q", filepath.Base(rel)))
	http.ServeContent(w, r, filepath.Base(rel), st.ModTime(), f)
}

func (s *server) deleteRecording(w http.ResponseWriter, r *http.Request, se *session, tenantID, rid int) {
	ctx := r.Context()
	var rel string
	if err := s.db.QueryRow(ctx,
		`SELECT rel_path FROM tenant_recordings
		 WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL`,
		rid, tenantID).Scan(&rel); err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	full, err := recordingPathFromRel(tenantID, rel)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Soft-delete DB row first, then unlink. If the unlink fails the next
	// sweeper pass picks it up.
	if _, err := s.db.Exec(ctx,
		`UPDATE tenant_recordings SET deleted_at = now() WHERE id = $1`,
		rid); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.writeAudit(ctx, auditEntry{
			ActorUserID: &se.UserID, ActorName: se.Username, ActorRole: se.Role,
			TenantID:   &tenantID,
			Action:     "recording.delete.partial",
			TargetKind: "recording", TargetID: strconv.Itoa(rid),
			Detail: map[string]any{"path": full, "error": err.Error()},
		})
	}
	s.auditFromSession(r, se, "recording.delete", "recording", strconv.Itoa(rid),
		map[string]any{"rel_path": rel})
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// --- POST /scan: backfill every file on disk into tenant_recordings ---
//
// Any file matching MEDIA_ROOT/tenant_<id>/**/*.wav  becomes a row for
// tenant <id>. Files sitting directly under MEDIA_ROOT (legacy phase 2g
// recordings written to the flat dir) are assigned to tenant 1 (default).
//
// The call_uuid is parsed from the filename. Everything idempotent.
func (s *server) scanRecordings(w http.ResponseWriter, r *http.Request, se *session) {
	if se.Role != "superadmin" {
		writeErr(w, http.StatusForbidden, "superadmin only")
		return
	}
	summary, err := s.runRecordingScan(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditFromSession(r, se, "recording.scan", "recording", "*", summary)
	writeJSON(w, 200, summary)
}

var recordingUUIDRe = regexp.MustCompile(
	`([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})`)

func (s *server) runRecordingScan(ctx context.Context) (map[string]any, error) {
	root := recordingRoot()
	indexed := 0
	legacy := 0
	skipped := 0

	// Known tenant IDs from DB (so a stray tenant_99 folder doesn't create one).
	tenantIDs := map[int]bool{}
	rows, err := s.db.Query(ctx, `SELECT id FROM tenants`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err == nil {
			tenantIDs[id] = true
		}
	}
	rows.Close()

	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // ignore unreadable entries
		}
		if d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(p), ".wav") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		// Which tenant does this file belong to? Call recordings live under
		// tenant_<id>/<yyyy-mm-dd>/ (depth 2 inside the tenant dir). Media
		// library uploads live directly under tenant_<id>/ (depth 1) and
		// are already tracked in tenant_media, so we skip them here.
		var tenantID int
		parts := strings.Split(rel, string(os.PathSeparator))
		if strings.HasPrefix(parts[0], "tenant_") {
			if len(parts) < 3 {
				// Media library file, not a call recording.
				skipped++
				return nil
			}
			n, convErr := strconv.Atoi(strings.TrimPrefix(parts[0], "tenant_"))
			if convErr != nil || !tenantIDs[n] {
				skipped++
				return nil
			}
			tenantID = n
		} else {
			// Legacy flat-file recording. Owner is the default tenant.
			tenantID = 1
			legacy++
		}
		st, statErr := d.Info()
		if statErr != nil {
			skipped++
			return nil
		}
		var uuid *string
		if m := recordingUUIDRe.FindString(filepath.Base(p)); m != "" {
			cp := m
			uuid = &cp
		}
		// Upsert on rel_path.
		if _, err := s.db.Exec(ctx, `
			INSERT INTO tenant_recordings
			    (tenant_id, call_uuid, bytes, rel_path, recorded_at)
			VALUES ($1, $2::uuid, $3, $4, $5)
			ON CONFLICT (rel_path) DO UPDATE
			    SET bytes = EXCLUDED.bytes,
			        deleted_at = NULL
			`, tenantID, uuid, st.Size(), rel, st.ModTime()); err != nil {
			skipped++
			return nil
		}
		indexed++
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Enrich from CDR: bind ext_number/caller/dest/direction/duration via call_uuid.
	// Safe to re-run — only sets fields that are still NULL.
	_, _ = s.db.Exec(ctx, `
		UPDATE tenant_recordings tr
		   SET ext_number  = COALESCE(tr.ext_number,
		        CASE WHEN cdr_direction_of(c.destination_number) = 'inbound'
		             THEN c.destination_number
		             ELSE c.caller_id_number END),
		       caller_num  = COALESCE(tr.caller_num, c.caller_id_number),
		       dest_num    = COALESCE(tr.dest_num, c.destination_number),
		       direction   = COALESCE(tr.direction, cdr_direction_of(c.destination_number)),
		       duration_s  = COALESCE(tr.duration_s, c.duration)
		  FROM cdr c
		 WHERE c.uuid = tr.call_uuid
		   AND tr.ext_number IS NULL`)
	return map[string]any{
		"indexed_or_updated": indexed,
		"legacy_flat_files":  legacy,
		"skipped":            skipped,
		"root":               root,
	}, nil
}

// --- cleanup / retention ---

type cleanupSummary struct {
	Started        time.Time       `json:"started"`
	Finished       time.Time       `json:"finished"`
	DryRun         bool            `json:"dry_run"`
	Tenants        []tenantCleanup `json:"tenants"`
	OrphanFiles    int             `json:"orphan_files"`
	OrphanBytes    int64           `json:"orphan_bytes"`
	CDRRowsDeleted int64           `json:"cdr_rows_deleted"`
}

type tenantCleanup struct {
	TenantID      int    `json:"tenant_id"`
	Slug          string `json:"slug"`
	RetentionDeld int    `json:"retention_deleted"`
	QuotaDeld     int    `json:"quota_deleted"`
	BytesFreed    int64  `json:"bytes_freed"`
	QuotaAction   string `json:"quota_action"` // "stop" | "rotate" | "none"
	QuotaFlipped  bool   `json:"recording_disabled"`
	UsedBytes     int64  `json:"used_bytes_after"`
	QuotaBytes    int64  `json:"quota_bytes"`
}

var recordingJobMu sync.Mutex

// runRecordingCleanup enforces retention + quota + CDR retention + orphan
// deletion. Called from the goroutine and the admin endpoint.
func (s *server) runRecordingCleanup(ctx context.Context, dryRun bool) (*cleanupSummary, error) {
	// In-process guard. The DB table tenant_recording_job_lock gives us the
	// story across replicas when we grow one, but for now one process = one
	// goroutine is enough.
	if !recordingJobMu.TryLock() {
		return nil, errors.New("recording cleanup already running")
	}
	defer recordingJobMu.Unlock()
	sum := &cleanupSummary{Started: time.Now().UTC(), DryRun: dryRun, Tenants: []tenantCleanup{}}

	// 1) Per-tenant retention + quota.
	rows, err := s.db.Query(ctx, `
		SELECT id, slug, recording_quota_bytes, recording_retention_days,
		       recording_overflow, recording_enabled
		FROM tenants
		WHERE status <> 'archived' OR status IS NULL`)
	if err != nil {
		return nil, err
	}
	var tenants []struct {
		ID        int
		Slug      string
		Quota     int64
		Retention int
		Overflow  string
		Enabled   bool
	}
	for rows.Next() {
		var t struct {
			ID        int
			Slug      string
			Quota     int64
			Retention int
			Overflow  string
			Enabled   bool
		}
		if err := rows.Scan(&t.ID, &t.Slug, &t.Quota, &t.Retention, &t.Overflow, &t.Enabled); err == nil {
			tenants = append(tenants, t)
		}
	}
	rows.Close()

	for _, t := range tenants {
		tc := tenantCleanup{TenantID: t.ID, Slug: t.Slug, QuotaBytes: t.Quota, QuotaAction: "none"}

		// Retention first — drop files older than N days.
		if t.Retention > 0 {
			del, bytes, err := s.deleteRecordingsOlderThan(ctx, t.ID, t.Retention, dryRun)
			if err == nil {
				tc.RetentionDeld = del
				tc.BytesFreed += bytes
			}
		}

		// Quota: measure, then stop or rotate.
		var used int64
		_ = s.db.QueryRow(ctx, `
			SELECT COALESCE(SUM(bytes),0) FROM tenant_recordings
			WHERE tenant_id = $1 AND deleted_at IS NULL`, t.ID).Scan(&used)
		if t.Quota > 0 && used > t.Quota {
			if t.Overflow == "rotate" {
				del, bytes, err := s.deleteOldestUntilUnder(ctx, t.ID, used-t.Quota, dryRun)
				if err == nil {
					tc.QuotaDeld = del
					tc.BytesFreed += bytes
					used -= bytes
					tc.QuotaAction = "rotate"
				}
			} else {
				// stop mode: flip recording_enabled off and audit.
				tc.QuotaAction = "stop"
				if !dryRun && t.Enabled {
					_, err := s.db.Exec(ctx,
						`UPDATE tenants SET recording_enabled = false WHERE id = $1`, t.ID)
					if err == nil {
						tc.QuotaFlipped = true
						s.writeAudit(ctx, auditEntry{
							ActorName: "cleanup", ActorRole: "system",
							TenantID: &t.ID, Action: "recording.quota.stop",
							TargetKind: "tenant", TargetID: strconv.Itoa(t.ID),
							Detail: map[string]any{"used": used, "quota": t.Quota},
						})
					}
				}
			}
		}
		tc.UsedBytes = used
		sum.Tenants = append(sum.Tenants, tc)
	}

	// 2) CDR retention — one pass across every tenant.
	cdrRows, err := s.db.Query(ctx, `
		SELECT id, cdr_retention_days FROM tenants
		WHERE cdr_retention_days > 0`)
	if err == nil {
		for cdrRows.Next() {
			var tid, days int
			if err := cdrRows.Scan(&tid, &days); err != nil {
				continue
			}
			if dryRun {
				var n int64
				_ = s.db.QueryRow(ctx, `
					SELECT COUNT(*) FROM cdr
					WHERE tenant_id = $1 AND start_stamp < now() - make_interval(days => $2)`,
					tid, days).Scan(&n)
				sum.CDRRowsDeleted += n
			} else {
				tag, err := s.db.Exec(ctx, `
					DELETE FROM cdr
					WHERE tenant_id = $1 AND start_stamp < now() - make_interval(days => $2)`,
					tid, days)
				if err == nil {
					sum.CDRRowsDeleted += tag.RowsAffected()
				}
			}
		}
		cdrRows.Close()
	}

	// 3) Orphan files — on disk under a known tenant but not in tenant_recordings.
	_ = filepath.WalkDir(recordingRoot(), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(p), ".wav") {
			return nil
		}
		rel, _ := filepath.Rel(recordingRoot(), p)
		parts := strings.Split(rel, string(os.PathSeparator))
		if !strings.HasPrefix(parts[0], "tenant_") {
			return nil
		}
		// Skip media library files — depth 1 under tenant_<id>/.
		if len(parts) < 3 {
			return nil
		}
		tenantID, convErr := strconv.Atoi(strings.TrimPrefix(parts[0], "tenant_"))
		if convErr != nil {
			return nil
		}
		// Known in DB?
		var exists bool
		_ = s.db.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM tenant_recordings WHERE rel_path = $1 AND deleted_at IS NULL)`,
			rel).Scan(&exists)
		if exists {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil {
			return nil
		}
		sum.OrphanFiles++
		sum.OrphanBytes += info.Size()
		if !dryRun {
			safe, err := recordingPathFromRel(tenantID, rel)
			if err == nil {
				_ = os.Remove(safe)
			}
		}
		return nil
	})

	sum.Finished = time.Now().UTC()
	// Persist the summary for admins to inspect.
	if !dryRun {
		detail, _ := json.Marshal(sum)
		_, _ = s.db.Exec(ctx, `
			UPDATE tenant_recording_job_lock
			   SET started_at = $1, finished_at = $2, last_summary = $3
			 WHERE id = 1`, sum.Started, sum.Finished, string(detail))
	}
	return sum, nil
}

// recordingVictim is a row scheduled for deletion.
type recordingVictim struct {
	ID   int
	Rel  string
	Size int64
}

// deleteRecordingsOlderThan soft-deletes DB rows and unlinks the files for
// a single tenant where recorded_at < now() - days. Returns count + bytes.
func (s *server) deleteRecordingsOlderThan(ctx context.Context, tenantID, days int, dryRun bool) (int, int64, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id, rel_path, bytes FROM tenant_recordings
		WHERE tenant_id = $1 AND deleted_at IS NULL
		  AND recorded_at < now() - make_interval(days => $2)
		ORDER BY recorded_at`, tenantID, days)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	var victims []recordingVictim
	for rows.Next() {
		var v recordingVictim
		if err := rows.Scan(&v.ID, &v.Rel, &v.Size); err != nil {
			continue
		}
		victims = append(victims, v)
	}
	if dryRun {
		var tot int64
		for _, v := range victims {
			tot += v.Size
		}
		return len(victims), tot, nil
	}
	return s.applyDelete(ctx, tenantID, victims)
}

// deleteOldestUntilUnder deletes the oldest recordings of a tenant until
// at least `needed` bytes have been freed. Returns count + actual bytes.
func (s *server) deleteOldestUntilUnder(ctx context.Context, tenantID int, needed int64, dryRun bool) (int, int64, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id, rel_path, bytes FROM tenant_recordings
		WHERE tenant_id = $1 AND deleted_at IS NULL
		ORDER BY recorded_at ASC`, tenantID)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	var victims []recordingVictim
	var freed int64
	for rows.Next() {
		var v recordingVictim
		if err := rows.Scan(&v.ID, &v.Rel, &v.Size); err != nil {
			continue
		}
		victims = append(victims, v)
		freed += v.Size
		if freed >= needed {
			break
		}
	}
	if dryRun {
		return len(victims), freed, nil
	}
	return s.applyDelete(ctx, tenantID, victims)
}

func (s *server) applyDelete(ctx context.Context, tenantID int, victims []recordingVictim) (int, int64, error) {
	var total int64
	count := 0
	for _, v := range victims {
		full, err := recordingPathFromRel(tenantID, v.Rel)
		if err != nil {
			continue
		}
		_, _ = s.db.Exec(ctx, `UPDATE tenant_recordings SET deleted_at = now() WHERE id = $1`, v.ID)
		if err := os.Remove(full); err == nil || errors.Is(err, os.ErrNotExist) {
			total += v.Size
			count++
		}
	}
	return count, total, nil
}

// --- HTTP entry points mounted from handleTenantsItem ---

func (s *server) handleRecordings(w http.ResponseWriter, r *http.Request, tenantID int, se *session, sub []string) {
	if len(sub) == 0 || sub[0] == "" {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method")
			return
		}
		s.listRecordings(w, r, tenantID, se, "")
		return
	}
	switch sub[0] {
	case "scan":
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method")
			return
		}
		s.scanRecordings(w, r, se)
		return
	case "cleanup":
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method")
			return
		}
		s.handleCleanupTrigger(w, r, se)
		return
	}
	rid, err := strconv.Atoi(sub[0])
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad recording id")
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.streamRecording(w, r, tenantID, rid)
	case http.MethodDelete:
		if !roleAllowsWrite(se.Role) {
			writeErr(w, http.StatusForbidden, "forbidden")
			return
		}
		s.deleteRecording(w, r, se, tenantID, rid)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method")
	}
}

type cleanupTriggerReq struct {
	DryRun bool `json:"dry_run"`
}

func (s *server) handleCleanupTrigger(w http.ResponseWriter, r *http.Request, se *session) {
	// Tenant admins can only dry-run — the live sweep is a system-wide
	// action and belongs to superadmin. Supervisors cannot trigger at all.
	if se.Role != "superadmin" && se.Role != "tenant_admin" {
		writeErr(w, http.StatusForbidden, "forbidden")
		return
	}
	var in cleanupTriggerReq
	_ = json.NewDecoder(r.Body).Decode(&in)
	if !in.DryRun && se.Role != "superadmin" {
		writeErr(w, http.StatusForbidden, "live cleanup is superadmin only; pass dry_run=true to simulate")
		return
	}
	sum, err := s.runRecordingCleanup(r.Context(), in.DryRun)
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	// Scope the per-tenant breakdown: a tenant_admin only sees their tenant.
	if se.Role != "superadmin" && se.TenantID != nil {
		filtered := []tenantCleanup{}
		for _, t := range sum.Tenants {
			if t.TenantID == *se.TenantID {
				filtered = append(filtered, t)
			}
		}
		sum.Tenants = filtered
		// Drop system-wide counters a tenant has no right to see.
		sum.CDRRowsDeleted = 0
		sum.OrphanFiles = 0
		sum.OrphanBytes = 0
	}
	s.auditFromSession(r, se, "recording.cleanup", "recording", "*", map[string]any{
		"dry_run": in.DryRun,
	})
	writeJSON(w, 200, sum)
}

// --- per-tenant settings subroute ---

type recordingSettingsReq struct {
	Enabled       *bool  `json:"recording_enabled"`
	QuotaBytes    *int64 `json:"recording_quota_bytes"`
	RetentionDays *int   `json:"recording_retention_days"`
	Overflow      string `json:"recording_overflow"`
	CDRRetention  *int   `json:"cdr_retention_days"`
}

// PATCH /api/tenants/:id/recording-settings — superadmin only, audited.
func (s *server) handleRecordingSettings(w http.ResponseWriter, r *http.Request, tenantID int, se *session) {
	if r.Method != http.MethodPatch && r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method")
		return
	}
	if se.Role != "superadmin" {
		writeErr(w, http.StatusForbidden, "superadmin only")
		return
	}
	var in recordingSettingsReq
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if in.Overflow != "" && in.Overflow != "stop" && in.Overflow != "rotate" {
		writeErr(w, http.StatusBadRequest, "overflow must be 'stop' or 'rotate'")
		return
	}
	if in.QuotaBytes != nil && *in.QuotaBytes < 0 {
		writeErr(w, http.StatusBadRequest, "quota must be >= 0")
		return
	}
	if in.RetentionDays != nil && *in.RetentionDays < 0 {
		writeErr(w, http.StatusBadRequest, "retention must be >= 0")
		return
	}
	if in.CDRRetention != nil && *in.CDRRetention < 0 {
		writeErr(w, http.StatusBadRequest, "cdr retention must be >= 0")
		return
	}
	_, err := s.db.Exec(r.Context(), `
		UPDATE tenants SET
		  recording_enabled        = COALESCE($2, recording_enabled),
		  recording_quota_bytes    = COALESCE($3, recording_quota_bytes),
		  recording_retention_days = COALESCE($4, recording_retention_days),
		  recording_overflow       = COALESCE(NULLIF($5, ''), recording_overflow),
		  cdr_retention_days       = COALESCE($6, cdr_retention_days)
		WHERE id = $1`,
		tenantID, in.Enabled, in.QuotaBytes, in.RetentionDays, in.Overflow, in.CDRRetention)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.auditFromSession(r, se, "recording.settings.update", "tenant", strconv.Itoa(tenantID),
		map[string]any{
			"enabled": in.Enabled, "quota_bytes": in.QuotaBytes,
			"retention_days": in.RetentionDays, "overflow": in.Overflow,
			"cdr_retention_days": in.CDRRetention,
		})
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// --- dashboard: per-tenant usage card for superadmin ---

func (s *server) handleRecordingUsage(w http.ResponseWriter, r *http.Request) {
	se := sessionFromCtx(r)
	if se == nil || se.Role != "superadmin" {
		writeErr(w, http.StatusForbidden, "superadmin only")
		return
	}
	rows, err := s.db.Query(r.Context(), `
		WITH rec AS (
		  SELECT tenant_id,
		         COALESCE(SUM(bytes),0) AS bytes,
		         COUNT(*) AS files
		    FROM tenant_recordings
		   WHERE deleted_at IS NULL
		   GROUP BY tenant_id),
		med AS (
		  SELECT tenant_id, COALESCE(SUM(size_bytes),0) AS bytes, COUNT(*) AS files
		    FROM tenant_media GROUP BY tenant_id)
		SELECT t.id, t.slug, t.name,
		       t.recording_quota_bytes, t.recording_retention_days,
		       t.recording_overflow, t.recording_enabled,
		       t.media_quota_bytes, t.cdr_retention_days,
		       COALESCE(rec.bytes,0), COALESCE(rec.files,0),
		       COALESCE(med.bytes,0), COALESCE(med.files,0)
		  FROM tenants t
		  LEFT JOIN rec ON rec.tenant_id = t.id
		  LEFT JOIN med ON med.tenant_id = t.id
		 ORDER BY t.id`)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, retDays, cdrDays int
		var slug, name, overflow string
		var quotaRec, mediaQuota, recBytes, medBytes int64
		var enabled bool
		var recFiles, medFiles int64
		if err := rows.Scan(&id, &slug, &name,
			&quotaRec, &retDays, &overflow, &enabled,
			&mediaQuota, &cdrDays,
			&recBytes, &recFiles, &medBytes, &medFiles); err != nil {
			continue
		}
		warn := quotaRec > 0 && float64(recBytes) >= 0.8*float64(quotaRec)
		out = append(out, map[string]any{
			"id": id, "slug": slug, "name": name,
			"recording_enabled":        enabled,
			"recording_quota_bytes":    quotaRec,
			"recording_used_bytes":     recBytes,
			"recording_files":          recFiles,
			"recording_retention_days": retDays,
			"recording_overflow":       overflow,
			"cdr_retention_days":       cdrDays,
			"media_quota_bytes":        mediaQuota,
			"media_used_bytes":         medBytes,
			"media_files":              medFiles,
			"total_bytes":              recBytes + medBytes,
			"quota_warn":               warn,
		})
	}
	writeJSON(w, 200, out)
}

// --- goroutine ---

// recordingSweeper runs runRecordingCleanup on an interval. First run is
// delayed by two minutes so container restarts don't DoS the FS volume.
func (s *server) recordingSweeper(ctx context.Context) {
	timer := time.NewTimer(2 * time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if _, err := s.runRecordingCleanup(ctx, false); err != nil {
			// A busy signal from the in-process guard is fine; anything else
			// is a real problem so we log it and keep ticking.
			if err.Error() != "recording cleanup already running" {
				fmt.Fprintf(os.Stderr, "[recordingSweeper] %v\n", err)
			}
		}
		timer.Reset(recordingSweepInterval)
	}
}

// --- portal endpoints ---

// GET /api/portal/recordings
func (s *server) handlePortalRecordings(w http.ResponseWriter, r *http.Request, ps *portalSession) {
	// Portal uses ext_number as the scope filter. The listRecordings helper
	// already filters by ext, so we reuse it under a per-user scope.
	fakeSession := &session{Role: "user"}
	s.listRecordings(w, r, ps.TenantID, fakeSession, ps.ExtName)
}

// GET /api/portal/recordings/:id
func (s *server) handlePortalRecordingItem(w http.ResponseWriter, r *http.Request, ps *portalSession) {
	suffix := strings.TrimPrefix(r.URL.Path, "/api/portal/recordings/")
	rid, err := strconv.Atoi(suffix)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "bad recording id")
		return
	}
	// Scope check: row must belong to this tenant AND this ext.
	var ext *string
	var rel string
	if err := s.db.QueryRow(r.Context(), `
		SELECT ext_number, rel_path FROM tenant_recordings
		WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL`,
		rid, ps.TenantID).Scan(&ext, &rel); err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if ext == nil || *ext != ps.ExtName {
		writeErr(w, http.StatusForbidden, "not your extension")
		return
	}
	full, err := recordingPathFromRel(ps.TenantID, rel)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	f, err := os.Open(full)
	if err != nil {
		writeErr(w, http.StatusNotFound, "file missing on disk")
		return
	}
	defer f.Close()
	st, _ := f.Stat()
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=%q", filepath.Base(rel)))
	http.ServeContent(w, r, filepath.Base(rel), st.ModTime(), f)
}
