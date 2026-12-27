package sqlite

import (
	"context"
	"database/sql"
	"time"

	"hop.top/flo/internal/core"
)

// Drop closes the tenant's database, so its directory can be removed. A
// later call for the tenant opens it again, creating it.
func (s *Store) Drop(t core.TenantID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, ok := s.dbs[t]
	if !ok {
		return nil
	}
	delete(s.dbs, t)
	return db.Close() //nolint:wrapcheck // closing at removal
}

// PageRuns returns one page of runs matching f (Flow and Statuses; Limit is
// the page size), without the values they keep, newest first, after the position before (0: from the
// newest). next is the position of the following page, 0 on the last.
// Positions are insertion numbers, never reused: runs made or purged between
// two pages make no run repeat or go missing.
func (s *Store) PageRuns(ctx context.Context, tenant core.TenantID, f core.RunFilter, before int64) (runs []core.Run, next int64, err error) {
	q, err := s.read(ctx, tenant)
	if err != nil {
		return nil, 0, err
	}
	limit := f.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	query := `SELECT seq, ` + briefRun + ` FROM runs WHERE 1 = 1`
	var args []any
	if before > 0 {
		query, args = query+` AND seq < ?`, append(args, before)
	}
	if f.Flow != "" {
		query, args = query+` AND flow = ?`, append(args, f.Flow)
	}
	if len(f.Statuses) > 0 {
		query += ` AND status IN (` + placeholders(len(f.Statuses)) + `)`
		for _, st := range f.Statuses {
			args = append(args, string(st))
		}
	}
	rows, err := q.QueryContext(ctx, query+` ORDER BY seq DESC LIMIT ?`, append(args, limit+1)...)
	if err != nil {
		return nil, 0, internal(err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	var last int64
	for rows.Next() {
		var seq int64
		var doc string
		if err := rows.Scan(&seq, &doc); err != nil {
			return nil, 0, internal(err)
		}
		if len(runs) == limit {
			return runs, last, nil
		}
		r, err := decRun(doc)
		if err != nil {
			return nil, 0, err
		}
		runs, last = append(runs, r), seq
	}
	return runs, 0, internal(rows.Err())
}

// runTables hold rows that belong to one run, by the column naming it.
var runTables = []string{
	`DELETE FROM steps WHERE run_id = ?`,
	`DELETE FROM staged WHERE run_id = ?`,
	`DELETE FROM approvals WHERE run_id = ?`,
	`DELETE FROM receipts WHERE run_id = ?`,
	`DELETE FROM outputs WHERE run_id = ?`,
	`DELETE FROM group_claims WHERE run_id = ?`,
	`DELETE FROM runs WHERE id = ?`,
}

// ExpiredRuns are the runs that finished before cutoff. Unfinished runs are
// never among them, whatever their age.
func (s *Store) ExpiredRuns(ctx context.Context, tenant core.TenantID, cutoff time.Time) ([]core.RunID, error) {
	q, err := s.read(ctx, tenant)
	if err != nil {
		return nil, err
	}
	old, err := queryColumn(ctx, q, briefRun, "runs",
		[]string{"status IN ('succeeded', 'failed', 'cancelled')", "created_at < ?"}, []any{cutoff.UnixNano()}, "seq", 0, decRun)
	if err != nil {
		return nil, err
	}
	var out []core.RunID
	for _, r := range old {
		if r.FinishedAt != nil && r.FinishedAt.Before(cutoff) {
			out = append(out, r.ID)
		}
	}
	return out, nil
}

// DeleteRuns removes finished runs with everything stored under them, and the
// trigger fires recorded before cutoff.
func (s *Store) DeleteRuns(ctx context.Context, tenant core.TenantID, ids []core.RunID, cutoff time.Time) error {
	return s.tx(ctx, tenant, func(tx *sql.Tx) error {
		for _, id := range ids {
			for _, q := range runTables {
				if _, err := tx.ExecContext(ctx, q, string(id)); err != nil {
					return internal(err)
				}
			}
		}
		return purgeFires(ctx, tx, cutoff)
	})
}

func purgeFires(ctx context.Context, tx *sql.Tx, cutoff time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT seq, doc FROM fires ORDER BY seq`)
	if err != nil {
		return internal(err)
	}
	var old []int64
	for rows.Next() {
		var seq int64
		var doc string
		if err := rows.Scan(&seq, &doc); err != nil {
			_ = rows.Close()
			return internal(err)
		}
		var f core.Fire
		if err := dec([]byte(doc), &f); err != nil {
			_ = rows.Close()
			return internal(err)
		}
		if f.RecordedAt.Before(cutoff) {
			old = append(old, seq)
		}
	}
	if err := rows.Close(); err != nil {
		return internal(err)
	}
	if err := rows.Err(); err != nil {
		return internal(err)
	}
	for _, seq := range old {
		if _, err := tx.ExecContext(ctx, `DELETE FROM fires WHERE seq = ?`, seq); err != nil {
			return internal(err)
		}
	}
	return nil
}
