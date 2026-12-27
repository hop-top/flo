package cel

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	celgo "cel.dev/cel-go/cel"
	celast "cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/operators"

	"hop.top/flo/spec"
)

// An environment with Limits.AllowList takes the listed forms only:
//
//   - literals of scalars;
//   - reading a variable, a field of a namespace or of a value, or an index
//     by a constant: of trigger, vars, in, steps, results, state, config and
//     run, and of item, index and result;
//   - has();
//   - !, &&, ||, the conditional, the orderings;
//   - ==, != where one side is a scalar, the other a scalar, a value read or
//     a literal list;
//   - in, where the right side is a literal list of scalar literals;
//   - arithmetic on numbers;
//   - startsWith, endsWith and contains with a literal argument;
//   - int, uint, double, string, bool.
//
// A scalar is what the text shows to be one: a literal, the result of a
// comparison, an operator or a conversion. No macro but has() exists, no
// function or operator builds a list, a map or a longer string, and no
// function of the extension libraries is declared. Text is joined by the
// template only.
//
// So an expression of N parts does at most N operations, each at most linear
// in the size of the values it reads; MaxExprNodes and MaxExprBytes bound N.
const (
	// MaxExprBytes is the longest expression of an allow-list environment.
	MaxExprBytes = 1024
	// MaxExprNodes is the most parts (literals, names, fields, operators,
	// calls) of one such expression.
	MaxExprNodes = 100
	// MaxExpressions is the most expressions of one flow.
	MaxExpressions = 500
)

// CodeForm: an expression uses a form the allow-list does not hold, or is
// larger than it allows.
const CodeForm = "expression_form"

// shape is what the text of an expression shows of its value.
type shape struct {
	scalar  bool // a scalar, whatever is read
	numeric bool // a number, or the evaluation fails
	text    bool // a string, bytes, boolean or null
	list    bool // a list literal
	read    bool // a value read as it is: a name, fields and constant indexes
}

// namespaceNames are read by field only.
var namespaceNames = map[string]bool{
	"trigger": true, "vars": true, inAlias: true, "steps": true,
	"results": true, "state": true, "config": true, "run": true,
}

// valueNames are read as they are too.
var valueNames = map[string]bool{"item": true, "index": true, "result": true}

type formWalk struct {
	env   *Env
	nodes int
}

type formError struct {
	id  int64
	msg string
}

func (e formError) Error() string { return e.msg }

func refused(x celast.Expr, format string, args ...any) error {
	return formError{id: x.ID(), msg: fmt.Sprintf(format, args...)}
}

// checkForms walks a parsed expression. The error is a formError.
func (e *Env) checkForms(x celast.Expr) (shape, error) {
	w := &formWalk{env: e}
	return w.value(x)
}

// value is walk for a place that takes no list literal.
func (w *formWalk) value(x celast.Expr) (shape, error) {
	s, err := w.walk(x)
	if err == nil && s.list {
		err = refused(x, "a list literal is allowed only beside == , != and in")
	}
	return s, err
}

func (w *formWalk) count(x celast.Expr) error {
	if w.nodes++; w.nodes > MaxExprNodes {
		return refused(x, "the expression has more than %d parts (nodes)", MaxExprNodes)
	}
	return nil
}

func (w *formWalk) walk(x celast.Expr) (shape, error) {
	if err := w.count(x); err != nil {
		return shape{}, err
	}
	switch x.Kind() {
	case celast.LiteralKind:
		return literalShape(x), nil
	case celast.IdentKind:
		return w.ident(x)
	case celast.SelectKind:
		sel := x.AsSelect()
		if err := w.operand(sel.Operand()); err != nil {
			return shape{}, err
		}
		if sel.IsTestOnly() {
			return shape{scalar: true, text: true}, nil
		}
		return shape{read: true}, nil
	case celast.ListKind:
		for _, el := range x.AsList().Elements() {
			if err := w.count(el); err != nil {
				return shape{}, err
			}
			if el.Kind() != celast.LiteralKind {
				return shape{}, refused(el, "a list literal holds scalar literals only")
			}
		}
		return shape{list: true}, nil
	case celast.CallKind:
		return w.call(x)
	case celast.MapKind:
		return shape{}, refused(x, "a map literal is not allowed")
	case celast.ComprehensionKind:
		return shape{}, refused(x, "a comprehension is not allowed")
	case celast.StructKind:
		return shape{}, refused(x, "building a message is not allowed")
	}
	return shape{}, refused(x, "the form is not allowed")
}

func literalShape(x celast.Expr) shape {
	switch x.AsLiteral().Value().(type) {
	case int64, uint64, float64:
		return shape{scalar: true, numeric: true}
	}
	return shape{scalar: true, text: true}
}

func (w *formWalk) ident(x celast.Expr) (shape, error) {
	name := x.AsIdent()
	switch {
	case name == "index":
		return shape{scalar: true, numeric: true, read: true}, nil
	case valueNames[name], w.env.vars[name]:
		return shape{read: true}, nil
	case namespaceNames[name]:
		return shape{}, refused(x, "%s is read by field, not as a whole", strings.TrimSuffix(name, "__"))
	case isNamespace(name):
		return shape{}, refused(x, "%s is not read by these flows", name)
	}
	return shape{read: true}, nil // undeclared: the type check says so
}

// operand is what a field or an index is read of.
func (w *formWalk) operand(x celast.Expr) error {
	if x.Kind() == celast.IdentKind && namespaceNames[x.AsIdent()] {
		return w.count(x)
	}
	s, err := w.walk(x)
	if err == nil && !s.read {
		err = refused(x, "a field or an index is read of a value, not of a computed one")
	}
	return err
}

var conversions = map[string]shape{
	"int":    {scalar: true, numeric: true},
	"uint":   {scalar: true, numeric: true},
	"double": {scalar: true, numeric: true},
	"string": {scalar: true, text: true},
	"bool":   {scalar: true, text: true},
}

var boolean = shape{scalar: true, text: true}

func (w *formWalk) call(x celast.Expr) (shape, error) {
	call := x.AsCall()
	name, args := call.FunctionName(), call.Args()
	if call.IsMemberFunction() {
		return w.member(x)
	}
	if name == operators.Index {
		if len(args) != 2 || args[1].Kind() != celast.LiteralKind {
			return shape{}, refused(x, "an index is a constant")
		}
		if err := w.count(args[1]); err != nil {
			return shape{}, err
		}
		return shape{read: true}, w.operand(args[0])
	}
	if _, ok := conversions[name]; !ok && !isOperator(name) {
		return shape{}, refused(x, "the function %s is not allowed", name)
	}
	ss := make([]shape, len(args))
	for i, a := range args {
		var err error
		if ss[i], err = w.walk(a); err != nil {
			return shape{}, err
		}
	}
	lists := func(upTo int) error {
		for i := range min(upTo, len(ss)) {
			if ss[i].list {
				return refused(args[i], "a list literal is allowed only beside == , != and in")
			}
		}
		return nil
	}
	switch name {
	case operators.Equals, operators.NotEquals:
		if !ss[0].scalar && !ss[1].scalar {
			return shape{}, refused(x, "== and != need a scalar on one side: two values read may be lists or maps (compare string(a) with b)")
		}
		return boolean, nil
	case operators.In:
		if !ss[1].list {
			return shape{}, refused(x, "in needs a literal list on its right side")
		}
		return boolean, lists(1)
	}
	if err := lists(len(ss)); err != nil {
		return shape{}, err
	}
	switch name {
	case operators.LogicalNot, operators.LogicalAnd, operators.LogicalOr,
		operators.Less, operators.LessEquals, operators.Greater, operators.GreaterEquals:
		return boolean, nil
	case operators.Conditional:
		a, b := ss[1], ss[2]
		return shape{scalar: a.scalar && b.scalar, numeric: a.numeric && b.numeric, text: a.text && b.text}, nil
	case operators.Negate, operators.Subtract, operators.Multiply, operators.Divide, operators.Modulo, operators.Add:
		return arithmetic(x, name, ss)
	}
	s, ok := conversions[name]
	if !ok || len(args) != 1 {
		return shape{}, refused(x, "the function %s is not allowed", name)
	}
	return s, nil
}

func isOperator(name string) bool {
	switch name {
	case operators.Equals, operators.NotEquals, operators.In, operators.Index,
		operators.LogicalNot, operators.LogicalAnd, operators.LogicalOr, operators.Conditional,
		operators.Less, operators.LessEquals, operators.Greater, operators.GreaterEquals,
		operators.Negate, operators.Subtract, operators.Multiply, operators.Divide, operators.Modulo, operators.Add:
		return true
	}
	return false
}

// arithmetic takes numbers. + also joins strings and lists, so one of its
// sides must be a number by its text: the other then is one or the
// evaluation fails.
func arithmetic(x celast.Expr, name string, ss []shape) (shape, error) {
	number := false
	for _, s := range ss {
		if s.text {
			return shape{}, refused(x, "arithmetic is on numbers; a template joins text")
		}
		number = number || s.numeric
	}
	if name == operators.Add && !number {
		return shape{}, refused(x, "arithmetic with + needs a number on one side (double(a) + double(b)); a template joins text")
	}
	return shape{scalar: true, numeric: true}, nil
}

func (w *formWalk) member(x celast.Expr) (shape, error) {
	call := x.AsCall()
	name, args, target := call.FunctionName(), call.Args(), call.Target()
	switch name {
	case "startsWith", "endsWith", "contains":
	default:
		if target.Kind() == celast.IdentKind && !w.env.declares(target.AsIdent()) {
			name = target.AsIdent() + "." + name
		}
		return shape{}, refused(x, "the function %s is not allowed", name)
	}
	if _, err := w.value(target); err != nil {
		return shape{}, err
	}
	if len(args) != 1 || args[0].Kind() != celast.LiteralKind {
		return shape{}, refused(x, "%s takes a literal argument", name)
	}
	if _, ok := args[0].AsLiteral().Value().(string); !ok {
		return shape{}, refused(x, "%s takes a literal string argument", name)
	}
	return boolean, w.count(args[0])
}

// restrictedEnv are the options of an allow-list environment: no extension
// library and no macro but has(), so what is not allowed stays a call the
// walk names.
func restrictedEnv() []celgo.EnvOption {
	return []celgo.EnvOption{celgo.ClearMacros(), celgo.Macros(celgo.HasMacro)}
}

// CheckForms compiles every expression of a spec-valid flow under the
// allow-list, from the text alone and before anything else is done with it:
// every templatable field of every step, returns, the concurrency group and
// the when and source of each trigger. steps are the flow's own or its
// expanded ones. for_each reads a list and nothing else.
//
// Errors with code CodeForm are refusals; others are expressions that do not
// compile.
func CheckForms(f *spec.Flow, steps []spec.Step, l Limits) error {
	l.AllowList = true
	env, err := EnvForFlow(f, WithLimits(l))
	if err != nil {
		return err
	}
	triggers, err := newTriggerEnvOf(l)
	if err != nil {
		return err
	}
	c := &formCheck{env: env}
	c.steps(steps)
	for _, k := range sortedNames(f.Returns) {
		c.template(env, nil, "returns."+k, f.Returns[k])
	}
	if group, ok := f.Concurrency["group"].(string); ok {
		c.template(env, nil, "concurrency.group", group)
	}
	for i, entry := range f.On {
		for _, kind := range sortedNames(entry) {
			conf, ok := entry[kind].(map[string]any)
			if !ok {
				continue
			}
			field := fmt.Sprintf("on[%d].%s.", i, kind)
			if text, ok := conf["when"].(string); ok {
				c.condition(triggers, nil, field+"when", text)
			}
			if text, ok := conf["source"].(string); ok {
				c.template(triggers, nil, field+"source", text)
			}
		}
	}
	return c.errs.orNil()
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

type formCheck struct {
	env   *Env
	count int
	errs  Errors
}

// full stops the check: enough is wrong.
func (c *formCheck) full() bool { return len(c.errs) >= 20 || c.count > MaxExpressions }

func (c *formCheck) report(s *spec.Step, field string, errs ...*Error) {
	for _, e := range errs {
		cp := *e
		if s != nil && cp.Step == "" {
			cp.Step = s.ID
		}
		if cp.Field == "" {
			cp.Field = field
		}
		c.errs = append(c.errs, &cp)
	}
}

// spend counts n more expressions.
func (c *formCheck) spend(s *spec.Step, field string, n int) bool {
	if c.full() {
		return false
	}
	if c.count += n; c.count > MaxExpressions {
		c.report(s, field, &Error{Code: CodeForm, Msg: fmt.Sprintf("the flow has more than %d expressions", MaxExpressions)})
		return false
	}
	return true
}

func (c *formCheck) condition(env *Env, s *spec.Step, field, src string) {
	if !c.spend(s, field, 1) {
		return
	}
	_, errs := env.compileCondition(src)
	c.report(s, field, errs...)
}

func (c *formCheck) template(env *Env, s *spec.Step, field, src string) {
	if c.full() || !strings.Contains(src, "{{") {
		return
	}
	parts, serr := scanTemplate(src)
	if serr != nil {
		c.report(s, field, serr)
		return
	}
	n := 0
	for _, p := range parts {
		if p.isExpr {
			n++
		}
	}
	if !c.spend(s, field, n) {
		return
	}
	t, errs := env.compileTemplate(src)
	c.report(s, field, errs...)
	if t == nil {
		return
	}
	if field == "for_each" {
		if x := t.Single(); x == nil || !x.read {
			c.report(s, field, &Error{Code: CodeForm, Msg: "for_each reads a list and nothing else"})
		}
	}
}

func (c *formCheck) steps(steps []spec.Step) {
	for i := range steps {
		if c.full() {
			return
		}
		s := &steps[i]
		for _, field := range spec.StepFields(s) {
			if field.Path == "when" || field.Path == "until" {
				c.condition(c.env, s, field.Path, field.Value)
				continue
			}
			c.template(c.env, s, field.Path, field.Value)
		}
		c.steps(s.Steps)
	}
}

// FormRefused reports whether err holds a refusal of the allow-list.
func FormRefused(err error) bool {
	var es Errors
	if !errors.As(err, &es) {
		return false
	}
	return slices.ContainsFunc(es, func(e *Error) bool { return e.Code == CodeForm })
}
