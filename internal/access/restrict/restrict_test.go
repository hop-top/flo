package restrict_test

import (
	"testing"

	"hop.top/flo/internal/access/restrict"
	"hop.top/flo/internal/core"
	"hop.top/flo/spec/node"
)

// Each thing that would need an answer, or cannot be repeated, refuses an
// action on its own.
func TestNodeRefusals(t *testing.T) {
	p := restrict.Policy{Pack: "platform", Profile: "flo"}
	yes := true
	ok := node.Spec{Node: "platform/a@1", Kind: node.KindHTTP, SideEffect: node.SideEffectRead, Idempotent: &yes}
	if err := p.Node(&ok, string(core.LayerPack), "platform"); err != nil {
		t.Fatalf("a read action: %v", err)
	}
	for name, change := range map[string]func(*node.Spec){
		"irreversible":       func(s *node.Spec) { s.SideEffect = node.SideEffectIrreversible; s.Approval = node.ApprovalNone },
		"approval required":  func(s *node.Spec) { s.Approval = node.ApprovalRequired },
		"trust gated":        func(s *node.Spec) { s.Trust = &node.TrustRef{} },
		"a command":          func(s *node.Spec) { s.Kind = node.KindCommand },
		"not safe to repeat": func(s *node.Spec) { no := false; s.Idempotent = &no; s.SideEffect = node.SideEffectWriteShared },
	} {
		s := ok
		change(&s)
		if err := p.Node(&s, string(core.LayerPack), "platform"); !core.IsCode(err, core.CodeFlowRestricted) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
