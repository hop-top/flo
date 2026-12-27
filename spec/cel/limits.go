package cel

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	celgo "cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/functions"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"
	"cel.dev/cel-go/interpreter"
)

// Limits bound an evaluation. Both are applied to each rendering: one
// expression, or every placeholder of one template or value tree together.
type Limits struct {
	// Cost is the most CEL runtime cost units spent.
	Cost uint64
	// ValueBytes is the largest value built or returned, by the size of
	// ValueSize.
	ValueBytes int
	// PriceConversions charges a conversion of a text for its length, for
	// flows that convert what comes from outside.
	PriceConversions bool
}

// DefaultLimits are the limits of an environment that names none.
var DefaultLimits = Limits{Cost: 100_000_000, ValueBytes: 64 << 20}

const (
	// interruptEvery is how many comprehension iterations run between two
	// looks at the context.
	interruptEvery = 100
	// maxRegexProgram bounds a compiled regular expression.
	maxRegexProgram = 10_000
	// maxPrecision bounds a format() precision clause.
	maxPrecision = 100
	// limitPrefix starts the message of a limit the guards enforce.
	limitPrefix = "expression limit: "
)

// Option configures an Env.
type Option func(*options)

type options struct{ limits Limits }

// WithLimits sets the limits of the environment's expressions. A zero field
// keeps the default.
func WithLimits(l Limits) Option {
	return func(o *options) {
		if l.Cost > 0 {
			o.limits.Cost = l.Cost
		}
		if l.ValueBytes > 0 {
			o.limits.ValueBytes = l.ValueBytes
		}
		o.limits.PriceConversions = o.limits.PriceConversions || l.PriceConversions
	}
}

func optionsOf(opts []Option) options {
	o := options{limits: DefaultLimits}
	for _, f := range opts {
		f(&o)
	}
	return o
}

// conversions are the functions that read a whole text.
var conversions = map[string]bool{"int": true, "uint": true, "double": true, "string": true, "bool": true}

// charger prices the calls CEL cannot. A function whose overload is chosen at
// run time (its arguments are dyn, as every namespace of a flow is) costs one
// unit however long they are, so a concatenation of megabytes is nearly free.
// Those calls are charged for the bytes they read and build.
//
// With Limits.PriceConversions a conversion of a text is charged for its
// length too: CEL prices one of a known type as one unit, and parsing reads it
// all.
type charger struct{ conversions bool }

// CallCost implements the cost tracker's estimator; nil keeps CEL's price.
func (c charger) CallCost(function, overload string, args []ref.Val, result ref.Val) *uint64 {
	_, converts := conversions[function]
	charged := c.conversions && converts && len(args) == 1 && byteLen(args[0]) > 0
	if overload != "" && !charged {
		return nil
	}
	n := byteLen(result)
	for _, a := range args {
		n += byteLen(a)
	}
	cost := 1 + n/10
	return &cost
}

func byteLen(v ref.Val) uint64 {
	switch t := v.(type) {
	case types.String:
		return uint64(len(t))
	case types.Bytes:
		return uint64(len(t))
	}
	return 0
}

// ValueSize is the size of a value as the limits count it: the bytes of its
// strings, plus a fixed amount for every value, list and map it holds. A value
// held twice counts twice, as it would when written out. It stops counting
// once over max, so it is cheap on a value that is too large.
func ValueSize(v any, max int) int {
	n := 0
	walkSize(v, max, &n)
	return n
}

const scalarSize = 8

func walkSize(v any, max int, n *int) {
	if *n > max {
		return
	}
	*n += scalarSize
	switch t := v.(type) {
	case ref.Val:
		walkRef(t, max, n)
	case string:
		*n += len(t)
	case []byte:
		*n += len(t)
	case []any:
		for _, e := range t {
			walkSize(e, max, n)
			if *n > max {
				return
			}
		}
	case map[string]any:
		for k, e := range t {
			*n += len(k)
			walkSize(e, max, n)
			if *n > max {
				return
			}
		}
	}
}

func walkRef(v ref.Val, max int, n *int) {
	switch t := v.(type) {
	case types.String:
		*n += len(t)
	case types.Bytes:
		*n += len(t)
	case traits.Mapper:
		for it := t.Iterator(); it.HasNext() == types.True && *n <= max; {
			k := it.Next()
			walkSize(k, max, n)
			walkSize(t.Get(k), max, n)
		}
	case traits.Lister:
		for it := t.Iterator(); it.HasNext() == types.True && *n <= max; {
			walkSize(it.Next(), max, n)
		}
	}
}

// exceed ends the evaluation: nothing in the expression can absorb it.
func exceed(format string, args ...any) {
	panic(interpreter.EvalCancelledError{Message: limitPrefix + fmt.Sprintf(format, args...)})
}

// guard checks the arguments of one function before it runs.
type guard func(args []ref.Val, l Limits)

// guards are the functions whose result can be much larger than their
// arguments, or whose work grows with the product of their sizes: the cost
// of a call is only counted after it ran, which is too late for these.
var guards = map[string]guard{
	"replace": func(args []ref.Val, l Limits) {
		s, ok1 := args[0].(types.String)
		old, ok2 := args[1].(types.String)
		repl, ok3 := args[2].(types.String)
		if !ok1 || !ok2 || !ok3 {
			return
		}
		count := strings.Count(string(s), string(old))
		if len(args) == 4 {
			if n, ok := args[3].(types.Int); ok && n >= 0 && int64(n) < int64(count) {
				count = int(n)
			}
		}
		grow := len(repl) - len(old)
		if grow > 0 && (count > l.ValueBytes/grow || len(s)+count*grow > l.ValueBytes) {
			exceed("replace() would build more than %d bytes", l.ValueBytes)
		}
	},
	"join": func(args []ref.Val, l Limits) {
		list, ok := args[0].(traits.Lister)
		if !ok {
			return
		}
		sep := 0
		if len(args) == 2 {
			if s, ok := args[1].(types.String); ok {
				sep = len(s)
			}
		}
		total := 0
		for it := list.Iterator(); it.HasNext() == types.True; {
			if s, ok := it.Next().(types.String); ok {
				total += len(s)
			}
			total += sep
			if total-sep > l.ValueBytes {
				exceed("join() would build more than %d bytes", l.ValueBytes)
			}
		}
	},
	"format": func(args []ref.Val, l Limits) {
		s, ok := args[0].(types.String)
		if !ok {
			return
		}
		if len(s)+ValueSize(args[1], l.ValueBytes) > l.ValueBytes {
			exceed("format() would build more than %d bytes", l.ValueBytes)
		}
	},
	"lists.range": func(args []ref.Val, l Limits) {
		if n, ok := args[0].(types.Int); ok && int64(n) > int64(l.ValueBytes/scalarSize) {
			exceed("lists.range() would build more than %d elements", l.ValueBytes/scalarSize)
		}
	},
	"flatten": func(args []ref.Val, l Limits) {
		depth := int64(1)
		if len(args) == 2 {
			if d, ok := args[1].(types.Int); ok {
				depth = int64(d)
			}
		}
		total := 0
		countFlat(args[0], depth, l.ValueBytes/scalarSize, &total)
		if total > l.ValueBytes/scalarSize {
			exceed("flatten() would build more than %d elements", l.ValueBytes/scalarSize)
		}
	},
	"distinct":   selfCompare,
	"hasAll":     crossCompare,
	"hasAny":     crossCompare,
	"hasOnly":    crossCompare,
	"hasExactly": crossCompare,
}

func countFlat(v ref.Val, depth int64, max int, n *int) {
	list, ok := v.(traits.Lister)
	if !ok {
		*n++
		return
	}
	for it := list.Iterator(); it.HasNext() == types.True && *n <= max; {
		e := it.Next()
		if _, nested := e.(traits.Lister); nested && depth > 0 {
			countFlat(e, depth-1, max, n)
			// an empty list still takes work to pass over
			continue
		}
		*n++
	}
}

func sizeOfList(v ref.Val) uint64 {
	if l, ok := v.(traits.Lister); ok {
		if n, ok := l.Size().(types.Int); ok && n > 0 {
			return uint64(n)
		}
	}
	return 0
}

func selfCompare(args []ref.Val, l Limits) {
	if n := sizeOfList(args[0]); n > 0 && n > l.Cost/n {
		exceed("distinct() on %d elements costs more than the limit", n)
	}
}

func crossCompare(args []ref.Val, l Limits) {
	if len(args) != 2 {
		return
	}
	if a, b := sizeOfList(args[0]), sizeOfList(args[1]); a > 0 && b > l.Cost/a {
		exceed("comparing lists of %d and %d elements costs more than the limit", a, b)
	}
}

// guarded returns env with every guarded function it declares bound to its
// guard: the same signature, so the standard cost models still apply.
func guarded(env *celgo.Env, l Limits) (*celgo.Env, error) {
	var opts []celgo.EnvOption
	for name, check := range guards {
		fd, ok := env.Functions()[name]
		if !ok {
			continue
		}
		bound, err := fd.Bindings()
		if err != nil {
			return nil, fmt.Errorf("cel guard %s: %w", name, err)
		}
		impls := map[string]*functions.Overload{}
		for _, o := range bound {
			impls[o.Operator] = o
		}
		var overloads []celgo.FunctionOpt
		for _, od := range fd.OverloadDecls() {
			impl := impls[od.ID()]
			if impl == nil {
				return nil, fmt.Errorf("cel guard %s: overload %s has no implementation", name, od.ID())
			}
			binding := celgo.FunctionBinding(func(args ...ref.Val) ref.Val {
				for _, a := range args {
					if types.IsUnknownOrError(a) {
						return a
					}
				}
				check(args, l)
				switch {
				case len(args) == 1 && impl.Unary != nil:
					return impl.Unary(args[0])
				case len(args) == 2 && impl.Binary != nil:
					return impl.Binary(args[0], args[1])
				}
				return impl.Function(args...)
			})
			if od.IsMemberFunction() {
				overloads = append(overloads, celgo.MemberOverload(od.ID(), od.ArgTypes(), od.ResultType(), binding))
			} else {
				overloads = append(overloads, celgo.Overload(od.ID(), od.ArgTypes(), od.ResultType(), binding))
			}
		}
		opts = append(opts, celgo.Function(name, overloads...))
	}
	out, err := env.Extend(opts...)
	if err != nil {
		return nil, fmt.Errorf("cel guard: %w", err)
	}
	return out, nil
}

// meter is what one rendering has spent of its limits.
type meter struct {
	cost  uint64
	bytes int
}

func limitError(format string, args ...any) *Error {
	return &Error{Code: CodeLimit, Msg: limitPrefix + fmt.Sprintf(format, args...)}
}

// charge adds what one evaluation cost and built.
func (m *meter) charge(l Limits, cost uint64, size int) *Error {
	if cost > math.MaxUint64-m.cost {
		cost = math.MaxUint64 - m.cost
	}
	m.cost += cost
	m.bytes += size
	switch {
	case m.cost > l.Cost:
		return limitError("the expressions cost more than %d units", l.Cost)
	case m.bytes > l.ValueBytes:
		return limitError("the values are larger than %d bytes", l.ValueBytes)
	}
	return nil
}

// evalError classifies a failed evaluation. A context that ended is returned
// as its own error.
func evalError(ctx context.Context, err error) error {
	var cancelled interpreter.EvalCancelledError
	if errors.As(err, &cancelled) {
		switch {
		case cancelled.Cause == interpreter.CostLimitExceeded:
			return limitError("an expression costs more than its limit")
		case strings.HasPrefix(cancelled.Message, limitPrefix):
			return &Error{Code: CodeLimit, Msg: cancelled.Message}
		}
	}
	if ctx.Err() != nil {
		return fmt.Errorf("evaluation stopped: %w", context.Cause(ctx))
	}
	code := CodeEval
	if strings.Contains(err.Error(), "no such key") || strings.Contains(err.Error(), "no such attribute") {
		code = CodeUnresolved
	}
	return &Error{Code: code, Msg: cut(strings.ReplaceAll(err.Error(), inAlias, "in"))}
}

// maxMessage is the longest message of a failed evaluation: one may quote a
// value of the run, and is stored with it.
const maxMessage = 512

func cut(s string) string {
	if len(s) <= maxMessage {
		return s
	}
	return strings.ToValidUTF8(s[:maxMessage], "") + "..."
}
