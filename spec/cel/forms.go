package cel

import (
	"fmt"
	"slices"
	"strings"

	celgo "cel.dev/cel-go/cel"
	celast "cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/operators"

	"hop.top/flo/spec"
)

// CheckForms holds a flow to a short list of expression forms, for a process
// that runs one flow for many tenants over data from outside:
//
//   - literals of scalars;
//   - reading a variable, a field, or an index by a constant;
//   - has();
//   - ==, !=, <, <=, >, >=, !, &&, ||, the conditional;
//   - -, *, /, % on numbers, and + where one side is a number or a text by
//     its expression (it joins texts);
//   - size();
//   - startsWith, endsWith and contains with a literal argument;
//   - in, where the right side is a list of literals;
//   - int, uint, double, string, bool.
//
// Anything else is refused. No macro but has() and no function builds a list,
// walks one or searches a text by a text, so the work of an expression is
// bounded by its own length and the sizes of what it reads. It guards against an
// author's mistakes; it is not a wall against one who works around it.
//
// The check reads the parsed text only; a flow is validated besides.

// CodeForm: an expression uses a form that is not listed.
const CodeForm = "expression_form"

// kind is what the text of an expression shows of its value.
type kind struct{ number, text bool }

type formWalk struct{}

type formError struct {
	id  int64
	msg string
}

func (e formError) Error() string { return e.msg }

func refused(x celast.Expr, format string, args ...any) error {
	return formError{id: x.ID(), msg: fmt.Sprintf(format, args...)}
}

// value checks an expression in a place that takes no list literal.
func (w formWalk) value(x celast.Expr) (kind, error) {
	switch x.Kind() {
	case celast.LiteralKind:
		switch x.AsLiteral().Value().(type) {
		case int64, uint64, float64:
			return kind{number: true}, nil
		case string:
			return kind{text: true}, nil
		}
		return kind{}, nil
	case celast.IdentKind:
		return kind{}, nil
	case celast.SelectKind:
		_, err := w.value(x.AsSelect().Operand())
		return kind{}, err
	case celast.CallKind:
		return w.call(x)
	case celast.ListKind:
		return kind{}, refused(x, "a list literal stands only on the right of in")
	case celast.MapKind:
		return kind{}, refused(x, "a map literal is not allowed")
	}
	return kind{}, refused(x, "the form is not allowed")
}

func (w formWalk) values(xs []celast.Expr) ([]kind, error) {
	out := make([]kind, len(xs))
	for i, x := range xs {
		k, err := w.value(x)
		if err != nil {
			return nil, err
		}
		out[i] = k
	}
	return out, nil
}

var simpleConversions = map[string]kind{
	"int": {number: true}, "uint": {number: true}, "double": {number: true},
	"string": {text: true}, "bool": {},
}

func (w formWalk) call(x celast.Expr) (kind, error) {
	call := x.AsCall()
	name, args := call.FunctionName(), call.Args()
	if call.IsMemberFunction() {
		return w.member(x)
	}
	switch name {
	case operators.Index:
		if len(args) != 2 || args[1].Kind() != celast.LiteralKind {
			return kind{}, refused(x, "an index is a constant")
		}
		_, err := w.value(args[0])
		return kind{}, err
	case operators.In:
		if _, err := w.value(args[0]); err != nil {
			return kind{}, err
		}
		if args[1].Kind() != celast.ListKind {
			return kind{}, refused(x, "in takes a list of literals on its right, not data")
		}
		for _, el := range args[1].AsList().Elements() {
			if el.Kind() != celast.LiteralKind {
				return kind{}, refused(el, "in takes a list of literals on its right, not data")
			}
		}
		return kind{}, nil
	}
	ks, err := w.values(args)
	if err != nil {
		return kind{}, err
	}
	switch name {
	case operators.Equals, operators.NotEquals, operators.LogicalNot, operators.LogicalAnd, operators.LogicalOr,
		operators.Less, operators.LessEquals, operators.Greater, operators.GreaterEquals:
		return kind{}, nil
	case operators.Conditional:
		return kind{number: ks[1].number && ks[2].number, text: ks[1].text && ks[2].text}, nil
	case operators.Negate, operators.Subtract, operators.Multiply, operators.Divide, operators.Modulo:
		if slices.ContainsFunc(ks, func(k kind) bool { return k.text }) {
			return kind{}, refused(x, "arithmetic is on numbers")
		}
		return kind{number: true}, nil
	case operators.Add:
		// + also joins lists: one side must show it is none.
		switch {
		case ks[0].number && ks[1].text, ks[0].text && ks[1].number:
			return kind{}, refused(x, "+ adds numbers or joins texts, not one of each")
		case ks[0].number || ks[1].number:
			return kind{number: true}, nil
		case ks[0].text || ks[1].text:
			return kind{text: true}, nil
		}
		return kind{}, refused(x, "+ needs a side that is a number or a text by its expression: write string(a) + string(b)")
	case "size":
		if len(args) == 1 {
			return kind{number: true}, nil
		}
	}
	if k, ok := simpleConversions[name]; ok && len(args) == 1 {
		return k, nil
	}
	return kind{}, refused(x, "the function %s is not allowed", name)
}

func (w formWalk) member(x celast.Expr) (kind, error) {
	call := x.AsCall()
	name, args, target := call.FunctionName(), call.Args(), call.Target()
	switch name {
	case "size":
		if len(args) == 0 {
			_, err := w.value(target)
			return kind{number: true}, err
		}
	case "startsWith", "endsWith", "contains":
		if _, err := w.value(target); err != nil {
			return kind{}, err
		}
		if len(args) == 1 && args[0].Kind() == celast.LiteralKind {
			if _, ok := args[0].AsLiteral().Value().(string); ok {
				return kind{}, nil
			}
		}
		return kind{}, refused(x, "%s takes a literal text", name)
	}
	return kind{}, refused(x, "the function %s is not allowed", name)
}

// CheckForms checks every expression of a flow against the listed forms:
// every templatable field of every step, returns, the concurrency group and
// the when and source of each trigger. steps are the flow's own or its
// expanded ones. A refusal is an Error with CodeForm, naming the step, the
// field and the expression.
func CheckForms(f *spec.Flow, steps []spec.Step) error {
	c, err := newFormCheck()
	if err != nil {
		return err
	}
	for _, id := range collectStepIDs(steps, nil) {
		c.known[id] = true
	}
	c.steps(steps)
	names := make([]string, 0, len(f.Returns))
	for k := range f.Returns {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		c.template("", "returns."+k, f.Returns[k])
	}
	if group, ok := f.Concurrency["group"].(string); ok {
		c.template("", "concurrency.group", group)
	}
	for i, entry := range f.On {
		for on, raw := range entry {
			conf, _ := raw.(map[string]any)
			field := fmt.Sprintf("on[%d].%s.", i, on)
			if text, ok := conf["when"].(string); ok {
				c.condition("", field+"when", text)
			}
			if text, ok := conf["source"].(string); ok {
				c.template("", field+"source", text)
			}
		}
	}
	return c.errs.orNil()
}

// CheckExpressionForms holds one template, or with bare one expression
// written without {{ }}, to the listed forms. field names it in the error.
func CheckExpressionForms(field, text string, bare bool) error {
	c, err := newFormCheck()
	if err != nil {
		return err
	}
	if bare {
		c.expression("", field, text)
	} else {
		c.template("", field, text)
	}
	return c.errs.orNil()
}

func newFormCheck() (*formCheck, error) {
	// No macro but has(), so what a macro would expand stays a call that
	// the walk names.
	parser, err := celgo.NewEnv(celgo.ClearMacros(), celgo.Macros(celgo.HasMacro))
	if err != nil {
		return nil, fmt.Errorf("cel env: %w", err)
	}
	return &formCheck{parser: parser, known: map[string]bool{}}, nil
}

type formCheck struct {
	parser *celgo.Env
	known  map[string]bool
	errs   Errors
}

// full stops the check: enough is wrong.
func (c *formCheck) full() bool { return len(c.errs) >= 10 }

func (c *formCheck) steps(steps []spec.Step) {
	for i := range steps {
		s := &steps[i]
		for _, field := range spec.StepFields(s) {
			if field.Path == "when" || field.Path == "until" {
				c.condition(s.ID, field.Path, field.Value)
				continue
			}
			c.template(s.ID, field.Path, field.Value)
		}
		c.steps(s.Steps)
	}
}

// condition checks a when or until. The comparison of recipe 0.1 is one.
func (c *formCheck) condition(step, field, src string) {
	if strings.TrimSpace(src) == "" || spec.IsLegacyCondition(src) {
		return
	}
	expr, _, err := conditionExpr(src)
	if err != nil {
		return // validation reports it
	}
	c.expression(step, field, expr)
}

func (c *formCheck) template(step, field, src string) {
	parts, err := scanTemplate(src)
	if err != nil {
		return // validation reports it
	}
	for _, p := range parts {
		if p.isExpr {
			c.expression(step, field, p.expr)
		}
	}
}

func (c *formCheck) expression(step, field, expr string) {
	if c.full() {
		return
	}
	norm, _ := normalizeRefs(expr, c.known)
	parsed, iss := c.parser.Parse(norm)
	if iss != nil && iss.Err() != nil {
		c.errs = append(c.errs, &Error{Code: CodeSyntax, Step: step, Field: field, Msg: fmt.Sprintf("`%.200s` does not parse", strings.TrimSpace(expr))})
		return
	}
	_, werr := formWalk{}.value(parsed.NativeRep().Expr())
	if werr != nil {
		c.errs = append(c.errs, &Error{
			Code: CodeForm, Step: step, Field: field,
			Msg: fmt.Sprintf("expression `%.200s`: %s", strings.TrimSpace(expr), strings.ReplaceAll(werr.Error(), inAlias, "in")),
		})
	}
}
