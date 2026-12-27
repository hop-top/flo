package sqlite_test

import (
	"database/sql"
	"fmt"
	"slices"
	"testing"
	"time"

	"hop.top/flo/internal/access/restrict"
	"hop.top/flo/internal/core"
	"hop.top/flo/internal/core/coretest"
	"hop.top/flo/internal/store/sqlite"
	"hop.top/flo/internal/store/tenants"
)

// A run expires by when it finished, not by when it was made.
func TestExpiredRunsByFinishTime(t *testing.T) {
	clock := coretest.NewClock(coretest.Epoch)
	st := sqlite.Open(t.TempDir(), sqlite.Options{Clock: clock, NoSync: true})
	t.Cleanup(func() { _ = st.Close() })
	cutoff := coretest.Epoch.Add(time.Hour)
	for id, finished := range map[core.RunID]time.Time{"run_old": coretest.Epoch.Add(time.Minute), "run_late": cutoff.Add(time.Minute)} {
		if _, _, err := st.Runs.CreateRun(bg, core.NewRun{ID: id, Tenant: "acme", Flow: core.FlowRef{Name: "w"}, At: coretest.Epoch}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.State.FinishRun(bg, "acme", id, core.RunFinish{Status: core.RunSucceeded, At: finished}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.ExpiredRuns(bg, "acme", cutoff)
	if err != nil || !slices.Equal(got, []core.RunID{"run_old"}) {
		t.Fatalf("expired = %v, %v", got, err)
	}
}

// runTables are every table holding rows of one run.
var runTableNames = []string{"runs", "steps", "staged", "approvals", "receipts", "outputs", "group_claims"}

// Nothing of a deleted run stays in any table, nor the fires before the
// cutoff.
func TestDeleteRunsLeavesNothing(t *testing.T) {
	root := t.TempDir()
	st := sqlite.Open(root, sqlite.Options{NoSync: true})
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Tenants.Ensure(bg, "acme"); err != nil {
		t.Fatal(err)
	}
	db, err := sqlite.OpenDB(st.Registry().DBPath("acme"), 0, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, run := range []string{"run_gone", "run_kept"} {
		for _, q := range []string{
			`INSERT INTO runs (id, flow, status, doc) VALUES (?1, 'w', 'succeeded', '{}')`,
			`INSERT INTO steps (run_id, id, doc) VALUES (?1, 's', '{}')`,
			`INSERT INTO staged (run_id, key, value) VALUES (?1, 'k', '1')`,
			`INSERT INTO approvals (id, run_id, step_run, step_id, status, version, doc) VALUES (?1, ?1, 's', 's', 'open', 1, '{}')`,
			`INSERT INTO receipts (id, run_id, doc) VALUES (?1, ?1, '{}')`,
			`INSERT INTO outputs (id, run_id, kind, created_at, doc) VALUES (?1, ?1, 'k', 0, '{}')`,
			`INSERT INTO group_claims (run_id, grp, at) VALUES (?1, 'g', 0)`,
		} {
			if _, err := db.ExecContext(bg, q, run); err != nil {
				t.Fatal(err)
			}
		}
	}
	old, young := coretest.Epoch, coretest.Epoch.Add(2*time.Hour)
	for i, at := range []time.Time{old, young} {
		if err := st.Triggers.RecordFire(bg, core.Fire{Tenant: "acme", Flow: "w", Key: fmt.Sprint(i), RecordedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.DeleteRuns(bg, "acme", []core.RunID{"run_gone"}, coretest.Epoch.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, table := range runTableNames {
		col := "run_id"
		if table == "runs" {
			col = "id"
		}
		for run, want := range map[string]int{"run_gone": 0, "run_kept": 1} {
			if n := count(t, db, `SELECT COUNT(*) FROM `+table+` WHERE `+col+` = ?`, run); n != want {
				t.Errorf("%s has %d rows of %s, want %d", table, n, run, want)
			}
		}
	}
	if n := count(t, db, `SELECT COUNT(*) FROM fires`); n != 1 {
		t.Errorf("%d fires left", n)
	}
}

func count(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(bg, q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A service tenant keeps a bounded number of trigger fires.
func TestFiresOfAServiceTenantAreBounded(t *testing.T) {
	st := sqlite.Open(t.TempDir(), sqlite.Options{NoSync: true})
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Registry().MarkService("acme", tenants.Service{Pack: "platform"}); err != nil {
		t.Fatal(err)
	}
	for _, tenant := range []core.TenantID{"acme", "op"} {
		for i := range restrict.MaxFires + 5 {
			if err := st.Triggers.RecordFire(bg, core.Fire{Tenant: tenant, Flow: "w", Key: fmt.Sprint(i)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for tenant, want := range map[core.TenantID]int{"acme": restrict.MaxFires, "op": restrict.MaxFires + 5} {
		fires, err := st.Triggers.ListFires(bg, tenant, "", "", 1<<20)
		if err != nil || len(fires) != want {
			t.Errorf("%s has %d fires, want %d: %v", tenant, len(fires), want, err)
		}
		if len(fires) > 0 && fires[0].Key != fmt.Sprint(restrict.MaxFires+4) {
			t.Errorf("%s: newest fire %s", tenant, fires[0].Key)
		}
	}
}
