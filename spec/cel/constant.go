package cel

import (
	"context"
	"errors"

	"hop.top/flo/spec"
)

// CheckConstants evaluates every expression of an already valid flow that
// reads nothing, so one that passes a limit on its own is refused before it
// is stored or run. Other failures are left to the run.
func CheckConstants(ctx context.Context, f *spec.Flow, group string, opts ...Option) error {
	env, err := EnvForFlow(f, opts...)
	if err != nil {
		return err
	}
	var (
		out Errors
		m   meter
	)
	check := func(step, field string, xs []*Expr) {
		for _, x := range xs {
			if len(x.refs.Namespaces) > 0 || len(out) > 0 {
				continue
			}
			_, err := x.eval(ctx, Activation{}, &m)
			var ce *Error
			if errors.As(err, &ce) && ce.Code == CodeLimit {
				c := *ce
				c.Step, c.Field = step, field
				out = append(out, &c)
			}
		}
	}
	template := func(step, field, src string) {
		if t, errs := env.compileTemplate(src); len(errs) == 0 {
			check(step, field, t.Exprs())
		}
	}
	var walk func([]spec.Step)
	walk = func(steps []spec.Step) {
		for i := range steps {
			s := &steps[i]
			for _, field := range spec.StepFields(s) {
				if field.Path == "when" || field.Path == "until" {
					if c, errs := env.compileCondition(field.Value); len(errs) == 0 && c.expr != nil {
						check(s.ID, field.Path, []*Expr{c.expr})
					}
					continue
				}
				template(s.ID, field.Path, field.Value)
			}
			walk(s.Steps)
		}
	}
	walk(f.Steps)
	for k, src := range f.Returns {
		template("", "returns."+k, src)
	}
	if group != "" {
		template("", "concurrency.group", group)
	}
	return out.orNil()
}
