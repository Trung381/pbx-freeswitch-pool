package main

// Phase 2l — recordings served from MinIO (via CDR) instead of a per-tenant
// disk tree.
//
// Background: custompbx-host already uploads every FreeSWITCH-recorded WAV
// to MinIO on key pbx/recordings/YYYY/MM/DD/<uuid>.wav, then deletes the
// local file. Phase 2h's on-disk index (tenant_recordings table) was always
// stale as a result. CDR already carries the authoritative pointer:
// (uuid, tenant_id, recording_object_key, recording_size_bytes,
// recording_uploaded_at, recording_status). This module queries CDR for
// listing / quota / retention, and uses minio-go to stream the object body
// to the browser with Range support.
//
// RBAC lives in the handlers in recordings.go and portal.go; this file
// focuses on the data path (cdr + S3) and leaves the dispatchers alone.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var (
	s3ClientOnce sync.Once
	s3Client     *minio.Client
	s3ClientErr  error
	s3Bucket     string
	s3Prefix     string
)

func s3Enabled() bool {
	return os.Getenv("PBX_MINIO_ENDPOINT") != "" &&
		os.Getenv("PBX_MINIO_ACCESS_KEY") != "" &&
		os.Getenv("PBX_MINIO_SECRET_KEY") != "" &&
		os.Getenv("PBX_MINIO_BUCKET") != ""
}

func getS3() (*minio.Client, string, string, error) {
	s3ClientOnce.Do(func() {
		endpoint := strings.TrimSpace(os.Getenv("PBX_MINIO_ENDPOINT"))
		access := strings.TrimSpace(os.Getenv("PBX_MINIO_ACCESS_KEY"))
		secret := os.Getenv("PBX_MINIO_SECRET_KEY")
		s3Bucket = strings.TrimSpace(os.Getenv("PBX_MINIO_BUCKET"))
		s3Prefix = strings.Trim(strings.TrimSpace(os.Getenv("PBX_MINIO_PREFIX")), "/")
		if s3Prefix == "" {
			s3Prefix = "pbx/recordings"
		}
		secure := strings.EqualFold(strings.TrimSpace(os.Getenv("PBX_MINIO_SECURE")), "true")
		s3Client, s3ClientErr = minio.New(endpoint, &minio.Options{
			Creds:  credentials.NewStaticV4(access, secret, ""),
			Secure: secure,
		})
	})
	if s3ClientErr != nil {
		return nil, "", "", s3ClientErr
	}
	if !s3Enabled() {
		return nil, "", "", errors.New("minio not configured")
	}
	return s3Client, s3Bucket, s3Prefix, nil
}

// ------------------- listing -------------------

type recordingRowS3 struct {
	ID           int       `json:"id"`           // CDR row id (for subsequent GET/DELETE)
	CallUUID     string    `json:"call_uuid"`
	Caller       string    `json:"caller_id_number"`
	Dest         string    `json:"destination_number"`
	StartStamp   time.Time `json:"start_stamp"`
	DurationS    int       `json:"duration_s"`
	BillSec      int       `json:"billsec"`
	SizeBytes    int64     `json:"bytes"`
	ObjectKey    string    `json:"-"`
	UploadedAt   time.Time `json:"uploaded_at"`
	ExtNumber    string    `json:"ext_number,omitempty"`
}

type listOpts struct {
	TenantID int
	Ext      string
	From, To string
	Limit    int
}

func (s *server) listRecordingsFromCDR(ctx context.Context, opt listOpts) ([]recordingRowS3, int64, error) {
	args := []any{opt.TenantID}
	where := []string{
		`tenant_id = $1`,
		`recording_status = 'uploaded'`,
		`recording_object_key IS NOT NULL`,
	}
	if opt.Ext != "" {
		args = append(args, opt.Ext)
		where = append(where, fmt.Sprintf(`(caller_id_number = $%d OR destination_number = $%d)`, len(args), len(args)))
	}
	if opt.From != "" {
		args = append(args, opt.From)
		where = append(where, fmt.Sprintf(`start_stamp >= $%d::timestamptz`, len(args)))
	}
	if opt.To != "" {
		args = append(args, opt.To)
		where = append(where, fmt.Sprintf(`start_stamp < ($%d::timestamptz + interval '1 day')`, len(args)))
	}
	limit := opt.Limit
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	q := `SELECT id, uuid::text, COALESCE(caller_id_number,''), COALESCE(destination_number,''),
	             start_stamp, duration, billsec,
	             COALESCE(recording_size_bytes,0), recording_object_key, recording_uploaded_at
	      FROM cdr WHERE ` + strings.Join(where, " AND ") +
		` ORDER BY start_stamp DESC LIMIT ` + strconv.Itoa(limit)
	rows, err := s.db.Query(ctx, q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []recordingRowS3{}
	for rows.Next() {
		var r recordingRowS3
		var uploadedPtr *time.Time
		if err := rows.Scan(&r.ID, &r.CallUUID, &r.Caller, &r.Dest, &r.StartStamp,
			&r.DurationS, &r.BillSec, &r.SizeBytes, &r.ObjectKey, &uploadedPtr); err != nil {
			return nil, 0, err
		}
		if uploadedPtr != nil {
			r.UploadedAt = *uploadedPtr
		}
		// Ext label: pick whichever side matched the filter, or caller by default.
		if opt.Ext != "" && r.Caller == opt.Ext {
			r.ExtNumber = r.Caller
		} else if opt.Ext != "" && r.Dest == opt.Ext {
			r.ExtNumber = r.Dest
		} else {
			r.ExtNumber = r.Caller
		}
		out = append(out, r)
	}
	// Tenant usage across all uploaded recordings (not just this filter).
	var used int64
	_ = s.db.QueryRow(ctx,
		`SELECT COALESCE(sum(recording_size_bytes),0)::bigint FROM cdr
		 WHERE tenant_id=$1 AND recording_status='uploaded' AND recording_object_key IS NOT NULL`,
		opt.TenantID).Scan(&used)
	return out, used, nil
}

// ------------------- stream (Range) -------------------

func (s *server) streamRecordingS3(w http.ResponseWriter, r *http.Request, tenantID, cdrID int) {
	var key string
	var size int64
	err := s.db.QueryRow(r.Context(),
		`SELECT recording_object_key, COALESCE(recording_size_bytes,0)
		 FROM cdr WHERE id=$1 AND tenant_id=$2 AND recording_status='uploaded'`,
		cdrID, tenantID).Scan(&key, &size)
	if err != nil {
		writeErr(w, http.StatusNotFound, "recording not found")
		return
	}
	client, bucket, _, err := getS3()
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	// Range support for the browser audio element.
	start, end, hasRange, err := parseRangeHeader(r.Header.Get("Range"), size)
	if err != nil {
		http.Error(w, err.Error(), http.StatusRequestedRangeNotSatisfiable)
		return
	}
	opts := minio.GetObjectOptions{}
	if hasRange {
		_ = opts.SetRange(start, end)
	}
	obj, err := client.GetObject(r.Context(), bucket, key, opts)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	defer obj.Close()
	// Sniff size via Stat so we can set Content-Length for progress bars.
	stat, err := obj.Stat()
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Accept-Ranges", "bytes")
	if hasRange {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, stat.Size))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", strconv.FormatInt(stat.Size, 10))
	}
	_, _ = io.Copy(w, obj)
}

func parseRangeHeader(h string, size int64) (start, end int64, ok bool, err error) {
	if h == "" || size == 0 {
		return 0, size - 1, false, nil
	}
	if !strings.HasPrefix(h, "bytes=") {
		return 0, 0, false, errors.New("invalid range")
	}
	spec := strings.TrimPrefix(h, "bytes=")
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false, errors.New("invalid range")
	}
	if parts[0] == "" {
		// suffix range: last N bytes
		n, perr := strconv.ParseInt(parts[1], 10, 64)
		if perr != nil || n <= 0 {
			return 0, 0, false, errors.New("invalid range")
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true, nil
	}
	start, err = strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, 0, false, errors.New("invalid range")
	}
	if parts[1] == "" {
		end = size - 1
	} else {
		end, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			return 0, 0, false, errors.New("invalid range")
		}
	}
	if start < 0 || end >= size || start > end {
		return 0, 0, false, errors.New("range out of bounds")
	}
	return start, end, true, nil
}

// ------------------- delete -------------------

func (s *server) deleteRecordingS3(ctx context.Context, tenantID, cdrID int) error {
	var key string
	err := s.db.QueryRow(ctx,
		`SELECT recording_object_key FROM cdr WHERE id=$1 AND tenant_id=$2 AND recording_status='uploaded'`,
		cdrID, tenantID).Scan(&key)
	if err != nil {
		return err
	}
	client, bucket, _, err := getS3()
	if err != nil {
		return err
	}
	if err := client.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return err
	}
	_, err = s.db.Exec(ctx,
		`UPDATE cdr SET recording_status='deleted', recording_error=NULL WHERE id=$1 AND tenant_id=$2`,
		cdrID, tenantID)
	return err
}

// ------------------- retention sweep -------------------
//
// Per-tenant retention_days + quota_bytes come from tenants. 0 = unlimited /
// forever. We delete from CDR + MinIO in the same loop. Returns the shape
// defined by cleanupSummary / tenantCleanup in recordings.go.

func (s *server) runRecordingCleanupS3(ctx context.Context, dryRun bool) (*cleanupSummary, error) {
	sum := &cleanupSummary{Started: time.Now(), DryRun: dryRun}
	rows, err := s.db.Query(ctx, `
		SELECT id, slug, recording_retention_days, recording_quota_bytes,
		       COALESCE(recording_overflow,'stop'), COALESCE(cdr_retention_days,0),
		       recording_enabled
		FROM tenants ORDER BY id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type row struct {
		tid, cdrRet                       int
		slug, overflow                    string
		retention, quotaBytes             int64
		recEnabled                        bool
	}
	var tenants []row
	for rows.Next() {
		var t row
		if err := rows.Scan(&t.tid, &t.slug, &t.retention, &t.quotaBytes, &t.overflow, &t.cdrRet, &t.recEnabled); err == nil {
			tenants = append(tenants, t)
		}
	}
	rows.Close()
	for _, t := range tenants {
		res := tenantCleanup{TenantID: t.tid, Slug: t.slug, QuotaAction: "none", QuotaBytes: t.quotaBytes}
		if t.retention > 0 {
			n, bytes, err := s.deleteOlderThan(ctx, t.tid, int(t.retention), dryRun)
			if err == nil {
				res.RetentionDeld = n
				res.BytesFreed += bytes
			}
		}
		if t.quotaBytes > 0 {
			var used int64
			_ = s.db.QueryRow(ctx,
				`SELECT COALESCE(sum(recording_size_bytes),0)::bigint FROM cdr
				 WHERE tenant_id=$1 AND recording_status='uploaded' AND recording_object_key IS NOT NULL`,
				t.tid).Scan(&used)
			if used > t.quotaBytes {
				switch t.overflow {
				case "rotate":
					res.QuotaAction = "rotate"
					n, bytes, _ := s.deleteOldestUntilUnderS3(ctx, t.tid, t.quotaBytes, dryRun)
					res.QuotaDeld = n
					res.BytesFreed += bytes
				default:
					res.QuotaAction = "stop"
					if !dryRun && t.recEnabled {
						_, _ = s.db.Exec(ctx, `UPDATE tenants SET recording_enabled=FALSE WHERE id=$1`, t.tid)
						res.QuotaFlipped = true
					}
				}
			}
			_ = s.db.QueryRow(ctx,
				`SELECT COALESCE(sum(recording_size_bytes),0)::bigint FROM cdr
				 WHERE tenant_id=$1 AND recording_status='uploaded' AND recording_object_key IS NOT NULL`,
				t.tid).Scan(&res.UsedBytes)
		}
		if t.cdrRet > 0 && !dryRun {
			cutoff := time.Now().AddDate(0, 0, -t.cdrRet)
			tag, err := s.db.Exec(ctx,
				`DELETE FROM cdr WHERE tenant_id=$1 AND start_stamp < $2 AND recording_status<>'uploaded'`,
				t.tid, cutoff)
			if err == nil {
				sum.CDRRowsDeleted += tag.RowsAffected()
			}
		}
		sum.Tenants = append(sum.Tenants, res)
	}
	sum.Finished = time.Now()
	return sum, nil
}

// deleteOlderThan: list cdr rows older than cutoff and uploaded, delete
// their MinIO objects and mark deleted. Returns (count, totalBytes, err).
func (s *server) deleteOlderThan(ctx context.Context, tenantID, retentionDays int, dryRun bool) (int, int64, error) {
	cutoff := time.Now().AddDate(0, 0, -retentionDays)
	rows, err := s.db.Query(ctx,
		`SELECT id, recording_object_key, COALESCE(recording_size_bytes,0)
		 FROM cdr WHERE tenant_id=$1 AND recording_status='uploaded'
		   AND recording_uploaded_at < $2`, tenantID, cutoff)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	var victims []struct {
		ID    int
		Key   string
		Bytes int64
	}
	for rows.Next() {
		var v struct {
			ID    int
			Key   string
			Bytes int64
		}
		if err := rows.Scan(&v.ID, &v.Key, &v.Bytes); err == nil {
			victims = append(victims, v)
		}
	}
	rows.Close()
	if dryRun {
		var total int64
		for _, v := range victims {
			total += v.Bytes
		}
		return len(victims), total, nil
	}
	client, bucket, _, err := getS3()
	if err != nil {
		return 0, 0, err
	}
	var total int64
	for _, v := range victims {
		if err := client.RemoveObject(ctx, bucket, v.Key, minio.RemoveObjectOptions{}); err != nil {
			continue
		}
		_, _ = s.db.Exec(ctx,
			`UPDATE cdr SET recording_status='deleted' WHERE id=$1`, v.ID)
		total += v.Bytes
	}
	return len(victims), total, nil
}

func (s *server) deleteOldestUntilUnderS3(ctx context.Context, tenantID int, quotaBytes int64, dryRun bool) (int, int64, error) {
	var used int64
	err := s.db.QueryRow(ctx,
		`SELECT COALESCE(sum(recording_size_bytes),0)::bigint FROM cdr
		 WHERE tenant_id=$1 AND recording_status='uploaded' AND recording_object_key IS NOT NULL`,
		tenantID).Scan(&used)
	if err != nil {
		return 0, 0, err
	}
	if used <= quotaBytes {
		return 0, 0, nil
	}
	rows, err := s.db.Query(ctx,
		`SELECT id, recording_object_key, COALESCE(recording_size_bytes,0)
		 FROM cdr WHERE tenant_id=$1 AND recording_status='uploaded'
		 ORDER BY recording_uploaded_at ASC`, tenantID)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	client, bucket, _, cerr := getS3()
	var freed int64
	var count int
	for rows.Next() && used-freed > quotaBytes {
		var id int
		var key string
		var bytes int64
		if err := rows.Scan(&id, &key, &bytes); err != nil {
			continue
		}
		if dryRun {
			freed += bytes
			count++
			continue
		}
		if cerr != nil {
			continue
		}
		if err := client.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{}); err != nil {
			continue
		}
		_, _ = s.db.Exec(ctx,
			`UPDATE cdr SET recording_status='deleted' WHERE id=$1`, id)
		freed += bytes
		count++
	}
	return count, freed, nil
}
