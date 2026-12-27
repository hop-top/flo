package restrict

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"hop.top/flo/internal/core"
	"hop.top/flo/spec"
	specrun "hop.top/flo/spec/run"
)

// ValuesKey is the key of a template that bounds its vars, the values a
// tenant gives when it applies the template.
const ValuesKey = "x-values"

// Limits of a template's values. A template states a bound for each of its
// vars within these.
const (
	// MaxVars is how many vars a template declares.
	MaxVars = 20
	// MaxValueLength is the widest max_length of a text, in bytes.
	MaxValueLength = 4096
	// MaxValueItems is the widest max_items of a list of texts.
	MaxValueItems = 50
	// maxWhole is the largest whole number every JSON reader keeps exact.
	maxWhole = 1 << 53
)

// Value is one var of a template and what a tenant may set it to.
type Value struct {
	Type      string
	Required  bool
	Default   any
	MaxLength int
	MaxItems  int
	Min, Max  float64
}

// Values are the vars of a template.
type Values map[string]Value

// ParseValues reads the vars of a template with the bounds it states for
// them. Every var has a type whose values are bounded: a text with
// max_length, a whole or other number with min and max, a boolean, or a list
// of texts with max_items and max_length. Maps and durations are not offered.
func ParseValues(f *spec.Flow) (Values, error) {
	bounds := map[string]any{}
	if raw, ok := f.Ext[ValuesKey]; ok {
		if bounds, ok = raw.(map[string]any); !ok {
			return nil, fmt.Errorf("%s: want a bound per var", ValuesKey)
		}
	}
	for name := range bounds {
		if _, ok := f.Vars[name]; !ok {
			return nil, fmt.Errorf("%s.%s: the flow declares no var of that name", ValuesKey, name)
		}
	}
	if len(f.Vars) > MaxVars {
		return nil, fmt.Errorf("vars: at most %d", MaxVars)
	}
	out := Values{}
	for name, def := range f.Vars {
		v := Value{Type: def.Type, Required: def.Required, Default: def.Default}
		if v.Type == "" {
			v.Type = specrun.VarString
		}
		var keys []string
		switch v.Type {
		case specrun.VarString:
			keys = []string{"max_length"}
		case specrun.VarInteger, specrun.VarNumber:
			keys = []string{"min", "max"}
		case specrun.VarBoolean:
		case specrun.VarList:
			keys = []string{"max_items", "max_length"}
		default:
			return nil, fmt.Errorf("vars.%s: a %s value is not offered", name, v.Type)
		}
		b := map[string]any{}
		if raw, ok := bounds[name]; ok {
			if b, ok = raw.(map[string]any); !ok {
				return nil, fmt.Errorf("%s.%s: want %s", ValuesKey, name, strings.Join(keys, " and "))
			}
		}
		for k := range b {
			if !slices.Contains(keys, k) {
				return nil, fmt.Errorf("%s.%s: %s does not bound a %s", ValuesKey, name, k, v.Type)
			}
		}
		for _, k := range keys {
			n, ok := number(b[k])
			if !ok {
				return nil, fmt.Errorf("%s.%s: %s is required", ValuesKey, name, k)
			}
			width := map[string]float64{"max_length": MaxValueLength, "max_items": MaxValueItems}[k]
			if width > 0 && (n < 1 || n > width || n != math.Trunc(n)) {
				return nil, fmt.Errorf("%s.%s.%s: want 1 to %.0f", ValuesKey, name, k, width)
			}
			if math.Abs(n) > maxWhole {
				return nil, fmt.Errorf("%s.%s.%s: too large", ValuesKey, name, k)
			}
			switch k {
			case "max_length":
				v.MaxLength = int(n)
			case "max_items":
				v.MaxItems = int(n)
			case "min":
				v.Min = n
			case "max":
				v.Max = n
			}
		}
		if v.Min > v.Max {
			return nil, fmt.Errorf("%s.%s: min is over max", ValuesKey, name)
		}
		if v.Default != nil {
			d, err := v.take(v.Default)
			if err != nil {
				return nil, fmt.Errorf("vars.%s.default: %w", name, err)
			}
			v.Default = d
		}
		out[name] = v
	}
	return out, nil
}

// Bind checks the values a tenant gave and returns the vars of a run: those
// values, and the default of each var left out. A value is taken as the JSON
// type of its var; nothing is converted. The error is invalid_var.
func (vs Values) Bind(given map[string]any) (map[string]any, error) {
	bad := func(format string, args ...any) error { return core.Errorf(core.CodeInvalidVar, format, args...) }
	for name := range given {
		if _, ok := vs[name]; !ok {
			return nil, bad("values.%.64s: the template takes no such value", name)
		}
	}
	names := make([]string, 0, len(vs))
	for name := range vs {
		names = append(names, name)
	}
	slices.Sort(names)
	out := map[string]any{}
	for _, name := range names {
		v := vs[name]
		raw, ok := given[name]
		switch {
		case ok:
			x, err := v.take(raw)
			if err != nil {
				return nil, bad("values.%s: %v", name, err)
			}
			out[name] = x
		case v.Default != nil:
			out[name] = v.Default
		case v.Required:
			return nil, bad("values.%s is required", name)
		}
	}
	return out, nil
}

// Widest are vars as large as the template lets them be: what a dry
// evaluation reads.
func (vs Values) Widest() map[string]any {
	out := map[string]any{}
	for name, v := range vs {
		switch v.Type {
		case specrun.VarString:
			out[name] = strings.Repeat("x", v.MaxLength)
		case specrun.VarInteger:
			out[name] = int64(math.Floor(v.Max))
		case specrun.VarNumber:
			out[name] = v.Max
		case specrun.VarBoolean:
			out[name] = true
		case specrun.VarList:
			l := make([]any, v.MaxItems)
			for i := range l {
				l[i] = strings.Repeat("x", v.MaxLength)
			}
			out[name] = l
		}
	}
	return out
}

// take is raw as a value of v, or why it is none.
func (v Value) take(raw any) (any, error) {
	text := func(raw any) (string, error) {
		s, ok := raw.(string)
		switch {
		case !ok:
			return "", fmt.Errorf("want a text")
		case len(s) > v.MaxLength:
			return "", fmt.Errorf("longer than %d bytes", v.MaxLength)
		}
		return s, nil
	}
	switch v.Type {
	case specrun.VarString:
		return text(raw)
	case specrun.VarBoolean:
		if b, ok := raw.(bool); ok {
			return b, nil
		}
		return nil, fmt.Errorf("want true or false")
	case specrun.VarInteger, specrun.VarNumber:
		n, ok := number(raw)
		switch {
		case !ok:
			return nil, fmt.Errorf("want a number")
		case n < v.Min || n > v.Max:
			return nil, fmt.Errorf("want %v to %v", v.Min, v.Max)
		case v.Type == specrun.VarNumber:
			return n, nil
		case n != math.Trunc(n):
			return nil, fmt.Errorf("want a whole number")
		}
		return int64(n), nil
	}
	l, ok := raw.([]any)
	switch {
	case !ok:
		return nil, fmt.Errorf("want a list of texts")
	case len(l) > v.MaxItems:
		return nil, fmt.Errorf("more than %d items", v.MaxItems)
	}
	out := make([]any, len(l))
	for i, x := range l {
		s, err := text(x)
		if err != nil {
			return nil, fmt.Errorf("item %d: %w", i+1, err)
		}
		out[i] = s
	}
	return out, nil
}

// number reads a number of JSON or YAML; it is finite.
func number(raw any) (float64, bool) {
	var f float64
	switch n := raw.(type) {
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case uint64:
		f = float64(n)
	case float64:
		f = n
	case json.Number:
		x, err := n.Float64()
		if err != nil {
			return 0, false
		}
		f = x
	default:
		return 0, false
	}
	return f, !math.IsNaN(f) && !math.IsInf(f, 0)
}
