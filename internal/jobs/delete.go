package jobs

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"hop.top/flo/internal/core"
)

// kit's queue has no delete by owner, so these read its jobs table. The jobs
// database is shared by every tenant and may be large: ids are found without
// the write lock, through the tenant's own queue, and deleted a few at a
// time, so that no other tenant waits for a purge to end. Every writer zeroes
// what it frees (secure_delete).
//
// Copies of rows can stay in the unused space of pages kit's updates have
// rearranged, which only a VACUUM clears. It holds up every writer for as long
// as it rewrites the file, so it runs while the file is small: at
// vacuumUnder it took 0.75s on the machine measured, and at 2 GiB writers
// gave up waiting for it.
const (
	deleteBatch = 200
	// deletePause lets a writer that is waiting for the lock take it between
	// two batches.
	deletePause = 5 * time.Millisecond
	vacuumUnder = 64 << 20
)

// DeleteTenant removes every job of the tenant, whatever its status.
func (q *Queue) DeleteTenant(ctx context.Context, tenant core.TenantID) error {
	for _, del := range []struct {
		find, remove string
		args         []any
	}{
		{`SELECT id FROM jobs WHERE queue = ?`, `DELETE FROM jobs WHERE id IN `, []any{queueOf(tenant)}},
		// Jobs queued before each tenant had a queue of its own.
		{`SELECT id FROM jobs WHERE queue = ? AND json_extract(CAST(metadata AS TEXT), '$.tenant') = ?`,
			`DELETE FROM jobs WHERE id IN `, []any{QueueName, string(tenant)}},
		{`SELECT rowid FROM flo_job_keys WHERE tenant = ?`, `DELETE FROM flo_job_keys WHERE rowid IN `, []any{string(tenant)}},
	} {
		if err := q.deleteFound(ctx, del.find, del.args, del.remove); err != nil {
			return err
		}
	}
	var size int64
	if err := q.db.QueryRowContext(ctx,
		`SELECT c.page_count * p.page_size FROM pragma_page_count() c, pragma_page_size() p`).Scan(&size); err != nil {
		return internal(err)
	}
	// The log held copies of what was deleted: it is written into the file,
	// which holds up nobody, then emptied.
	last := []string{`PRAGMA wal_checkpoint(PASSIVE)`, `PRAGMA wal_checkpoint(TRUNCATE)`}
	if size <= vacuumUnder {
		last = append([]string{`VACUUM`}, last...)
	}
	for _, stmt := range last {
		if _, err := q.db.ExecContext(ctx, stmt); err != nil {
			return internal(err)
		}
	}
	return nil
}

// deleteFound deletes, a batch at a time, the rows find names.
func (q *Queue) deleteFound(ctx context.Context, find string, args []any, remove string) error {
	for {
		ids, err := column(ctx, q.db, find+` LIMIT ?`, append(args[:len(args):len(args)], deleteBatch)...)
		if err != nil {
			return internal(err)
		}
		if len(ids) == 0 {
			return nil
		}
		if _, err := q.db.ExecContext(ctx, remove+marks(len(ids)), ids...); err != nil {
			return internal(err)
		}
		if err := pause(ctx); err != nil {
			return err
		}
	}
}

// DeleteRuns removes the advance jobs of the runs, finished ones too.
func (q *Queue) DeleteRuns(ctx context.Context, tenant core.TenantID, runs []core.RunID) error {
	if len(runs) == 0 {
		return nil
	}
	gone := make(map[string]bool, len(runs))
	for _, r := range runs {
		gone[string(r)] = true
	}
	// One read of the tenant's queue, which takes no write lock.
	ids, err := q.jobsOfKeys(ctx, tenant, core.JobRunAdvance, gone)
	if err != nil {
		return internal(err)
	}
	for len(ids) > 0 {
		n := min(len(ids), deleteBatch)
		if _, err := q.db.ExecContext(ctx, `DELETE FROM jobs WHERE id IN `+marks(n), ids[:n]...); err != nil { //nolint:gosec // placeholders only
			return internal(err)
		}
		ids = ids[n:]
		if err := pause(ctx); err != nil {
			return err
		}
	}
	for len(runs) > 0 {
		n := min(len(runs), deleteBatch)
		args := []any{string(core.JobRunAdvance), string(tenant)}
		for _, r := range runs[:n] {
			args = append(args, string(r))
		}
		if _, err := q.db.ExecContext(ctx, `DELETE FROM flo_job_keys WHERE type = ? AND tenant = ? AND key IN `+marks(n), args...); err != nil { //nolint:gosec // placeholders only
			return internal(err)
		}
		runs = runs[n:]
		if err := pause(ctx); err != nil {
			return err
		}
	}
	return nil
}

// jobsOfKeys are the ids of the tenant's jobs of a type under one of keys.
func (q *Queue) jobsOfKeys(ctx context.Context, tenant core.TenantID, typ core.JobType, keys map[string]bool) ([]any, error) {
	rows, err := q.db.QueryContext(ctx,
		`SELECT id, COALESCE(json_extract(CAST(metadata AS TEXT), '$.key'), '') FROM jobs
		 WHERE (queue = ? OR (queue = ? AND json_extract(CAST(metadata AS TEXT), '$.tenant') = ?)) AND type = ?`,
		queueOf(tenant), QueueName, string(tenant), string(typ))
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller wraps
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	var out []any
	for rows.Next() {
		var id, key string
		if err := rows.Scan(&id, &key); err != nil {
			return nil, err //nolint:wrapcheck // the caller wraps
		}
		if keys[key] {
			out = append(out, id)
		}
	}
	return out, rows.Err() //nolint:wrapcheck // the caller wraps
}

func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err() //nolint:wrapcheck // the caller's own cancellation
	case <-time.After(deletePause):
		return nil
	}
}

func marks(n int) string { return "(" + strings.Repeat("?,", n-1) + "?)" }

func column(ctx context.Context, db *sql.DB, query string, args ...any) ([]any, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller wraps
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	var out []any
	for rows.Next() {
		var v any
		if err := rows.Scan(&v); err != nil {
			return nil, err //nolint:wrapcheck // the caller wraps
		}
		out = append(out, v)
	}
	return out, rows.Err() //nolint:wrapcheck // the caller wraps
}
