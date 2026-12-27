package serve

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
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
	if _, err := e.Flows.Apply(ctx, "acme", e.Config.Engine, Source{File: "flow.yaml", Data: []byte(kept)}); err != nil {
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
	_, _, err := e.Services.Runs.CreateRun(context.Background(), core.NewRun{
		ID: core.NewRunID(core.SystemIDs{}), Tenant: "acme", Flow: core.FlowRef{Name: "f", Hash: "gone"}, PinnedVersion: true,
	})
	if !core.IsCode(err, core.CodeFlowVersionConflict) {
		t.Errorf("create: %v", err)
	}
}
