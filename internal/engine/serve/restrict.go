package serve

import (
	"context"
	"strings"

	"hop.top/kit/go/storage/secret"

	"hop.top/flo/internal/access/restrict"
	"hop.top/flo/internal/core"
	"hop.top/flo/internal/store/tenants"
	"hop.top/flo/spec"
	"hop.top/flo/spec/node"
)

// Activation gates (Config.ActivationGate).
const (
	// GateTested activates a version that validates and has a passing test.
	GateTested = "tested"
	// GateValidated activates a version that validates.
	GateValidated = "validated"
)

// validatedGate is the ActivationGate of a service whose flows are tested
// before they reach it: the version validates. The caller has checked the
// grants.
type validatedGate struct{ flows *Flows }

var _ core.ActivationGate = validatedGate{}

// Allow implements core.ActivationGate.
func (g validatedGate) Allow(ctx context.Context, tenant core.TenantID, v core.FlowVersion) error {
	ck, err := g.flows.Check(ctx, tenant, Source{File: v.Name + ".yaml", Bundle: v.Bundle, Data: v.Source})
	if err != nil {
		return err
	}
	return ck.Report.Err()
}

// Policy returns the restriction a tenant is under; ok is false for a tenant
// that is not a service tenant. A mark that cannot be read is an error, so
// nothing runs unrestricted by accident.
func (e *Engine) Policy(tenant core.TenantID) (restrict.Policy, bool, error) {
	mark, ok, err := e.Store.Registry().Service(tenant)
	if err != nil || !ok {
		return restrict.Policy{}, false, err //nolint:wrapcheck // *core.Error
	}
	return restrict.Policy{Pack: mark.Pack, Profile: e.Config.Engine}, true, nil
}

// admitDocument is the executor's look at a flow before it expands it.
func (e *Engine) admitDocument(tenant core.TenantID, f *spec.Flow) error {
	p, ok, err := e.Policy(tenant)
	if err != nil || !ok {
		return err
	}
	return violation(p.Document(f))
}

// Limits are the run limits of a tenant: none of its own but for a service
// tenant.
func (e *Engine) Limits(tenant core.TenantID) (core.RunLimits, error) {
	p, ok, err := e.Policy(tenant)
	if err != nil || !ok {
		return core.RunLimits{}, err
	}
	return p.Limits(), nil
}

// scopeConfig leaves a restricted tenant its platform pack's configuration
// only: what else the operator set is not for its flows to read or send.
func (e *Engine) scopeConfig(tenant core.TenantID, config map[string]any) (map[string]any, error) {
	p, ok, err := e.Policy(tenant)
	if err != nil || !ok {
		return config, err
	}
	out := map[string]any{}
	if v, ok := config[p.Pack]; ok {
		out[p.Pack] = v
	}
	return out, nil
}

// violation is the error of the first violation, nil for none.
func violation(vs []restrict.Violation) error {
	if len(vs) == 0 {
		return nil
	}
	v := vs[0]
	msg := v.Message
	if v.Step != "" {
		msg = "step " + v.Step + ": " + msg
	}
	code := core.CodeFlowRestricted
	switch {
	case v.Code != "":
		code = v.Code
	case v.Invalid:
		code = core.CodeInvalidFlow
	}
	out := core.New(code, msg)
	if v.Step != "" {
		out = out.WithDetail("step", v.Step)
	}
	return out
}

// checkPlan is the executor's look at a run's flow before any step of it
// runs: the version on record against the nodes as they resolve now.
func (e *Engine) checkPlan(ctx context.Context, tenant core.TenantID, f *spec.Flow, steps []spec.Step, bundle string) error {
	p, ok, err := e.Policy(tenant)
	if err != nil || !ok {
		return err
	}
	vs := p.Flow(f, steps, func(ref string) (*node.Spec, string, string, error) {
		n, err := e.Nodes.Registry.Resolve(ctx, core.NodeScope{Tenant: tenant, Bundle: bundle}, ref)
		if err != nil {
			return nil, "", "", err //nolint:wrapcheck // *core.Error
		}
		return n.Spec, string(n.Source.Layer), n.Source.Pack, nil
	})
	return violation(vs)
}

// guardedRunner is the last check before anything is executed: under a
// restriction only platform actions are dispatched, and their requests are
// held to the pack's configured addresses.
type guardedRunner struct {
	e     *Engine
	inner core.Runner
}

// Run implements core.Runner.
func (r guardedRunner) Run(ctx context.Context, inv core.Invocation) (core.Result, error) {
	p, ok, err := r.e.Policy(inv.Tenant)
	if err != nil {
		return core.Result{}, err
	}
	if !ok {
		return r.inner.Run(ctx, inv) //nolint:wrapcheck // the runner's own contract
	}
	refused := func(err error) (core.Result, error) {
		return core.Result{Outcome: core.OutcomeFailed, Effect: core.EffectNone, Err: core.Wrap(core.CodeFlowRestricted, err)}, nil
	}
	if inv.Kind != core.StepKindNode || inv.Node == nil {
		return refused(core.Errorf(core.CodeFlowRestricted, "step %s: %s steps are not run for service tenants", inv.StepID, inv.Kind))
	}
	if err := p.Node(inv.Node, string(inv.NodeSource.Layer), inv.NodeSource.Pack); err != nil {
		return refused(err)
	}
	ctx = core.WithPinnedOrigins(ctx, restrict.Origins(r.e.Config.ExprConfig[p.Pack]))
	return r.inner.Run(ctx, inv) //nolint:wrapcheck // the runner's own contract
}

// tenantSecrets keeps the secrets of service tenants in their own store: a
// key starts with its tenant. A service tenant never falls back to the
// operator's store, whose environment names do not keep tenants apart.
type tenantSecrets struct {
	reg     *tenants.Registry
	service secret.Store
	other   secret.Store
}

func (s tenantSecrets) of(key string) (secret.Store, error) {
	first, _, _ := strings.Cut(key, "/")
	if t := core.TenantID(first); t.Valid() {
		_, ok, err := s.reg.Service(t)
		if err != nil {
			return nil, err //nolint:wrapcheck // *core.Error
		}
		if ok {
			return s.service, nil
		}
	}
	return s.other, nil
}

// Get implements secret.Store.
func (s tenantSecrets) Get(ctx context.Context, key string) (*secret.Secret, error) {
	st, err := s.of(key)
	if err != nil {
		return nil, err
	}
	return st.Get(ctx, key) //nolint:wrapcheck // the store's own error
}

// List implements secret.Store.
func (s tenantSecrets) List(ctx context.Context, prefix string) ([]string, error) {
	st, err := s.of(prefix)
	if err != nil {
		return nil, err
	}
	return st.List(ctx, prefix) //nolint:wrapcheck // the store's own error
}

// Exists implements secret.Store.
func (s tenantSecrets) Exists(ctx context.Context, key string) (bool, error) {
	st, err := s.of(key)
	if err != nil {
		return false, err
	}
	return st.Exists(ctx, key) //nolint:wrapcheck // the store's own error
}
