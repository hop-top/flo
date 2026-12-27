package serve

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"

	"hop.top/flo/internal/access/restrict"
	"hop.top/flo/internal/core"
	"hop.top/flo/internal/store/sqlite"
	"hop.top/flo/spec"
	"hop.top/flo/spec/cel"
	"hop.top/flo/spec/flowcheck"
	"hop.top/flo/spec/node"
)

// Flows validates, stores and activates flow versions. It is what `flo flow
// apply|validate|set` runs.
type Flows struct {
	svc   *core.Services
	nodes *Nodes
	// localHosts is privacy.local_hosts, read by V19.
	localHosts *node.LocalHosts
	// store removes versions and flows.
	store *sqlite.Store
	// policy is the restriction of a tenant (Engine.Policy).
	policy func(core.TenantID) (restrict.Policy, bool, error)
	// puts keeps the count of a service tenant's flows and versions and the
	// storing of one together.
	puts sync.Mutex
}

// NewFlows returns the flow operations over the engine's services.
func NewFlows(svc *core.Services, nodes *Nodes) *Flows { return &Flows{svc: svc, nodes: nodes} }

// Source is a flow document read from disk.
type Source struct {
	// File is the document's path.
	File string
	// Bundle is the directory whose nodes/ and trusts/ the flow sees; empty
	// for a single file (flow.md §2.4).
	Bundle string
	Data   []byte
}

// bundleFiles are the names of a bundle's document.
var bundleFiles = []string{"flow.yaml", "flow.yml"}

// ReadSource reads the flow at path: a directory is a bundle and its document
// is flow.yaml; a file named flow.yaml also makes its directory the bundle;
// any other file is a single-file flow.
func ReadSource(path string) (Source, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return Source{}, core.Wrap(core.CodeUsage, err)
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return Source{}, core.Errorf(core.CodeUsage, "flow %s: %v", path, err)
	}
	src := Source{File: abs}
	if fi.IsDir() {
		src.Bundle, src.File = abs, ""
		for _, n := range bundleFiles {
			if _, err := os.Stat(filepath.Join(abs, n)); err == nil {
				src.File = filepath.Join(abs, n)
				break
			}
		}
		if src.File == "" {
			return Source{}, core.Errorf(core.CodeUsage, "bundle %s has no flow.yaml", path).WithSuggestion("a flow bundle holds flow.yaml and, beside it, nodes/")
		}
	} else if b := filepath.Base(abs); b == bundleFiles[0] || b == bundleFiles[1] {
		src.Bundle = filepath.Dir(abs)
	}
	if src.Data, err = os.ReadFile(src.File); err != nil { //nolint:gosec // the flow document the caller named
		return Source{}, core.Errorf(core.CodeUsage, "flow %s: %v", path, err)
	}
	return src, nil
}

// Issue is one validation finding.
type Issue struct {
	Rule     string `json:"rule,omitempty" yaml:"rule,omitempty"`
	Code     string `json:"code" yaml:"code"`
	Severity string `json:"severity" yaml:"severity"`
	Step     string `json:"step,omitempty" yaml:"step,omitempty"`
	Field    string `json:"field,omitempty" yaml:"field,omitempty"`
	Message  string `json:"message" yaml:"message"`
}

// Report is what validating a flow found.
type Report struct {
	Flow     string  `json:"flow" yaml:"flow"`
	Version  string  `json:"version" yaml:"version"`
	Hash     string  `json:"hash" yaml:"hash"`
	Valid    bool    `json:"valid" yaml:"valid"`
	Errors   int     `json:"errors" yaml:"errors"`
	Warnings int     `json:"warnings" yaml:"warnings"`
	Issues   []Issue `json:"issues" yaml:"issues"`
}

// Err returns nil for a valid report, else the *core.Error of the first
// error, carrying every issue.
func (r Report) Err() error {
	if r.Valid {
		return nil
	}
	var first *Issue
	n := 0
	for i := range r.Issues {
		if r.Issues[i].Severity == string(flowcheck.SeverityError) {
			if first == nil {
				first = &r.Issues[i]
			}
			n++
		}
	}
	code := core.CodeInvalidFlow
	if c := core.Code(first.Code); c.Known() {
		code = c
	}
	msg := first.Message
	if first.Step != "" {
		msg = "step " + first.Step + ": " + msg
	}
	if n > 1 {
		msg += fmt.Sprintf(" (and %d more)", n-1)
	}
	return core.New(code, msg).WithDetail("issues", r.Issues).
		WithSuggestion("flo flow validate -f <flow> lists every finding")
}

// Checked is a validated flow document.
type Checked struct {
	Flow   *spec.Flow
	Report Report
	// Capabilities are every capability the flow's nodes declare, sorted.
	Capabilities []string
}

// Check parses src and applies every validation rule that needs the node
// layers and the grants on record (flow.md §8): a document that does not
// parse is an invalid_flow error; findings come back in the report.
func (f *Flows) Check(ctx context.Context, tenant core.TenantID, src Source) (Checked, error) {
	name := src.File
	if name == "" {
		name = "flow.yaml"
	}
	// The document is read first and its expressions compiled only after a
	// restricted tenant's were seen to be allowed.
	if err := f.documentSize(tenant, src); err != nil {
		return Checked{}, err
	}
	fl, err := spec.ParseFlow(bytes.NewReader(src.Data), filepath.Base(name))
	if err != nil {
		return Checked{}, core.Wrap(core.CodeInvalidFlow, err)
	}
	// Before anything expands the flow: see restrict.Policy.Document.
	if r, refused, err := f.refuseDocument(tenant, fl); err != nil || refused {
		return Checked{Flow: fl, Report: r}, err
	}
	if err := cel.Validate(fl); err != nil {
		return Checked{}, core.Wrap(core.CodeInvalidFlow, fmt.Errorf("%s: %w", filepath.Base(name), err))
	}
	loc, err := f.nodes.Locator(src.Bundle)
	if err != nil {
		return Checked{}, err
	}
	var flows spec.Locator
	if src.Bundle != "" {
		flows = &spec.DirLocator{Dirs: []string{src.Bundle}}
	}
	view, err := f.grantView(ctx, tenant)
	if err != nil {
		return Checked{}, err
	}
	rep := flowcheck.Check(fl, flowcheck.Options{Nodes: loc, Flows: flows, Grants: view, LocalHosts: f.localHosts})
	out := Checked{Flow: fl, Report: reportOf(fl, rep)}
	out.Capabilities = capabilitiesOf(fl, loc, flows)
	if err := f.restrict(tenant, fl, loc, flows, &out.Report); err != nil {
		return Checked{}, err
	}
	if err := f.constants(ctx, tenant, fl, &out.Report); err != nil {
		return Checked{}, err
	}
	return out, nil
}

// constants refuses an expression that passes the tenant's limits on its
// own, before the flow is stored or run.
func (f *Flows) constants(ctx context.Context, tenant core.TenantID, fl *spec.Flow, r *Report) error {
	var limits cel.Limits
	if f.policy != nil {
		p, ok, err := f.policy(tenant)
		if err != nil {
			return err
		}
		if ok {
			limits = p.Limits().Expr
		}
	}
	group, _ := fl.Concurrency["group"].(string)
	err := cel.CheckConstants(ctx, fl, group, cel.WithLimits(limits))
	var found cel.Errors
	if err == nil || !errors.As(err, &found) {
		return err //nolint:wrapcheck // the environment's own error
	}
	for _, e := range found {
		r.Issues = append(r.Issues, Issue{
			Code: e.Code, Severity: string(flowcheck.SeverityError), Step: e.Step, Field: e.Field, Message: e.Msg,
		})
		r.Errors++
		r.Valid = false
	}
	return nil
}

// documentSize refuses a restricted tenant's document before it is read.
func (f *Flows) documentSize(tenant core.TenantID, src Source) error {
	if f.policy == nil || len(src.Data) <= restrict.MaxDocumentBytes {
		return nil
	}
	if _, ok, err := f.policy(tenant); err != nil || !ok {
		return err
	}
	return core.Errorf(core.CodeFlowRestricted, "the flow document is larger than %d bytes", restrict.MaxDocumentBytes)
}

// Delete removes a flow that is not active and has no run open, with its
// versions, state and triggers. A flow that is not there does nothing.
func (f *Flows) Delete(ctx context.Context, tenant core.TenantID, flow string) error {
	if err := core.RequireTenant(tenant); err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	f.puts.Lock()
	defer f.puts.Unlock()
	if err := f.store.DeleteFlow(ctx, tenant, flow); err != nil {
		return err //nolint:wrapcheck // *core.Error
	}
	return f.svc.TrigSync.Unsync(ctx, tenant, flow) //nolint:wrapcheck // port error passes through
}

// room makes room for a new version of a service tenant's flow, removing old
// ones that are not active and have no run left; it refuses (too_many) a
// flow or version there is no room for.
func (f *Flows) room(ctx context.Context, tenant core.TenantID, name, hash string) error {
	vs, err := f.svc.Flows.ListVersions(ctx, tenant, name)
	switch {
	case core.IsCode(err, core.CodeFlowNotFound) || (err == nil && len(vs) == 0):
		all, lerr := f.svc.Flows.ListFlows(ctx, tenant)
		if lerr != nil {
			return lerr //nolint:wrapcheck // port error passes through
		}
		if len(all) >= restrict.MaxFlows {
			return core.Errorf(core.CodeTooMany, "a tenant holds at most %d flows", restrict.MaxFlows)
		}
		return nil
	case err != nil:
		return err //nolint:wrapcheck // port error passes through
	case slices.ContainsFunc(vs, func(v core.FlowVersion) bool { return v.Hash == hash }):
		return nil
	}
	for range len(vs) - restrict.MaxVersions + 1 {
		removed, err := f.store.PruneVersion(ctx, tenant, name)
		if err != nil {
			return err //nolint:wrapcheck // *core.Error
		}
		if !removed {
			return core.Errorf(core.CodeTooMany, "flow %s holds %d versions, the most it may, each active or with runs on record", name, restrict.MaxVersions)
		}
	}
	return nil
}

// refuseDocument reports a flow of a restricted tenant that must not even be
// expanded or validated.
func (f *Flows) refuseDocument(tenant core.TenantID, fl *spec.Flow) (Report, bool, error) {
	if f.policy == nil {
		return Report{}, false, nil
	}
	p, ok, err := f.policy(tenant)
	if err != nil || !ok {
		return Report{}, false, err
	}
	vs := p.Document(fl)
	if len(vs) == 0 {
		return Report{}, false, nil
	}
	issues := restrictedIssues(vs)
	for i, v := range vs {
		if v.Invalid {
			issues[i].Code = string(core.CodeInvalidFlow)
		}
	}
	// A refusal goes before what is merely unreadable.
	slices.SortStableFunc(issues, func(a, b Issue) int {
		return cmp.Compare(b2i(a.Code == string(core.CodeInvalidFlow)), b2i(b.Code == string(core.CodeInvalidFlow)))
	})
	r := Report{Flow: fl.Name, Version: fl.Version, Hash: fl.Hash, Issues: issues, Errors: len(vs)}
	return r, true, nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func restrictedIssues(vs []restrict.Violation) []Issue {
	out := make([]Issue, 0, len(vs))
	for _, v := range vs {
		out = append(out, Issue{
			Code: string(core.CodeFlowRestricted), Severity: string(flowcheck.SeverityError),
			Step: v.Step, Field: v.Field, Message: v.Message,
		})
		if v.Code != "" {
			out[len(out)-1].Code = string(v.Code)
		}
	}
	return out
}

// restrict adds, for a restricted tenant, an error for everything in the flow
// it may not hold, ahead of the other findings.
func (f *Flows) restrict(tenant core.TenantID, fl *spec.Flow, loc flowcheck.NodeResolver, flows spec.Locator, r *Report) error {
	if f.policy == nil {
		return nil
	}
	p, ok, err := f.policy(tenant)
	if err != nil || !ok {
		return err
	}
	if flows == nil {
		flows = &spec.DirLocator{} // nothing to include: refuseDocument saw to it
	}
	var vs []restrict.Violation
	steps, err := spec.Expand(fl, flows)
	if err != nil {
		steps = fl.Steps
		vs = []restrict.Violation{{Message: "the flow does not expand: " + err.Error(), Invalid: true}}
	}
	vs = append(vs, p.Flow(fl, steps, func(ref string) (*node.Spec, string, string, error) {
		e, err := loc.Locate(ref)
		if err != nil {
			return nil, "", "", err //nolint:wrapcheck // the resolver's own error
		}
		return e.Spec, string(e.Source.Layer), e.Source.Pack, nil
	})...)
	// What could not be read is the document's fault, not a rule of the
	// tenant's: the other findings say it. Kept, as invalid_flow, when none do.
	var refused, unread []restrict.Violation
	for _, v := range vs {
		if v.Invalid {
			unread = append(unread, v)
		} else {
			refused = append(refused, v)
		}
	}
	if len(unread) > 0 && r.Errors == 0 {
		issues := restrictedIssues(unread)
		for i := range issues {
			issues[i].Code = string(core.CodeInvalidFlow)
		}
		r.Issues = append(r.Issues, issues...)
		r.Errors += len(issues)
		r.Valid = false
	}
	if len(refused) > 0 {
		r.Issues = append(restrictedIssues(refused), r.Issues...)
		r.Errors += len(refused)
		r.Valid = false
	}
	return nil
}

func reportOf(fl *spec.Flow, rep flowcheck.Report) Report {
	r := Report{Flow: fl.Name, Version: fl.Version, Hash: fl.Hash, Issues: []Issue{}}
	for _, i := range rep {
		r.Issues = append(r.Issues, Issue{
			Rule: i.Rule, Code: i.Code, Severity: string(i.Severity), Step: i.Step, Field: i.Field, Message: i.Msg,
		})
		if i.Severity == flowcheck.SeverityError {
			r.Errors++
		} else {
			r.Warnings++
		}
	}
	r.Valid = r.Errors == 0
	return r
}

// capabilitiesOf collects what the flow's node steps declare.
func capabilitiesOf(fl *spec.Flow, loc flowcheck.NodeResolver, flows spec.Locator) []string {
	steps := fl.Steps
	if flows != nil {
		if exp, err := spec.Expand(fl, flows); err == nil {
			steps = exp
		}
	}
	set := map[string]bool{}
	var walk func([]spec.Step)
	walk = func(ss []spec.Step) {
		for i := range ss {
			if ss[i].IsNode() {
				if e, err := loc.Locate(ss[i].Uses); err == nil {
					for _, c := range e.Spec.Capabilities {
						set[c] = true
					}
				}
			}
			walk(ss[i].Steps)
		}
	}
	walk(steps)
	out := make([]string, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// grantView is flowcheck's narrow view of the grants on record.
type grantView map[string][]string

func (g grantView) Capabilities(profile string) ([]string, bool) {
	c, ok := g[profile]
	return c, ok
}

func (f *Flows) grantView(ctx context.Context, tenant core.TenantID) (grantView, error) {
	gs, err := f.svc.Grants.List(ctx, tenant, "")
	if err != nil {
		return nil, err //nolint:wrapcheck // port error passes through
	}
	v := grantView{}
	for _, g := range gs {
		v[g.Profile] = append(v[g.Profile], g.Capability)
	}
	return v, nil
}

// ApplyResult is what Apply did.
type ApplyResult struct {
	Version core.FlowVersion
	// Created is false when the same content was already stored: the existing
	// version is returned and nothing changed.
	Created bool
	Report  Report
}

// Apply validates src, checks that caller may use the flow's run_as and that
// profile holds every capability the nodes declare (V18), and stores it as a
// new version when its content is new (draft). Same bytes is the same version.
func (f *Flows) Apply(ctx context.Context, tenant core.TenantID, caller string, src Source) (ApplyResult, error) {
	if err := core.RequireTenant(tenant); err != nil {
		return ApplyResult{}, err //nolint:wrapcheck // *core.Error
	}
	ck, err := f.Check(ctx, tenant, src)
	if err != nil {
		return ApplyResult{}, err
	}
	if err := ck.Report.Err(); err != nil {
		return ApplyResult{Report: ck.Report}, err
	}
	if err := f.svc.Grants.CheckFlow(ctx, core.GrantCheck{Tenant: tenant, Caller: caller, RunAs: ck.Flow.RunAs, Capabilities: ck.Capabilities}); err != nil {
		return ApplyResult{Report: ck.Report}, err //nolint:wrapcheck // *core.Error
	}
	if f.policy != nil {
		_, service, err := f.policy(tenant)
		if err != nil {
			return ApplyResult{}, err
		}
		if service {
			f.puts.Lock()
			defer f.puts.Unlock()
			if err := f.room(ctx, tenant, ck.Flow.Name, ck.Flow.Hash); err != nil {
				return ApplyResult{}, err
			}
		}
	}
	v, created, err := f.svc.Flows.PutVersion(ctx, core.NewFlowVersion{
		Tenant: tenant, Name: ck.Flow.Name, Version: ck.Flow.Version, Hash: ck.Flow.Hash,
		Source: src.Data, Bundle: src.Bundle, At: f.svc.Clock.Now(),
	})
	if err != nil {
		return ApplyResult{}, err //nolint:wrapcheck // port error passes through
	}
	return ApplyResult{Version: v, Created: created, Report: ck.Report}, nil
}

// SetStateResult is what SetState did.
type SetStateResult struct {
	Version core.FlowVersion
	// Changed is false when the version already had the state.
	Changed bool
}

// SetState activates or pauses a flow. Activating checks the version again
// (validation, then the grants of the caller, then the ActivationGate), makes
// it the version new runs start on and syncs its triggers; ref names the
// version (hash or document version), empty is the newest. Pausing the live
// version stops its triggers; its runs continue. Setting the state a
// version has is a no-op, but an already active flow has its triggers synced
// again, which repairs a half-finished activation.
func (f *Flows) SetState(ctx context.Context, tenant core.TenantID, caller, flow, ref string, state core.FlowState) (SetStateResult, error) {
	if err := core.RequireTenant(tenant); err != nil {
		return SetStateResult{}, err //nolint:wrapcheck // *core.Error
	}
	switch state {
	case core.FlowActive:
		return f.activate(ctx, tenant, caller, flow, ref)
	case core.FlowPaused:
		return f.pause(ctx, tenant, flow, ref)
	}
	return SetStateResult{}, core.Errorf(core.CodeUsage, "--state %q: want active or paused", state)
}

func (f *Flows) activate(ctx context.Context, tenant core.TenantID, caller, flow, ref string) (SetStateResult, error) {
	v, err := f.svc.Flows.GetVersion(ctx, tenant, flow, ref)
	if err != nil {
		return SetStateResult{}, err //nolint:wrapcheck // port error passes through
	}
	if v.State == core.FlowActive {
		return SetStateResult{Version: v}, f.svc.TrigSync.Sync(ctx, tenant, v) //nolint:wrapcheck // port error passes through
	}
	ck, err := f.Check(ctx, tenant, Source{File: v.Name + ".yaml", Bundle: v.Bundle, Data: v.Source})
	if err != nil {
		return SetStateResult{}, err
	}
	if err := ck.Report.Err(); err != nil {
		return SetStateResult{}, err
	}
	if err := f.svc.Grants.CheckFlow(ctx, core.GrantCheck{Tenant: tenant, Caller: caller, RunAs: ck.Flow.RunAs, Capabilities: ck.Capabilities}); err != nil {
		return SetStateResult{}, err //nolint:wrapcheck // *core.Error
	}
	if err := f.svc.Gate.Allow(ctx, tenant, v); err != nil {
		return SetStateResult{}, err //nolint:wrapcheck // *core.Error
	}
	nv, err := f.svc.Flows.SetState(ctx, tenant, flow, v.Hash, core.FlowActive, f.svc.Clock.Now())
	if err != nil {
		return SetStateResult{}, err //nolint:wrapcheck // port error passes through
	}
	if err := f.svc.TrigSync.Sync(ctx, tenant, nv); err != nil {
		return SetStateResult{Version: nv, Changed: true}, err //nolint:wrapcheck // port error passes through
	}
	return SetStateResult{Version: nv, Changed: true}, nil
}

func (f *Flows) pause(ctx context.Context, tenant core.TenantID, flow, ref string) (SetStateResult, error) {
	var v core.FlowVersion
	if ref != "" {
		got, err := f.svc.Flows.GetVersion(ctx, tenant, flow, ref)
		if err != nil {
			return SetStateResult{}, err //nolint:wrapcheck // port error passes through
		}
		v = got
	} else {
		vs, err := f.svc.Flows.ListVersions(ctx, tenant, flow)
		if err != nil {
			return SetStateResult{}, err //nolint:wrapcheck // port error passes through
		}
		for _, c := range vs { // newest first
			if c.State == core.FlowActive || c.State == core.FlowPaused {
				v = c
				break
			}
		}
		if v.Hash == "" {
			return SetStateResult{}, core.Errorf(core.CodeFlowNotActive, "flow %q has no active version to pause", flow).
				WithSuggestion("flo flow set " + flow + " --state active")
		}
	}
	nv, err := f.svc.Flows.SetState(ctx, tenant, flow, v.Hash, core.FlowPaused, f.svc.Clock.Now())
	if err != nil {
		return SetStateResult{}, err //nolint:wrapcheck // port error passes through
	}
	if err := f.svc.TrigSync.Unsync(ctx, tenant, flow); err != nil {
		return SetStateResult{Version: nv, Changed: nv.State != v.State}, err //nolint:wrapcheck // port error passes through
	}
	return SetStateResult{Version: nv, Changed: v.State != core.FlowPaused}, nil
}
