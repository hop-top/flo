package node

import "strings"

// Expression is one place of a node spec the engine evaluates.
type Expression struct {
	// Field is where it lives, such as request.json.id or outputs.map.
	Field string
	// Text is a template, or, when Bare, one expression without {{ }}.
	Text string
	Bare bool
}

// Expressions lists everything of the spec that is evaluated when the node
// runs: the templates of its fields with a placeholder, and outputs.map and
// outputs.fail_when, which may be written without one.
func (s *Spec) Expressions() []Expression {
	fields := s.allFields()
	walkStrings("outputs.dry_run", s.Outputs.DryRun, &fields)
	var out []Expression
	for _, f := range fields {
		bare := (f.path == "outputs.map" || f.path == "outputs.fail_when") && f.val != "" && !strings.Contains(f.val, "{{")
		if bare || strings.Contains(f.val, "{{") {
			out = append(out, Expression{Field: f.path, Text: f.val, Bare: bare})
		}
	}
	return out
}
