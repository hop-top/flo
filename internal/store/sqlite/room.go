package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"hop.top/flo/internal/core"
)

// FlowNames are at most limit names of the tenant's flows after after, in
// order.
func (s *Store) FlowNames(ctx context.Context, tenant core.TenantID, after string, limit int) ([]string, error) {
	q, err := s.read(ctx, tenant)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT flow FROM flow_versions WHERE flow > ? ORDER BY flow LIMIT ?`, after, limit)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, internal(err)
		}
		out = append(out, n)
	}
	return out, internal(rows.Err())
}

// VersionsWithoutDocuments are a flow's versions, newest first, their
// documents not read.
func (s *Store) VersionsWithoutDocuments(ctx context.Context, tenant core.TenantID, flow string) ([]core.FlowVersion, error) {
	q, err := s.read(ctx, tenant)
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT doc FROM flow_versions WHERE flow = ? ORDER BY vseq DESC`, flow)
	if err != nil {
		return nil, internal(err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	var out []core.FlowVersion
	for rows.Next() {
		var doc string
		if err := rows.Scan(&doc); err != nil {
			return nil, internal(err)
		}
		var v core.FlowVersion
		if err := dec([]byte(doc), &v); err != nil {
			return nil, internal(err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, internal(err)
	}
	if len(out) == 0 {
		return nil, flowNotFound(flow)
	}
	return out, nil
}

// Source is the bytes stored for a version.
func (s *Store) Source(ctx context.Context, tenant core.TenantID, flow, hash string) ([]byte, error) {
	q, err := s.read(ctx, tenant)
	if err != nil {
		return nil, err
	}
	var src []byte
	err = q.QueryRowContext(ctx, `SELECT source FROM flow_versions WHERE flow = ? AND hash = ?`, flow, hash).Scan(&src)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, flowNotFound(flow)
	}
	return src, internal(err)
}

// SetTemplate writes a stored version again as the template it is, with the
// values it is applied with. Its state stays.
func (s *Store) SetTemplate(ctx context.Context, tenant core.TenantID, flow, hash string, source []byte, values map[string]any) error {
	return s.tx(ctx, tenant, func(tx *sql.Tx) error {
		vs, err := versions(ctx, tx, flow)
		if err != nil {
			return err
		}
		for _, v := range vs {
			if v.Hash != hash {
				continue
			}
			v.Values, v.Bundle = values, ""
			if _, err := tx.ExecContext(ctx, `UPDATE flow_versions SET source = ? WHERE flow = ? AND hash = ?`, source, flow, hash); err != nil {
				return internal(err)
			}
			return saveFlow(ctx, tx, v)
		}
		return flowNotFound(flow)
	})
}

// MarkApplied records that the version of that hash was applied last.
func (s *Store) MarkApplied(ctx context.Context, tenant core.TenantID, flow, hash string) error {
	return s.tx(ctx, tenant, func(tx *sql.Tx) error {
		vs, err := versions(ctx, tx, flow)
		if err != nil {
			return err
		}
		last := 0
		for _, v := range vs {
			last = max(last, v.Applied)
		}
		for _, v := range vs {
			if v.Hash == hash {
				v.Applied = last + 1
				return saveFlow(ctx, tx, v)
			}
		}
		return flowNotFound(flow)
	})
}

// LiveBytes is what the tenant's database holds: its pages in use. Pages
// freed by a purge are not counted, though the file keeps them for reuse.
func (s *Store) LiveBytes(ctx context.Context, tenant core.TenantID) (int64, error) {
	q, err := s.read(ctx, tenant)
	if err != nil {
		return 0, err
	}
	var n int64
	if err := q.QueryRowContext(ctx,
		`SELECT (c.page_count - f.freelist_count) * p.page_size
		 FROM pragma_page_count() c, pragma_freelist_count() f, pragma_page_size() p`).Scan(&n); err != nil {
		return 0, internal(err)
	}
	return n, nil
}

// DeleteFlow removes every version of flow, its state, its triggers and
// their fires.
// An active flow (flow_active) and one with a run still open (flow_in_use)
// are kept. Finished runs stay. A flow that is not there does nothing.
func (s *Store) DeleteFlow(ctx context.Context, tenant core.TenantID, flow string) error {
	return s.tx(ctx, tenant, func(tx *sql.Tx) error {
		vs, err := versions(ctx, tx, flow)
		if err != nil {
			return err
		}
		for _, v := range vs {
			if v.State == core.FlowActive {
				return core.Errorf(core.CodeFlowActive, "flow %s is active: pause it first", flow)
			}
		}
		var open int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM runs WHERE flow = ? AND status NOT IN ('succeeded', 'failed', 'cancelled')`,
			flow).Scan(&open); err != nil {
			return internal(err)
		}
		if open > 0 {
			return core.Errorf(core.CodeFlowInUse, "flow %s has %d runs still open: wait for them or cancel them", flow, open)
		}
		for _, q := range []string{
			`DELETE FROM flow_versions WHERE flow = ?`,
			`DELETE FROM state_kv WHERE flow = ?`,
			`DELETE FROM fires WHERE flow = ?`,
			`DELETE FROM planned_fires WHERE flow = ?`,
			`DELETE FROM triggers WHERE flow = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, flow); err != nil {
				return internal(err)
			}
		}
		return nil
	})
}
