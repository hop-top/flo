// Package restrict says what a flow of a service tenant may hold: actions of
// the one installed platform pack, each a declared HTTP node that is safe to
// repeat, and nothing that runs a process, code or an agent, asks a person,
// or calls an address the operator did not configure for that pack. The
// engine applies it when a flow is validated, when a run is planned and at
// every dispatch.
package restrict

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"hop.top/flo/internal/core"
	"hop.top/flo/spec"
	"hop.top/flo/spec/cel"
	"hop.top/flo/spec/node"
	specrun "hop.top/flo/spec/run"
)

// Policy is the restriction of one service tenant.
type Policy struct {
	// Pack is the installed pack whose HTTP nodes are the platform actions.
	Pack string
	// Profile is the only profile a flow may run as.
	Profile string
}

// Violation is one thing a flow may not hold.
type Violation struct {
	Step    string
	Field   string
	Message string
	// Code is the error code, flow_restricted when empty.
	Code core.Code
	// Invalid marks a part that could not be read: the flow is invalid
	// rather than refused.
	Invalid bool
}

// Resolve finds the node a step uses: its spec, the layer that served it and,
// for a pack, the pack.
type Resolve func(ref string) (s *node.Spec, layer, pack string, err error)

// Limits of a service tenant.
const (
	// MaxSteps is the most steps a flow unrolls to, and the most step and
	// element records one run makes.
	MaxSteps = 200
	// MaxItems is the most elements of one for_each.
	MaxItems = 100
	// MaxAttempts is the most attempts of a step, the first included.
	MaxAttempts = 10
	// MaxBackoff is the longest wait before a retry, one the platform asked
	// for included.
	MaxBackoff = time.Hour
	// MaxStepTimeout is the longest one attempt may run.
	MaxStepTimeout = 2 * time.Minute
	// MaxExprCost is the CEL cost one rendering may spend.
	MaxExprCost = 1_000_000
	// MaxValueBytes is the largest value an expression builds or returns.
	MaxValueBytes = 4 << 20
	// MaxRunBytes is what one run may hold: step inputs, outputs, raw
	// responses, element items, returns, state writes and the state snapshot.
	MaxRunBytes = 32 << 20
	// MaxReturns and MaxStateKeys are how many returns and state keys one
	// version declares.
	MaxReturns   = 50
	MaxStateKeys = 50
	// MaxResultBytes is what the returns of one run may hold together.
	MaxResultBytes = 4 << 20
	// MaxFlowStateKeys and MaxFlowStateBytes bound what is stored as the
	// state of one flow, over all its runs and versions.
	MaxFlowStateKeys  = 100
	MaxFlowStateBytes = 4 << 20
	// MaxDocumentBytes is the largest flow document.
	MaxDocumentBytes = 256 << 10
	// MaxParallel is how many attempts of one run are in flight.
	MaxParallel = 4
	// MaxFlows is how many flows a tenant holds, MaxVersions how many
	// versions of each.
	MaxFlows    = 100
	MaxVersions = 20
	// MaxFires is how many trigger fires a tenant keeps, and MaxEngineLog the
	// size its trigger event log is kept under.
	MaxFires     = 1000
	MaxEngineLog = 4 << 20
)

// Limits are the run limits of a service tenant.
func (p Policy) Limits() core.RunLimits {
	return core.RunLimits{
		Expr:        cel.Limits{Cost: MaxExprCost, ValueBytes: MaxValueBytes, AllowList: true},
		MaxAttempts: MaxAttempts, MaxBackoff: MaxBackoff, MaxStepTimeout: MaxStepTimeout,
		MaxItems: MaxItems, MaxRecords: MaxSteps, MaxRunBytes: MaxRunBytes,
		MaxStateKeys: MaxFlowStateKeys, MaxStateBytes: MaxFlowStateBytes,
		MaxResultBytes: MaxResultBytes,
		MaxParallel:    MaxParallel, YieldRetries: true,
	}
}

// Document lists what must be refused before a flow is expanded, validated or
// any of its expressions type-checked, because doing so would already act on
// it: an include, which reads a file of the server, repeats that unroll
// without bound, and expressions outside the allow-list.
func (p Policy) Document(f *spec.Flow) []Violation {
	var out []Violation
	var count func([]spec.Step) int
	count = func(ss []spec.Step) int {
		n := 0
		for i := range ss {
			s := &ss[i]
			if s.Include != "" {
				out = append(out, Violation{Step: s.ID, Field: "include", Message: "include reads a file of the server"})
			}
			inner := count(s.Steps)
			switch {
			case s.Repeat > MaxSteps:
				n = MaxSteps + 1
			case s.Repeat > 0:
				n += s.Repeat * inner
			default:
				n += 1 + inner
			}
			n = min(n, MaxSteps+1) // saturate, so no product overflows
		}
		return n
	}
	if count(f.Steps) > MaxSteps {
		out = append(out, Violation{Field: "repeat", Message: fmt.Sprintf("the flow unrolls to more than %d steps", MaxSteps)})
	}
	if len(out) > 0 {
		return out
	}
	if out = p.counts(f, f.Steps); len(out) > 0 {
		return out
	}
	return p.forms(f, f.Steps)
}

// forms are the expressions the allow-list refuses.
func (p Policy) forms(f *spec.Flow, steps []spec.Step) []Violation {
	err := cel.CheckForms(f, steps, p.Limits().Expr)
	if err == nil {
		return nil
	}
	var found cel.Errors
	if !errors.As(err, &found) {
		return []Violation{{Message: err.Error(), Invalid: true}}
	}
	out := make([]Violation, 0, len(found))
	for _, e := range found {
		v := Violation{Step: e.Step, Field: e.Field, Message: e.Msg}
		if e.Code == cel.CodeForm {
			v.Code = core.CodeExpressionForm
		} else {
			v.Invalid = true
		}
		out = append(out, v)
	}
	return out
}

// counts bounds the returns and state keys of a flow.
func (p Policy) counts(f *spec.Flow, steps []spec.Step) []Violation {
	var out []Violation
	if len(f.Returns) > MaxReturns {
		out = append(out, Violation{Field: "returns", Message: fmt.Sprintf("at most %d returns", MaxReturns)})
	}
	keys := map[string]bool{}
	for k := range f.State {
		keys[k] = true
	}
	var walk func([]spec.Step)
	walk = func(ss []spec.Step) {
		for i := range ss {
			if m, ok := ss[i].Outputs["state"].(map[string]any); ok {
				for k := range m {
					keys[k] = true
				}
			}
			walk(ss[i].Steps)
		}
	}
	walk(steps)
	if len(keys) > MaxStateKeys {
		out = append(out, Violation{Field: "state", Message: fmt.Sprintf("at most %d state keys", MaxStateKeys)})
	}
	return out
}

// Node refuses a resolved node that is not a platform action. The error is
// flow_restricted.
func (p Policy) Node(s *node.Spec, layer, pack string) error {
	refuse := func(why string) error {
		return core.Errorf(core.CodeFlowRestricted, "node %s %s", s.Node, why)
	}
	switch {
	case p.Pack == "":
		return core.New(core.CodeFlowRestricted, "no platform pack is configured")
	case layer != string(core.LayerPack) || pack != p.Pack:
		return refuse("is not an action of the platform pack " + p.Pack)
	case s.Kind != node.KindHTTP:
		return refuse("is a " + string(s.Kind) + " node; platform actions are HTTP nodes")
	case s.SideEffect == node.SideEffectIrreversible || s.EffectiveApproval() != node.ApprovalNone || s.Trust != nil:
		return refuse("needs an approval, which a service tenant has nobody to give")
	case !s.EffectiveIdempotent() && s.IdempotencyKey == "":
		return refuse("is not safe to repeat: it declares neither idempotent nor idempotency_key")
	}
	return nil
}

// Flow lists everything in the flow a service tenant may not run. steps are
// the flow's steps, expanded; resolve finds their nodes. A node that does not
// resolve is a violation: what cannot be read is not allowed.
func (p Policy) Flow(f *spec.Flow, steps []spec.Step, resolve Resolve) []Violation {
	var out []Violation
	add := func(step, field, msg string) { out = append(out, Violation{Step: step, Field: field, Message: msg}) }
	if f.RunAs != "" && f.RunAs != p.Profile {
		add("", "run_as", "a flow of a service tenant runs as "+p.Profile)
	}
	unread := func(step, field, msg string) {
		out = append(out, Violation{Step: step, Field: field, Message: msg, Invalid: true})
	}
	set, err := specrun.Decode(f)
	if err != nil {
		unread("", "", err.Error())
	} else {
		for _, t := range set.Triggers {
			switch t.Kind {
			case specrun.TriggerManual, specrun.TriggerSchedule, specrun.TriggerEvent:
			default:
				add("", "on", string(t.Kind)+" triggers are not offered to service tenants")
			}
		}
	}
	var walk func([]spec.Step)
	walk = func(ss []spec.Step) {
		for i := range ss {
			s := &ss[i]
			walk(s.Steps)
			if s.RunAs != "" && s.RunAs != p.Profile {
				add(s.ID, "run_as", "a flow of a service tenant runs as "+p.Profile)
			}
			if s.Check != nil {
				add(s.ID, "check", "check calls an address named by the flow")
			}
			if set, err := specrun.DecodeStep(s); err == nil { // else invalid_flow says so
				if r := set.Retry; r != nil && r.MaxAttempts > MaxAttempts {
					add(s.ID, "retry.max_attempts", fmt.Sprintf("at most %d attempts", MaxAttempts))
				}
				if r := set.Retry; r != nil && r.Backoff > MaxBackoff {
					add(s.ID, "retry.backoff", fmt.Sprintf("a backoff is at most %s", MaxBackoff))
				}
				if set.Timeout > MaxStepTimeout {
					add(s.ID, "timeout", fmt.Sprintf("a step runs at most %s", MaxStepTimeout))
				}
			}
			switch {
			case s.Exec != nil:
				add(s.ID, "exec", "exec steps run a process")
			case s.Human != nil:
				add(s.ID, "human", "human steps have nobody to answer them")
			case s.Agent != "" || s.Kind == spec.KindAgent:
				add(s.ID, "agent", "agent steps are not offered to service tenants")
			case !s.IsNode():
				add(s.ID, "uses", "a step of a service tenant uses a platform action")
			default:
				n, layer, pack, err := resolve(s.Uses)
				if err != nil {
					unread(s.ID, "uses", err.Error())
				} else if err := p.Node(n, layer, pack); err != nil {
					add(s.ID, "uses", message(err))
				}
			}
		}
	}
	walk(steps)
	// The expanded steps: what unrolling wrote is held to the same rules.
	expanded := *f
	expanded.Steps = steps
	out = append(out, p.counts(&expanded, steps)...)
	return append(out, p.forms(&expanded, steps)...)
}

func message(err error) string {
	if f := core.FailureOf(err); f != nil {
		return f.Message
	}
	return ""
}

// Origins are the origins (scheme://host:port) of the pack's configured
// settings that are absolute http(s) URLs: the addresses its actions may
// call. cfg is the pack's section of the `config` namespace.
func Origins(cfg any) []string {
	m, _ := cfg.(map[string]any)
	var out []string
	for _, v := range m {
		s, ok := v.(string)
		if !ok {
			continue
		}
		u, err := url.Parse(s)
		if err != nil {
			continue
		}
		if o := Origin(u); o != "" && !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	slices.Sort(out)
	return out
}

// Origin is the normalised origin of u, empty when u is not an absolute
// http(s) URL or carries user information.
func Origin(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	switch {
	case u.User != nil || u.Hostname() == "":
		return ""
	case scheme == "http" && port == "":
		port = "80"
	case scheme == "https" && port == "":
		port = "443"
	case scheme != "http" && scheme != "https":
		return ""
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}
