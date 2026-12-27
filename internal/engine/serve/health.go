package serve

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/jobs"
)

// DefaultTenantRetry is how often a tenant whose start-up pass failed is
// tried again.
const DefaultTenantRetry = 30 * time.Second

// TenantFailure is a tenant the engine could not take up, and at which step.
// The error itself is in the log.
type TenantFailure struct {
	Tenant core.TenantID `json:"tenant"`
	Step   string        `json:"step"`
	Code   core.Code     `json:"code"`
}

type health struct {
	mu     sync.Mutex
	failed map[core.TenantID]TenantFailure
}

func (h *health) set(t core.TenantID, f *TenantFailure) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if f == nil {
		delete(h.failed, t)
		return
	}
	if h.failed == nil {
		h.failed = map[core.TenantID]TenantFailure{}
	}
	h.failed[t] = *f
}

// FailedTenants are the tenants waiting to be taken up again, by name.
func (e *Engine) FailedTenants() []TenantFailure {
	e.health.mu.Lock()
	defer e.health.mu.Unlock()
	var out []TenantFailure
	for _, f := range e.health.failed {
		out = append(out, f)
	}
	slices.SortFunc(out, func(a, b TenantFailure) int {
		if a.Tenant < b.Tenant {
			return -1
		}
		return 1
	})
	return out
}

func (e *Engine) failTenant(t core.TenantID, step string, err error) {
	code := core.CodeOf(err)
	if code == "" {
		code = core.CodeInternal
	}
	e.Config.Logger.Error("tenant not taken up; it is tried again", "tenant", t, "step", step, "error", err)
	e.health.set(t, &TenantFailure{Tenant: t, Step: step, Code: code})
}

// takeUp is the start-up pass of one tenant. Each step runs whatever another
// came to; a failed one marks the tenant and is returned.
func (e *Engine) takeUp(ctx context.Context, t core.TenantID) error {
	var first error
	var at string
	step := func(name string, do func() error) {
		err := func() (err error) {
			defer func() {
				if p := recover(); p != nil {
					err = core.Errorf(core.CodeInternal, "panic: %v", p)
				}
			}()
			return do()
		}()
		if err != nil && first == nil {
			first, at = err, name
		}
	}
	service := false
	step("mark", func() error {
		var err error
		_, service, err = e.Policy(t)
		return err
	})
	if first != nil {
		e.failTenant(t, at, first)
		return fmt.Errorf("tenant %s: %w", t, first)
	}
	if service && e.Config.Platform != "" {
		step("grants", func() error {
			caps, err := e.platformCapabilities()
			if err != nil {
				return err
			}
			return e.syncService(ctx, t, caps)
		})
	}
	if service && e.Config.SecretsKeeper != nil {
		step("secrets", func() error { return e.sealTenant(ctx, t) })
	}
	step("runs", func() error {
		_, err := jobs.ReconcileTenant(ctx, jobs.ReconcileDeps{
			Tenants: e.Services.Tenants, Runs: e.Services.Runs, Jobs: e.Queue, Resumer: e.Services.Resumer,
			Approvals: e.Services.Approvals, Starter: e.Services.Starter,
		}, t)
		return err //nolint:wrapcheck // port error passes through
	})
	step("schedules", func() error { return e.Scheduler.ReconcileTenant(ctx, t) })
	step("calendar", func() error { return e.Calendar.ReconcileTenant(ctx, t) })
	if service {
		step("retention", func() error {
			_, err := e.PurgeRuns(ctx, t)
			return err
		})
	}
	step("jobs", func() error {
		if err := e.Approvals.EnsurePoll(ctx, t); err != nil {
			return err //nolint:wrapcheck // *core.Error
		}
		return e.Pruner.Ensure(ctx, t) //nolint:wrapcheck // *core.Error
	})
	if first != nil {
		e.failTenant(t, at, first)
		return fmt.Errorf("tenant %s: %w", t, first)
	}
	e.health.set(t, nil)
	return nil
}

// retryTenants takes up the failed tenants again, until ctx is done.
func (e *Engine) retryTenants(ctx context.Context) {
	every := e.Config.TenantRetry
	if every <= 0 {
		every = DefaultTenantRetry
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		for _, f := range e.FailedTenants() {
			e.retryTenant(ctx, f.Tenant)
		}
	}
}

func (e *Engine) retryTenant(ctx context.Context, t core.TenantID) {
	ctx, release, err := e.Use(ctx, t)
	if err != nil {
		return // being purged, which clears the mark
	}
	defer release()
	if !e.Store.Registry().Exists(t) {
		e.health.set(t, nil)
		return
	}
	defer e.Flows.lock(t)() // no flow of the tenant changes under the pass
	_ = e.takeUp(ctx, t)    // marked again when it fails
}
