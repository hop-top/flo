package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hop.top/kit/go/core/identity"
	secretfile "hop.top/kit/go/storage/secret/file"
	secretlocal "hop.top/kit/go/storage/secret/local"

	"hop.top/flo/internal/core"
)

const kept = "flow: f\nversion: 1.0.0\nsteps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: l1 }\n"

func purgeEngine(t *testing.T) *Engine {
	t.Helper()
	root := t.TempDir()
	if err := os.CopyFS(filepath.Join(root, "packs", "platform"), os.DirFS(filepath.Join("..", "..", "..", "testdata", "packs", "platform"))); err != nil {
		t.Fatal(err)
	}
	templates := filepath.Join(root, "packs", "platform", TemplatesDir)
	if err := os.MkdirAll(templates, 0o750); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"f.yaml": kept, "s.yaml": scheduled, "v.yaml": valued, "r.yaml": required, "f2.yaml": strings.Replace(kept, "1.0.0", "2.0.0", 1)} {
		if err := os.WriteFile(filepath.Join(templates, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e, err := Open(context.Background(), Config{Root: root, NoSync: true, Platform: "platform", ActivationGate: GateValidated})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close(context.Background()) })
	return e
}

// install is what a host does for a tenant: put, secret, flow, start.
func install(t *testing.T, e *Engine) core.RunID {
	t.Helper()
	ctx := context.Background()
	if _, err := e.ProvisionTenant(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	if err := e.SetSecret(ctx, "acme", "brand_key", []byte("k")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ApplyTemplate(ctx, "acme", "f", "1.0.0", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Flows.SetState(ctx, "acme", e.Config.Engine, "f", "", core.FlowActive); err != nil {
		t.Fatal(err)
	}
	res, err := e.Services.Starter.Start(ctx, core.StartRequest{Tenant: "acme", Flow: "f", StartedBy: e.Config.Engine})
	if err != nil {
		t.Fatal(err)
	}
	return res.Run.ID
}

func keeps(t *testing.T, e *Engine, run core.RunID) {
	t.Helper()
	ctx := context.Background()
	if err := e.ServiceTenant("acme"); err != nil {
		t.Fatalf("the tenant is gone: %v", err)
	}
	if _, err := e.Services.Runs.GetRun(ctx, "acme", run); err != nil {
		t.Errorf("run: %v", err)
	}
	if ok, err := e.serviceSecrets.Exists(ctx, e.secretKey("acme", "brand_key")); err != nil || !ok {
		t.Errorf("secret: %v %v", ok, err)
	}
	jobs, err := e.Queue.List(ctx, core.JobFilter{Tenant: "acme", Key: string(run)})
	if err != nil || len(jobs) != 1 {
		t.Errorf("job: %+v %v", jobs, err)
	}
}

func deleting(e *Engine) <-chan error {
	done := make(chan error, 1)
	go func() { done <- e.PurgeTenant(context.Background(), "acme") }()
	return done
}

func ended(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the purge never ended")
	}
}

// holdFirst delays the first purge that reaches point.
func holdFirst(e *Engine, point string) (reached, release chan struct{}) {
	reached, release = make(chan struct{}), make(chan struct{})
	var taken atomic.Bool
	e.hold = func(p string, _ core.TenantID) {
		if p == point && taken.CompareAndSwap(false, true) {
			close(reached)
			<-release
		}
	}
	return reached, release
}

// A repeated delete that is late at any point does not take the tenant made
// after the first one.
func TestLateRepeatedDeleteKeepsTheNewTenant(t *testing.T) {
	// A purge past the gate holds it: only these can be overtaken.
	for _, point := range []string{"purge asked", "purge found"} {
		t.Run(point, func(t *testing.T) {
			e := purgeEngine(t)
			install(t, e)
			reached, release := holdFirst(e, point)
			late := deleting(e)
			<-reached
			ended(t, deleting(e))
			run := install(t, e)
			close(release)
			ended(t, late)
			keeps(t, e, run)
		})
	}
}

// While a delete is delayed at any point, a repeat of it and a put overlap
// with it; what is made once both are answered stays.
func TestDelayedDeleteWithRepeatAndPut(t *testing.T) {
	for _, point := range []string{"purge asked", "purge found", "purge closed", "purge queue", "purge secrets", "purge database", "purge files"} {
		t.Run(point, func(t *testing.T) {
			e := purgeEngine(t)
			install(t, e)
			reached, release := holdFirst(e, point)
			first := deleting(e)
			<-reached
			second := deleting(e)
			_, err := e.ProvisionTenant(context.Background(), "acme")
			inside := point != "purge asked" && point != "purge found"
			if inside && !core.IsCode(err, core.CodeTenantNotFound) {
				t.Errorf("put during the purge: %v", err)
			}
			if !inside {
				// the second may be done, or about to be
				time.Sleep(50 * time.Millisecond)
			}
			close(release)
			ended(t, first)
			ended(t, second)
			keeps(t, e, install(t, e))
		})
	}
}

// A purge and its repeat wait for the work in hand, and no new work is let in
// until the tenant is gone.
func TestPurgeWaitsForWorkThenForItsRepeat(t *testing.T) {
	e := purgeEngine(t)
	install(t, e)
	ctx, release, err := e.Use(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	first := deleting(e)
	<-ctx.Done()
	second := deleting(e)
	if _, _, err := e.Use(context.Background(), "acme"); !core.IsCode(err, core.CodeTenantNotFound) {
		t.Errorf("use during a purge: %v", err)
	}
	select {
	case err := <-first:
		t.Fatalf("purged with work in hand: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	ended(t, first)
	ended(t, second)
	keeps(t, e, install(t, e))
}

// The probe of the second review: two closes of one gate, the first done.
func TestSecondCloseNeverOpensTheGate(t *testing.T) {
	var g gates
	for name, removed := range map[string]bool{"removed": true, "failed": false} {
		t.Run(name, func(t *testing.T) {
			asked := g.incarnation("acme")
			done, ok := g.close("acme", asked)
			if !ok {
				t.Fatal("not closed")
			}
			second := make(chan func(bool), 1)
			go func() {
				d, ok := g.close("acme", asked)
				if !ok {
					d = nil
				}
				second <- d
			}()
			time.Sleep(50 * time.Millisecond)
			done(removed)
			d := <-second
			if removed != (d == nil) {
				t.Fatalf("second close: %v", d != nil)
			}
			if d == nil {
				return
			}
			if _, _, err := g.use(context.Background(), "acme"); err == nil {
				t.Error("work let in while the second purge holds the gate")
			}
			d(true)
		})
	}
}

// A start cut short while sealing goes on with the same key: what was sealed
// stays, the rest is sealed. Another key does not.
func TestSealingCutShortGoesOn(t *testing.T) {
	ctx := context.Background()
	e := purgeEngine(t)
	install(t, e)
	keeper := testKeeper(t)
	if err := e.SetSecret(ctx, "acme", "second", []byte("plain-two")); err != nil {
		t.Fatal(err)
	}
	e.Config.SecretsKeeper = keeper
	if err := e.CheckSecretsKey(ctx); err != nil {
		t.Fatal(err)
	}
	sealed := secretfile.New(e.secretsDir(), keeper)
	// as if the start had stopped before the second file
	if err := secretfile.New(e.secretsDir(), nil).Set(ctx, e.secretKey("acme", "second"), []byte("plain-two")); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(e.Config.Root, keyCheckFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.Config.Root, keyCheckFile), bytes.Replace(b, []byte(`"sealed":true`), []byte(`"sealed":false`), 1), 0o600); err != nil { //nolint:gosec // the engine's own file
		t.Fatal(err)
	}
	e.Config.SecretsKeeper = testKeeper(t)
	if err := e.CheckSecretsKey(ctx); !core.IsCode(err, core.CodeUsage) {
		t.Fatalf("another key: %v", err)
	}
	e.Config.SecretsKeeper = keeper
	if err := e.CheckSecretsKey(ctx); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"brand_key": "k", "second": "plain-two"} {
		s, err := sealed.Get(ctx, e.secretKey("acme", name))
		if err != nil || string(s.Value) != want {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func testKeeper(t *testing.T) *secretlocal.Keeper {
	t.Helper()
	kp, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return secretlocal.NewKeeper(kp)
}

// A run is not made of a version removed since it was read.
func TestRunOfARemovedVersionIsRefused(t *testing.T) {
	e := purgeEngine(t)
	install(t, e)
	ctx := context.Background()
	// The flow is deleted while a start is between reading its version and
	// storing the run.
	starter := core.NewStarter(core.StarterDeps{
		Clock: e.Config.Clock, IDs: core.SystemIDs{}, Flows: e.Store.Flows, Runs: e.Store.Runs, Groups: e.Store.Groups,
		Jobs: e.Queue, RunLog: e.RunLog, Limits: e.Limits,
		Admit: func(tenant core.TenantID, v core.FlowVersion) (map[string]any, error) {
			if _, err := e.Flows.SetState(ctx, tenant, e.Config.Engine, v.Name, "", core.FlowPaused); err != nil {
				t.Fatal(err)
			}
			runs, err := e.Services.Runs.ListRuns(ctx, tenant, core.RunFilter{})
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range runs {
				if _, err := e.Services.State.FinishRun(ctx, tenant, r.ID, core.RunFinish{Status: core.RunCancelled, At: e.Config.Clock.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			if err := e.Flows.Delete(ctx, tenant, v.Name); err != nil {
				t.Fatal(err)
			}
			return e.admit(tenant, v)
		},
	})
	_, err := starter.Start(ctx, core.StartRequest{Tenant: "acme", Flow: "f", StartedBy: e.Config.Engine})
	if !core.IsCode(err, core.CodeFlowVersionConflict) {
		t.Errorf("start: %v", err)
	}
}

// Work that was waiting at the gate while a purge began is for the tenant the
// purge removes: it is not let through.
func TestWorkThatWaitedOutAPurgeIsRefused(t *testing.T) {
	var g gates
	g.mu.Lock()
	x := g.of("acme")
	g.mu.Unlock()
	x.work.Lock() // as a writer at the gate: the work waits
	got := make(chan error, 1)
	go func() {
		_, release, err := g.use(context.Background(), "acme")
		if err == nil {
			release()
		}
		got <- err
	}()
	time.Sleep(100 * time.Millisecond) // it has looked at the tenant's life and waits
	g.mu.Lock()
	x.end()
	x.life, x.end = context.WithCancel(context.Background())
	g.mu.Unlock()
	x.work.Unlock()
	if err := <-got; !core.IsCode(err, core.CodeTenantNotFound) {
		t.Fatalf("use = %v", err)
	}
}

const scheduled = "flow: s\nversion: 1.0.0\non:\n  - schedule: {rrule: \"FREQ=DAILY\"}\nsteps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: l1 }\n"

// noQueue fails to queue anything.
type noQueue struct{ core.Jobs }

func (noQueue) Enqueue(context.Context, core.JobSpec) (core.JobID, error) {
	return "", core.New(core.CodeInternal, "the queue is down")
}

// A version does not stay active when its fires cannot be queued.
func TestActivateDoesNotStayWithoutItsSchedule(t *testing.T) {
	e := purgeEngine(t)
	ctx := context.Background()
	if _, err := e.ProvisionTenant(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ApplyTemplate(ctx, "acme", "s", "1.0.0", nil); err != nil {
		t.Fatal(err)
	}
	queue := e.Scheduler.Jobs
	e.Scheduler.Jobs = noQueue{queue}
	if _, err := e.Flows.SetState(ctx, "acme", e.Config.Engine, "s", "", core.FlowActive); err == nil {
		t.Fatal("activated without a schedule")
	}
	if v, err := e.Services.Flows.Active(ctx, "acme", "s"); !core.IsCode(err, core.CodeFlowNotActive) {
		t.Fatalf("active: %+v %v", v.State, err)
	}
	e.Scheduler.Jobs = queue
	if _, err := e.Flows.SetState(ctx, "acme", e.Config.Engine, "s", "", core.FlowActive); err != nil {
		t.Fatal(err)
	}
}

const valued = "flow: v\nversion: 1.0.0\nx-values: { who: { max_length: 8 } }\nvars: { who: { type: string, default: ann } }\nsteps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: \"{{ vars.who }}\" }\n"

// A service tenant's run has the values its template was applied with, also
// when the operator's own commands, which fill in a flow's defaults, start or
// test it.
func TestOperatorStartsAServiceFlowWithItsValues(t *testing.T) {
	e := purgeEngine(t)
	ctx := context.Background()
	if _, err := e.ProvisionTenant(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	if err := e.SetSecret(ctx, "acme", "brand_key", []byte("k")); err != nil {
		t.Fatal(err)
	}
	applied, err := e.ApplyTemplate(ctx, "acme", "v", "1.0.0", map[string]any{"who": "bob"})
	if err != nil {
		t.Fatal(err)
	}
	req := core.StartRequest{
		Tenant: "acme", Flow: "v", Version: applied.Version.Hash, StartedBy: e.Config.Engine,
		Vars: map[string]any{"who": "ann"}, // the default, filled in
	}
	res, err := e.Services.Starter.Start(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Run.Vars["who"] != "bob" {
		t.Fatalf("vars = %v", res.Run.Vars)
	}
	// its test runs with them too
	got, err := e.TestFlow(ctx, "acme", TestRequest{Flow: "v", Ref: applied.Version.Hash, Caller: e.Config.Engine})
	if err != nil {
		t.Fatalf("flow test: %+v %v", got, err)
	}
}

// Deleting a flow cancels a fire still queued for it.
func TestDeletingAFlowCancelsItsQueuedFire(t *testing.T) {
	e := purgeEngine(t)
	ctx := context.Background()
	if _, err := e.ProvisionTenant(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	applied, err := e.ApplyTemplate(ctx, "acme", "s", "1.0.0", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Flows.SetState(ctx, "acme", e.Config.Engine, "s", "", core.FlowActive); err != nil {
		t.Fatal(err)
	}
	recs, err := e.Services.Triggers.ListTriggers(ctx, "acme", "s")
	if err != nil || len(recs) != 1 || recs[0].NextJob == "" {
		t.Fatalf("triggers: %+v %v", recs, err)
	}
	// paused without its triggers being stopped, as a fault would leave it
	if _, err := e.Services.Flows.SetState(ctx, "acme", "s", applied.Version.Hash, core.FlowPaused, e.Config.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.Flows.Delete(ctx, "acme", "s"); err != nil {
		t.Fatal(err)
	}
	job, err := e.Queue.Get(ctx, recs[0].NextJob)
	if err != nil || job.Status != core.JobCancelled {
		t.Fatalf("job: %v %v", job.Status, err)
	}
}

// A version whose schedule cannot be worked out is never stored as active,
// not even for a moment.
func TestScheduleIsWorkedOutBeforeActive(t *testing.T) {
	e := purgeEngine(t)
	ctx := context.Background()
	bad := "flow: w\nversion: 1.0.0\non:\n  - schedule: {rrule: \"FREQ=DAILY\", jitter: 1w}\nsteps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: l1 }\n"
	applied, err := e.Flows.Apply(ctx, core.DefaultTenant, e.Config.Engine, Source{File: "flow.yaml", Data: []byte(bad)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Flows.SetState(ctx, core.DefaultTenant, e.Config.Engine, "w", "", core.FlowActive); err == nil {
		t.Fatal("activated")
	}
	v, err := e.Services.Flows.GetVersion(ctx, core.DefaultTenant, "w", applied.Version.Hash)
	if err != nil || v.State != core.FlowDraft {
		t.Fatalf("state %s %v", v.State, err)
	}
}

// An operator's test of a service tenant's flow runs with the applied values,
// a required one without a default too.
func TestOperatorTestsAFlowWithARequiredValue(t *testing.T) {
	e := purgeEngine(t)
	ctx := context.Background()
	if _, err := e.ProvisionTenant(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	if err := e.SetSecret(ctx, "acme", "brand_key", []byte("k")); err != nil {
		t.Fatal(err)
	}
	applied, err := e.ApplyTemplate(ctx, "acme", "r", "1.0.0", map[string]any{"who": "bob"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.TestFlow(ctx, "acme", TestRequest{Flow: "r", Ref: applied.Version.Hash, Caller: e.Config.Engine})
	if err != nil {
		t.Fatalf("flow test: %+v %v", got, err)
	}
}

const required = "flow: r\nversion: 1.0.0\nx-values: { who: { max_length: 8 } }\nvars: { who: { type: string, required: true } }\nsteps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: \"{{ vars.who }}\" }\n"

// The operator's own runs are never given up, however often the process
// stopped while they were at work.
func TestOperatorRunIsNotGivenUp(t *testing.T) {
	e := purgeEngine(t)
	ctx := context.Background()
	if _, err := e.Flows.Apply(ctx, core.DefaultTenant, e.Config.Engine, Source{File: "flow.yaml", Data: []byte(kept)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Flows.SetState(ctx, core.DefaultTenant, e.Config.Engine, "f", "", core.FlowActive); err != nil {
		t.Fatal(err)
	}
	res, err := e.Services.Starter.Start(ctx, core.StartRequest{Tenant: core.DefaultTenant, Flow: "f", StartedBy: e.Config.Engine})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(core.RunAdvancePayload{Tenant: core.DefaultTenant, Run: res.Run.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.advance(ctx, core.Job{ID: "job", Tenant: core.DefaultTenant, Payload: payload, Expired: 9}); err != nil {
		t.Fatal(err)
	}
	run, err := e.Services.Runs.GetRun(ctx, core.DefaultTenant, res.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Failure != nil && run.Failure.Code == core.CodeRunAbandoned {
		t.Fatalf("run given up: %s", run.Failure.Message)
	}
}

// What `flo flow apply` gives a service tenant is what was applied last.
func TestFlowApplyMarksTheVersionAppliedLast(t *testing.T) {
	e := purgeEngine(t)
	ctx := context.Background()
	if _, err := e.ProvisionTenant(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"1.0.0", "2.0.0"} {
		if _, err := e.ApplyTemplate(ctx, "acme", "f", v, nil); err != nil {
			t.Fatal(err)
		}
	}
	old, err := e.Flows.Apply(ctx, "acme", e.Config.Engine, Source{File: "flow.yaml", Data: []byte(kept)})
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.Flows.SetState(ctx, "acme", e.Config.Engine, "f", "", core.FlowActive)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version.Hash != old.Version.Hash || got.Version.Version != "1.0.0" {
		t.Fatalf("activated %s", got.Version.Version)
	}
}
