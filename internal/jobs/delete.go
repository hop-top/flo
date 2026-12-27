package jobs

import (
	"context"

	"hop.top/flo/internal/core"
)

// kit's queue has no delete by owner, so these read its jobs table: the
// tenant and the key are in the JSON metadata Enqueue writes.
const (
	ownedByTenant = `json_extract(CAST(metadata AS TEXT), '$.tenant') = ?`
	ownedByKey    = ownedByTenant + ` AND json_extract(CAST(metadata AS TEXT), '$.key') = ?`
)

// DeleteTenant removes every job of the tenant, whatever its status.
func (q *Queue) DeleteTenant(ctx context.Context, tenant core.TenantID) error {
	// secure_delete overwrites what is deleted and the checkpoint empties the
	// write-ahead log, so nothing of the tenant stays in the file.
	conn, err := q.db.Conn(ctx)
	if err != nil {
		return internal(err)
	}
	defer conn.Close() //nolint:errcheck // returned to the pool
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{`PRAGMA secure_delete = ON`, nil},
		{`DELETE FROM jobs WHERE ` + ownedByTenant, []any{string(tenant)}},
		{`DELETE FROM flo_job_keys WHERE tenant = ?`, []any{string(tenant)}},
		{`PRAGMA wal_checkpoint(TRUNCATE)`, nil},
	} {
		if _, err := conn.ExecContext(ctx, stmt.q, stmt.args...); err != nil {
			return internal(err)
		}
	}
	return nil
}

// DeleteRuns removes the advance jobs of the runs.
func (q *Queue) DeleteRuns(ctx context.Context, tenant core.TenantID, runs []core.RunID) error {
	for _, r := range runs {
		if _, err := q.db.ExecContext(ctx, `DELETE FROM jobs WHERE `+ownedByKey, string(tenant), string(r)); err != nil {
			return internal(err)
		}
		if _, err := q.db.ExecContext(ctx, `DELETE FROM flo_job_keys WHERE tenant = ? AND key = ?`, string(tenant), string(r)); err != nil {
			return internal(err)
		}
	}
	return nil
}
