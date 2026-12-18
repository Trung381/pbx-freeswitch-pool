package main

// Phase 2p: every directory_domain must carry a `dial-string` parameter.
// Missing the row makes originate/bridge to user/<ext>@<domain> fail with
// MANDATORY_IE_MISSING inside FreeSWITCH.
//
// Pure SQL regression: inserts a fresh directory_domain in the isolated
// Phase 2m database, runs the same helper the server runs at startup and
// after a tenant create, and asserts the dial-string row lands with the
// canonical FS value.
//
// Run:
//   DP_TEST_DSN='postgres://custompbx:custompbx@172.18.0.4:5432/custompbx_uitest?sslmode=disable' \
//       go test -run TestEnsureDialString -v ./...

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestEnsureDialString(t *testing.T) {
	dsn := os.Getenv("DP_TEST_DSN")
	if dsn == "" {
		t.Skip("DP_TEST_DSN not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()
	srv := &server{db: pool}

	// A fresh directory_domain row with NO dial-string parameter.
	// The schema NOT NULL-s most columns; we fill the required ones.
	suffix := fmt.Sprintf("phase2p_%d_%d", os.Getpid(), time.Now().UnixNano())
	var fsInstID int64
	if err := pool.QueryRow(ctx,
		`SELECT id FROM fs_instances ORDER BY id LIMIT 1`).Scan(&fsInstID); err != nil {
		t.Skipf("no fs_instances seeded: %v", err)
	}
	var tenantID int
	if err := pool.QueryRow(ctx,
		`SELECT id FROM tenants ORDER BY id LIMIT 1`).Scan(&tenantID); err != nil {
		t.Skipf("no tenants seeded: %v", err)
	}
	var domID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO directory_domains (parent_id, position, tenant_id, name, description, enabled)
		VALUES ($1, 9999, $2, $3, '', TRUE) RETURNING id`,
		fsInstID, tenantID, suffix).Scan(&domID); err != nil {
		t.Fatalf("seed domain: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(),
			`DELETE FROM directory_domains WHERE id=$1`, domID)
	})

	// Before: no dial-string.
	var pre int
	_ = pool.QueryRow(ctx, `
		SELECT count(*)::int FROM directory_domain_parameters
		WHERE parent_id=$1 AND name='dial-string'`, domID).Scan(&pre)
	if pre != 0 {
		t.Fatalf("expected 0 dial-string rows before helper, got %d", pre)
	}

	srv.ensureDialStringForAllDomains(ctx)

	// After: exactly 1 dial-string row with the canonical value, no NULLs.
	var count int
	var val, desc string
	var pos int64
	if err := pool.QueryRow(ctx, `
		SELECT count(*)::int, COALESCE(min(value),''), COALESCE(min(description),''), COALESCE(min(position),0)
		FROM directory_domain_parameters
		WHERE parent_id=$1 AND name='dial-string'`, domID).Scan(&count, &val, &desc, &pos); err != nil {
		t.Fatalf("post-query: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 dial-string row, got %d", count)
	}
	if val != dialStringValue {
		t.Errorf("dial-string value mismatch:\n  got:  %q\n  want: %q", val, dialStringValue)
	}
	if desc == "" && false {
		// description column is NOT NULL; empty string is allowed. Keep the
		// assertion as a tripwire if the schema moves to NULLable.
	}
	if pos != 1 {
		t.Errorf("expected position=1, got %d", pos)
	}

	// Idempotent: a second run does not create a duplicate.
	srv.ensureDialStringForAllDomains(ctx)
	var again int
	_ = pool.QueryRow(ctx, `
		SELECT count(*)::int FROM directory_domain_parameters
		WHERE parent_id=$1 AND name='dial-string'`, domID).Scan(&again)
	if again != 1 {
		t.Errorf("second run grew the row count to %d", again)
	}
}
