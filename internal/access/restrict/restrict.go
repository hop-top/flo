// Package restrict says what a flow of a service tenant may hold: actions of
// the one installed platform pack, each a declared HTTP node that is safe to
// repeat, and nothing that runs a process, code or an agent, asks a person,
// or calls an address the operator did not configure for that pack. The
// engine applies it when a flow is validated, when a run is planned and at
// every dispatch.
package restrict

import (
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"

	"hop.top/flo/internal/core"
	"hop.top/flo/spec"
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
}

// Resolve finds the node a step uses: its spec, the layer that served it and,
// for a pack, the pack.
type Resolve func(ref string) (s *node.Spec, layer, pack string, err error)

// MaxSteps is the most steps a flow of a service tenant unrolls to.
const MaxSteps = 200

// Document lists what must be refused before a flow is expanded or validated,
// because doing either would already act on it: an include, which reads a
// file of the server, and repeats that unroll without bound.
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
	set, err := specrun.Decode(f)
	if err != nil {
		add("", "", err.Error())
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
					add(s.ID, "uses", err.Error())
				} else if err := p.Node(n, layer, pack); err != nil {
					add(s.ID, "uses", message(err))
				}
			}
		}
	}
	walk(steps)
	return out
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
