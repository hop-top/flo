package serve

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"

	"hop.top/kit/go/storage/secret"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/store/tenants"
)

// ProvisionResult is what ProvisionTenant did.
type ProvisionResult struct {
	Created      bool
	Capabilities []string
}

// ProvisionTenant creates the service tenant t, or brings an existing one up
// to date: restricted to the platform pack, its engine profile holding the
// capabilities of the pack's actions and nothing else. A tenant the service
// did not create is never taken over (tenant_unmanaged).
func (e *Engine) ProvisionTenant(ctx context.Context, t core.TenantID) (ProvisionResult, error) {
	if err := core.RequireTenant(t); err != nil {
		return ProvisionResult{}, err //nolint:wrapcheck // *core.Error
	}
	ctx, release, err := e.Use(ctx, t)
	if err != nil {
		return ProvisionResult{}, err
	}
	defer release()
	e.provision.Lock()
	defer e.provision.Unlock()
	reg := e.Store.Registry()
	_, marked, err := reg.Service(t)
	if err != nil {
		return ProvisionResult{}, err //nolint:wrapcheck // *core.Error
	}
	exists := reg.Exists(t)
	if exists && !marked {
		return ProvisionResult{}, core.Errorf(core.CodeTenantUnmanaged, "tenant %s exists and the service did not create it", t)
	}
	caps, err := e.platformCapabilities()
	if err != nil {
		return ProvisionResult{}, err
	}
	if err := e.syncService(ctx, t, caps); err != nil {
		return ProvisionResult{}, err
	}
	if !exists {
		e.gates.made(t)
	}
	return ProvisionResult{Created: !exists, Capabilities: caps}, nil
}

// syncService marks t, creates its storage and sets its grants. The mark is
// written first: a tenant is never there unrestricted.
func (e *Engine) syncService(ctx context.Context, t core.TenantID, caps []string) error {
	reg := e.Store.Registry()
	if err := reg.MarkService(t, tenants.Service{Pack: e.Config.Platform}); err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	if err := reg.Ensure(ctx, t); err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	if _, err := e.Grants.SyncEngine(ctx, t, e.Config.Engine, caps); err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	return e.Pruner.Ensure(ctx, t) //nolint:wrapcheck // *core.Error
}

// platformCapabilities are the capabilities of the platform pack's nodes,
// sorted; an engine with no platform pack installed has no service tenants.
func (e *Engine) platformCapabilities() ([]string, error) {
	if e.Config.Platform == "" {
		return nil, core.New(core.CodeUsage, "no platform pack is configured")
	}
	set := map[string]bool{}
	found := false
	for _, lp := range e.Nodes.Packs.Loaded {
		if lp.Pack.Pack != e.Config.Platform {
			continue
		}
		found = true
		for _, n := range lp.Nodes {
			for _, c := range n.Capabilities {
				set[c] = true
			}
		}
	}
	if !found {
		return nil, core.Errorf(core.CodeUsage, "platform pack %q is not installed under %s", e.Config.Platform, e.Config.PacksDir)
	}
	out := make([]string, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	sort.Strings(out)
	return out, nil
}

// ServiceTenant reports that t exists and is a service tenant; tenant_not_found
// otherwise, the same for a tenant of the operator as for none.
func (e *Engine) ServiceTenant(t core.TenantID) error {
	_, ok, err := e.Store.Registry().Service(t)
	if err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	if !ok || !e.Store.Registry().Exists(t) {
		return core.Errorf(core.CodeTenantNotFound, "tenant %s not found", t)
	}
	return nil
}

// secretKey is where a secret of a service tenant lives; the profile is the
// one its flows run as.
func (e *Engine) secretKey(t core.TenantID, name string) string {
	return string(t) + "/" + e.Config.Engine + "/" + name
}

// SetSecret stores a secret of a service tenant.
func (e *Engine) SetSecret(ctx context.Context, t core.TenantID, name string, value []byte) error {
	if err := e.ServiceTenant(t); err != nil {
		return err
	}
	if err := e.checkQuota(ctx, t); err != nil {
		return err
	}
	if err := e.serviceSecrets.Set(ctx, e.secretKey(t, name), value); err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	return nil
}

// DeleteSecret removes a secret of a service tenant; a missing one is not an
// error.
func (e *Engine) DeleteSecret(ctx context.Context, t core.TenantID, name string) error {
	if err := e.ServiceTenant(t); err != nil {
		return err
	}
	if err := e.serviceSecrets.Delete(ctx, e.secretKey(t, name)); err != nil && !errors.Is(err, secret.ErrNotFound) {
		return core.Wrap(core.CodeInternal, err)
	}
	return nil
}

// PurgeTenant removes a service tenant and all of it: flows, runs, logs,
// jobs, secrets and files. Steps in flight are interrupted. Purging a tenant
// that is not there does nothing; one the service did not create is refused.
// A purge takes the tenant that was there when it was asked for: one made
// under the name since, after another purge, is left alone.
func (e *Engine) PurgeTenant(ctx context.Context, t core.TenantID) (err error) {
	if err := core.RequireTenant(t); err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	asked := e.gates.incarnation(t)
	e.at("purge asked", t)
	reg := e.Store.Registry()
	_, marked, err := reg.Service(t)
	if err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	if !marked {
		if reg.Exists(t) {
			return core.Errorf(core.CodeTenantUnmanaged, "tenant %s exists and the service did not create it", t)
		}
		return nil
	}
	e.at("purge found", t)
	// The tenant's own work ends before the lock every purge takes: a slow
	// step of one tenant does not hold up the removal of another.
	done, ok := e.gates.close(t, asked)
	if !ok {
		return nil // another purge removed it
	}
	removed := false
	defer func() { done(removed) }()
	e.at("purge closed", t)
	e.purge.Lock()
	defer e.purge.Unlock()
	e.at("purge queue", t)
	if err := e.Queue.DeleteTenant(ctx, t); err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	e.at("purge secrets", t)
	// The secrets directory of the tenant, whatever profile wrote into it.
	if err := os.RemoveAll(filepath.Join(e.secretsDir(), string(t))); err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	e.at("purge database", t)
	if err := e.Store.Drop(t); err != nil {
		return core.Wrap(core.CodeInternal, err)
	}
	e.at("purge files", t)
	if err := reg.Remove(t); err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	removed = true
	e.health.set(t, nil)
	e.meter.forget(t)
	return nil
}

// at is where a test holds up a step of the engine.
func (e *Engine) at(point string, t core.TenantID) {
	if e.hold != nil {
		e.hold(point, t)
	}
}

// SecretsDir is where a data root keeps the secrets of service tenants, one
// file each.
func SecretsDir(root string) string { return filepath.Join(root, "secrets") }

func (e *Engine) secretsDir() string { return SecretsDir(e.Config.Root) }

// CheckPlatform fails when no service tenant could be served: the platform
// pack is not configured or not installed, or a template of it is refused.
func (e *Engine) CheckPlatform() error {
	if _, err := e.platformCapabilities(); err != nil {
		return err
	}
	_, err := e.Templates(e.Config.Platform)
	return err
}

// PurgeRuns deletes the runs of a service tenant that finished longer than
// Config.RunsRetention ago, with their records, logs and jobs. It does
// nothing for another tenant or with no retention set.
func (e *Engine) PurgeRuns(ctx context.Context, t core.TenantID) (int, error) {
	_, ok, err := e.Store.Registry().Service(t)
	if err != nil || !ok || e.Config.RunsRetention <= 0 {
		return 0, err //nolint:wrapcheck // *core.Error
	}
	cutoff := e.Config.Clock.Now().Add(-e.Config.RunsRetention)
	ids, err := e.Store.ExpiredRuns(ctx, t, cutoff)
	if err != nil {
		return 0, err //nolint:wrapcheck // *core.Error
	}
	// Files and jobs first, records last: what fails here is found again by
	// the next purge.
	dir := e.Store.Registry().RunsDir(t)
	for _, id := range ids {
		// The run's log and anything recorded beside it.
		files, err := filepath.Glob(filepath.Join(dir, string(id)+"*"))
		if err != nil {
			return 0, core.Wrap(core.CodeInternal, err)
		}
		for _, f := range files {
			if err := os.RemoveAll(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return 0, core.Wrap(core.CodeInternal, err)
			}
		}
	}
	if err := e.Queue.DeleteRuns(ctx, t, ids); err != nil {
		return 0, err //nolint:wrapcheck // *core.Error
	}
	if err := e.Store.DeleteRuns(ctx, t, ids, cutoff); err != nil {
		return 0, err //nolint:wrapcheck // *core.Error
	}
	e.meter.stale(t)
	return len(ids), nil
}

// ForeignTenants are the tenants of the data root that the service did not
// make and that are in use: a flow or a run, or any tenant but the engine's
// own, which opening the engine creates.
func (e *Engine) ForeignTenants(ctx context.Context) ([]core.TenantID, error) {
	all, err := e.Services.Tenants.List(ctx)
	if err != nil {
		return nil, err //nolint:wrapcheck // port error passes through
	}
	var out []core.TenantID
	for _, t := range all {
		// A mark that cannot be read is a service tenant's: the start-up
		// pass reports it, and the others are served.
		_, service, err := e.Policy(t)
		if err != nil || service {
			continue
		}
		if t == e.Config.Tenant {
			flows, err := e.Services.Flows.ListFlows(ctx, t)
			if err != nil {
				return nil, err //nolint:wrapcheck // port error passes through
			}
			runs, err := e.Services.Runs.ListRuns(ctx, t, core.RunFilter{Limit: 1})
			if err != nil {
				return nil, err //nolint:wrapcheck // port error passes through
			}
			if len(flows) == 0 && len(runs) == 0 {
				continue
			}
		}
		out = append(out, t)
	}
	return out, nil
}

// Use takes the tenant for one piece of work: it cannot be purged until
// release is called. The returned context ends when a purge starts.
func (e *Engine) Use(ctx context.Context, t core.TenantID) (context.Context, func(), error) {
	return e.gates.use(ctx, t)
}

// gates keeps a purge and the work of one tenant apart. A tenant has one gate
// for the life of the process, whatever is removed and made again under its
// name.
type gates struct {
	mu sync.Mutex
	m  map[core.TenantID]*gate
}

type gate struct {
	// work is held shared by the tenant's work and alone by its purge.
	work sync.RWMutex
	// purging lets one purge of the tenant at a time at the gate.
	purging sync.Mutex
	// life ends when a purge starts; the purge opens a new one. It and
	// incarnation are guarded by gates.mu.
	life context.Context
	end  context.CancelFunc
	// incarnation counts the tenants of this name: made or removed.
	incarnation uint64
}

// of is the gate of t; g.mu is held.
func (g *gates) of(t core.TenantID) *gate {
	if g.m == nil {
		g.m = map[core.TenantID]*gate{}
	}
	x := g.m[t]
	if x == nil {
		x = &gate{}
		x.life, x.end = context.WithCancel(context.Background())
		g.m[t] = x
	}
	return x
}

func purging(t core.TenantID) error {
	return core.Errorf(core.CodeTenantNotFound, "tenant %s is being purged", t)
}

func (g *gates) use(ctx context.Context, t core.TenantID) (context.Context, func(), error) {
	g.mu.Lock()
	x := g.of(t)
	life := x.life
	g.mu.Unlock()
	if life.Err() != nil {
		return ctx, nil, purging(t)
	}
	x.work.RLock()
	// The wait may have been a purge: the work was for what it removed.
	g.mu.Lock()
	same := x.life == life && life.Err() == nil
	g.mu.Unlock()
	if !same {
		x.work.RUnlock()
		return ctx, nil, purging(t)
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(life, cancel)
	return ctx, func() {
		stop()
		cancel()
		x.work.RUnlock()
	}, nil
}

// incarnation is which tenant of its name t is now.
func (g *gates) incarnation(t core.TenantID) uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	if x := g.m[t]; x != nil {
		return x.incarnation
	}
	return 0
}

// made records that a tenant was made under the name.
func (g *gates) made(t core.TenantID) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.of(t).incarnation++
}

// close stops the tenant's work, waits for it and keeps new work out until
// done is called, telling whether the tenant was removed. ok is false, and
// nothing is stopped, when the tenant of that incarnation is no more: a
// purge asked for it does not take what was made since.
func (g *gates) close(t core.TenantID, incarnation uint64) (done func(removed bool), ok bool) {
	g.mu.Lock()
	x := g.of(t)
	g.mu.Unlock()
	x.purging.Lock()
	g.mu.Lock()
	if x.incarnation != incarnation {
		g.mu.Unlock()
		x.purging.Unlock()
		return nil, false
	}
	x.end()
	g.mu.Unlock()
	x.work.Lock()
	return func(removed bool) {
		g.mu.Lock()
		x.life, x.end = context.WithCancel(context.Background())
		if removed {
			x.incarnation++
		}
		g.mu.Unlock()
		x.work.Unlock()
		x.purging.Unlock()
	}, true
}

// gatedWorker runs every job inside its tenant's gate, and drops the jobs of
// a tenant that is gone: running one would create it again.
type gatedWorker struct {
	core.JobWorker
	e *Engine
}

// Handle implements core.JobWorker.
func (w gatedWorker) Handle(t core.JobType, h core.JobHandler) {
	w.JobWorker.Handle(t, func(ctx context.Context, j core.Job) error {
		if j.Tenant == "" {
			return h(ctx, j)
		}
		ctx, release, err := w.e.Use(ctx, j.Tenant)
		if err != nil {
			// Being purged: the purge deletes the job. Not done, so that a
			// purge that fails leaves the run its job.
			return err
		}
		defer release()
		if !w.e.Store.Registry().Exists(j.Tenant) {
			return nil
		}
		return h(ctx, j)
	})
}
