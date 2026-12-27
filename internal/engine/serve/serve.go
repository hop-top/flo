package serve

import (
	"context"
	"os"
	"time"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/jobs"
	"hop.top/flo/internal/version"
)

// DefaultShutdownGrace is how long Serve lets running steps finish after its
// context is done before cancelling them; a cancelled turn is picked up again
// by the next engine (the step it interrupted is recovered, not repeated if it
// had succeeded).
const DefaultShutdownGrace = 30 * time.Second

// Serve runs the engine until ctx is done: the start-up pass, then the worker
// pollers that advance runs, fire triggers and poll approvals. When ctx is
// done it stops claiming and waits for running steps to finish (drain), up to
// the shutdown grace.
//
// The start-up pass queues what a crash left unqueued: a run advance job lost
// between storing the run and queueing it, a schedule's next fire, a calendar trigger's sync, the next
// approval poll; and it releases claims of workers that stopped heartbeating.
func (e *Engine) Serve(ctx context.Context) error {
	host, _ := os.Hostname()
	release, err := claimState(e.Config.Root, State{
		PID: os.Getpid(), Host: host, Since: e.Config.Clock.Now().UTC(), Version: version.Version(),
		Tenant: string(e.Config.Tenant), Pollers: e.pollers(), Root: e.Config.Root,
	})
	if err != nil {
		return err
	}
	defer release()
	if err := e.CheckSecretsKey(ctx); err != nil {
		return err
	}
	if err := e.startup(ctx); err != nil {
		if ctx.Err() != nil {
			return nil //nolint:nilerr // stopped while starting: the pass was cut short, not faulty
		}
		return err
	}
	e.Config.Logger.Info("engine serving", "root", e.Config.Root, "tenant", e.Config.Tenant, "pollers", e.pollers())
	e.ready.Store(true)
	defer e.ready.Store(false)
	if err := e.Worker.Serve(ctx); err != nil {
		return err //nolint:wrapcheck // the worker's own error
	}
	e.Config.Logger.Info("engine stopped")
	return nil
}

// Ready reports that Serve has finished its start-up pass and is claiming
// jobs.
func (e *Engine) Ready() bool { return e.ready.Load() }

// startService brings the service tenants up to date: grants follow the
// installed platform pack, and what is past its retention goes.
func (e *Engine) startService(ctx context.Context, ts []core.TenantID) error {
	if err := e.Store.Registry().SweepRemoved(); err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	for _, t := range ts {
		_, service, err := e.Policy(t)
		if err != nil {
			return err
		}
		if !service {
			continue
		}
		if e.Config.Platform != "" {
			caps, err := e.platformCapabilities()
			if err != nil {
				return err
			}
			if err := e.syncService(ctx, t, caps); err != nil {
				return err
			}
		}
		if _, err := e.PurgeRuns(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) pollers() int {
	if e.Config.Pollers > 0 {
		return e.Config.Pollers
	}
	return 4 // jobs.NewWorker's default
}

// tenantShare is Config.TenantShare, or its default for a service.
func (e *Engine) tenantShare() int {
	switch {
	case e.Config.TenantShare > 0:
		return e.Config.TenantShare
	case e.Config.Platform == "":
		return 0
	}
	return max(1, e.pollers()/4)
}

func (e *Engine) startup(ctx context.Context) error {
	if _, err := e.Queue.ReleaseStaleClaims(ctx); err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	if _, err := jobs.Reconcile(ctx, jobs.ReconcileDeps{
		Tenants: e.Services.Tenants, Runs: e.Services.Runs, Jobs: e.Queue, Resumer: e.Services.Resumer, Approvals: e.Services.Approvals,
		Starter: e.Services.Starter,
	}); err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	if err := e.Scheduler.Reconcile(ctx); err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	if err := e.Calendar.Reconcile(ctx); err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	ts, err := e.Services.Tenants.List(ctx)
	if err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	if err := e.startService(ctx, ts); err != nil {
		return err
	}
	for _, t := range ts {
		if err := e.Approvals.EnsurePoll(ctx, t); err != nil {
			return err //nolint:wrapcheck // *core.Error
		}
		if err := e.Pruner.Ensure(ctx, t); err != nil {
			return err //nolint:wrapcheck // *core.Error
		}
	}
	return nil
}
