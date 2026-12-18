package main

// Phase 2o — regression against the NULL-column class of bug that broke
// custompbx's dialplan cache for every template tenant-admin-api created
// (Phase 2e + Phase 2n).
//
// Runs the exact INSERT statements emitted by the real handlers, then
// scans every character-varying column of the three dialplan tables and
// fails if anything is NULL.
//
// Skips when DP_TEST_DSN is not set. Use the Phase 2m isolated DB:
//
//   DP_TEST_DSN='postgres://custompbx:custompbx@127.0.0.1:5432/custompbx_uitest?sslmode=disable' \
//     go test -run TestDialplan_NoNullStringCols -v ./...

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const extensionsInsert = `
	INSERT INTO dialplan_extensions (position, context_id, name, continue, enabled)
	VALUES ($1, $2, $3, 'false', true) RETURNING id`

const conditionsInsertDID = `
	INSERT INTO dialplan_conditions
	    (position, extension_id, field, expression, enabled,
	     break, regex, hour, mday, mon, mweek, wday,
	     date_time, time_of_day, year, minute, week, yday,
	     minday, tz_offset, dst)
	VALUES (1, $1, 'destination_number', $2, true,
	        '', '', '', '', '', '', '',
	        '', '', '', '', '', '',
	        '', '', '')
	RETURNING id`

const conditionsInsertTpl = `
	INSERT INTO dialplan_conditions
	    (position, extension_id, field, expression, enabled, break,
	     regex, hour, mday, mon, mweek, wday,
	     date_time, time_of_day, year, minute, week, yday,
	     minday, tz_offset, dst)
	VALUES (1, $1, 'destination_number', $2, true, 'on-false',
	        '', '', '', '', '', '',
	        '', '', '', '', '', '',
	        '', '', '')
	RETURNING id`

const actionsInsert = `
	INSERT INTO dialplan_actions (position, condition_id, application, data, enabled)
	VALUES ($1, $2, $3, $4, true)`

func TestDialplan_NoNullStringCols(t *testing.T) {
	dsn := os.Getenv("DP_TEST_DSN")
	if dsn == "" {
		t.Skip("DP_TEST_DSN not set; run against the phase 2m isolated DB")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	defer pool.Close()

	var ctxID int
	if err := pool.QueryRow(ctx,
		`SELECT id FROM dialplan_contexts ORDER BY id LIMIT 1`).Scan(&ctxID); err != nil {
		t.Skipf("no dialplan_contexts seeded: %v", err)
	}

	cases := []struct {
		name    string
		condSQL string
		extName string
	}{
		{"handleAssignDIDInbound_shape", conditionsInsertDID, "phase2o_did"},
		{"dialplan_templates_shape", conditionsInsertTpl, "phase2o_tpl"},
	}

	for i, tc := range cases {
		tc, i := tc, i
		t.Run(tc.name, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)

			var extID int
			extName := fmt.Sprintf("%s_%d_%d", tc.extName, os.Getpid(), time.Now().UnixNano())
			if err := tx.QueryRow(ctx, extensionsInsert, 99000+i, ctxID, extName).Scan(&extID); err != nil {
				t.Fatalf("extensions insert: %v", err)
			}
			var condID int
			if err := tx.QueryRow(ctx, tc.condSQL, extID, "^9999$").Scan(&condID); err != nil {
				t.Fatalf("conditions insert: %v", err)
			}
			if _, err := tx.Exec(ctx, actionsInsert, 1, condID, "hangup", "NORMAL_CLEARING"); err != nil {
				t.Fatalf("actions insert: %v", err)
			}

			assertNoNullCharCols(ctx, t, tx, "dialplan_extensions", "id", extID)
			assertNoNullCharCols(ctx, t, tx, "dialplan_conditions", "id", condID)
			assertNoNullCharCols(ctx, t, tx, "dialplan_actions", "condition_id", condID)
		})
	}
}

// assertNoNullCharCols finds every character-varying column on the given
// table via information_schema, then fails the test for each row matching
// keyCol = id where any of those columns is NULL. Reports the column names
// in one combined error.
func assertNoNullCharCols(ctx context.Context, t *testing.T, tx pgx.Tx, table, keyCol string, id int) {
	t.Helper()
	rows, err := tx.Query(ctx, `
		SELECT column_name FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = $1 AND data_type = 'character varying'
		ORDER BY ordinal_position`, table)
	if err != nil {
		t.Fatalf("read columns %s: %v", table, err)
	}
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	rows.Close()
	if len(cols) == 0 {
		return
	}
	nullExprs := make([]string, 0, len(cols))
	for _, c := range cols {
		nullExprs = append(nullExprs, fmt.Sprintf("COALESCE((%q IS NULL)::text, 'false') AS %s_is_null", c, c))
	}
	q := fmt.Sprintf(`SELECT %s FROM %s WHERE %s = $1`,
		strings.Join(nullExprs, ", "), table, keyCol)
	drows, err := tx.Query(ctx, q, id)
	if err != nil {
		t.Fatalf("read nulls from %s: %v", table, err)
	}
	defer drows.Close()
	for drows.Next() {
		vals, err := drows.Values()
		if err != nil {
			t.Fatal(err)
		}
		var hits []string
		for i, v := range vals {
			if fmt.Sprint(v) == "true" {
				hits = append(hits, cols[i])
			}
		}
		if len(hits) > 0 {
			t.Errorf("%s row %s=%d has NULL in columns: %s", table, keyCol, id, strings.Join(hits, ", "))
		}
	}
}
