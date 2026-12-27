package jobs

import (
	"context"
	"database/sql"
	"strings"

	"hop.top/kit/go/runtime/job"

	"hop.top/flo/internal/core"
)

// Jobs are queued per tenant, so that the claim can pass over a tenant that
// already has its share of the workers.
func queueOf(t core.TenantID) string { return QueueName + "/" + string(t) }

// tenantOf is the tenant of a queue; empty for the queue jobs were put in
// before they had one each.
func tenantOf(queue string) core.TenantID {
	t, _ := strings.CutPrefix(queue, QueueName+"/")
	if t == queue {
		return ""
	}
	return core.TenantID(t)
}

// dueQueues lists the queues holding a job that may run now, the one whose
// job has waited longest first. kit has no claim across queues, so this reads
// its jobs table.
func (q *Queue) dueQueues(ctx context.Context) ([]string, error) {
	now := q.opts.Clock.Now().UnixNano()
	rows, err := q.db.QueryContext(ctx,
		`SELECT queue FROM jobs
		 WHERE status = ? AND (queue = ? OR queue LIKE ?)
		   AND (scheduled_at IS NULL OR scheduled_at <= ?)
		   AND (next_run_at IS NULL OR next_run_at <= ?)
		 GROUP BY queue ORDER BY MIN(priority), MIN(created_at)`,
		string(job.StatusPending), QueueName, QueueName+"/%", now, now)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, internal(err)
		}
		out = append(out, s)
	}
	return out, internal(rows.Err())
}

// bringForward asks a pending run.advance job to run no later than at (nil: now). A
// run waiting for a retry is otherwise not reached by a cancel request.
func (q *Queue) bringForward(ctx context.Context, tx *sql.Tx, id string, spec core.JobSpec) error {
	if spec.Type != core.JobRunAdvance {
		return nil
	}
	if spec.At == nil {
		_, err := tx.ExecContext(ctx, `UPDATE jobs SET scheduled_at = NULL WHERE id = ? AND status = ?`, id, string(job.StatusPending))
		return internal(err)
	}
	at := spec.At.UnixNano()
	_, err := tx.ExecContext(ctx, `UPDATE jobs SET scheduled_at = ? WHERE id = ? AND status = ? AND scheduled_at > ?`,
		at, id, string(job.StatusPending), at)
	return internal(err)
}

// flagRerun marks that the running job of a key is to be queued again, no
// later than the earliest time asked for (0: at once).
func flagRerun(ctx context.Context, tx *sql.Tx, typ, tenant, key string, spec core.JobSpec) error {
	var at int64
	if spec.At != nil {
		at = spec.At.UnixNano()
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE flo_job_keys SET rerun_at = CASE
			WHEN rerun = 0 THEN ?
			WHEN rerun_at = 0 OR ? = 0 THEN 0
			ELSE MIN(rerun_at, ?) END, rerun = 1
		 WHERE type = ? AND tenant = ? AND key = ?`, at, at, at, typ, tenant, key)
	return internal(err)
}
