package sqlite

import (
	"context"
	"database/sql"

	"hop.top/flo/internal/core"
)

// PruneVersion removes the oldest version of flow that is not active and that
// no run on record was made of; removed is false when there is none.
func (s *Store) PruneVersion(ctx context.Context, tenant core.TenantID, flow string) (removed bool, err error) {
	err = s.tx(ctx, tenant, func(tx *sql.Tx) error {
		vs, err := versions(ctx, tx, flow)
		if err != nil {
			return err
		}
		for i := len(vs) - 1; i >= 0; i-- { // oldest first
			v := vs[i]
			if v.State == core.FlowActive {
				continue
			}
			var runs int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM runs WHERE flow = ? AND json_extract(doc, '$.flow.hash') = ?`,
				flow, v.Hash).Scan(&runs); err != nil {
				return internal(err)
			}
			if runs > 0 {
				continue
			}
			removed = true
			_, err := tx.ExecContext(ctx, `DELETE FROM flow_versions WHERE flow = ? AND hash = ?`, flow, v.Hash)
			return internal(err)
		}
		return nil
	})
	return removed, err
}

// DeleteFlow removes every version of flow, its state and its trigger fires.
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
		} {
			if _, err := tx.ExecContext(ctx, q, flow); err != nil {
				return internal(err)
			}
		}
		return nil
	})
}
