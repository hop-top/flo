package cel_test

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"hop.top/flo/spec"
	"hop.top/flo/spec/cel"
)

var tight = cel.Limits{Cost: 1_000_000, ValueBytes: 4 << 20}

func replaceChain(n int) string {
	return `"aaaaaaaaaa"` + strings.Repeat(`.replace("a", "aaaaaaaaaa")`, n)
}

func TestFormatPrecisionIsBounded(t *testing.T) {
	env, err := cel.NewEnv()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Compile(`"%.2000000000f".format([1.5])`); err == nil {
		t.Fatal("a two billion digit precision compiled")
	}
}

// hostile are expressions a few hundred bytes long whose evaluation would take
// gigabytes of memory or minutes of time. big is a 1 MiB string, l a list of
// 60000 numbers.
var hostile = map[string]string{
	"replace chain":  replaceChain(9),
	"replace empty":  `vars.big.replace("", vars.big)`,
	"replace n":      `vars.big.replace("a", vars.big, 100000)`,
	"join":           `lists.range(60000).map(i, vars.big).join("")`,
	"join separator": `lists.range(60000).map(i, "").join(vars.big)`,
	"format":         `"%s%s%s%s%s%s%s%s".format([vars.big, vars.big, vars.big, vars.big, vars.big, vars.big, vars.big, vars.big])`,
	"format list":    `"%s".format([lists.range(60000).map(i, vars.big)])`,
	"range":          `lists.range(2000000000)`,
	"flatten":        `lists.range(60000).map(i, vars.l).flatten()`,
	"flatten depth":  `[[vars.l, vars.l, vars.l, vars.l, vars.l, vars.l, vars.l, vars.l]].map(x, [x, x, x, x, x, x, x, x]).flatten(8)`,
	"held often":     `lists.range(60000).map(i, vars.big)`,
	"held nested":    `lists.range(1000).map(i, lists.range(1000).map(j, vars.big))`,
	"map of held":    `{"a": lists.range(1000).map(i, vars.big)}`,
	"concat":         `lists.range(10000).map(i, vars.big + vars.big)`,
	"concat terms":   strings.Repeat(`vars.big + `, 200) + `vars.big`,
	"comprehensions": `lists.range(5000).all(i, lists.range(5000).all(j, i + j >= 0))`,
	"distinct":       `lists.range(60000).distinct()`,
	"set comparison": `vars.l.hasAll(vars.l)`,
}

func hostileVars() map[string]any {
	l := make([]any, 60000)
	for i := range l {
		l[i] = int64(i)
	}
	return map[string]any{"big": strings.Repeat("a", 1<<20), "l": l}
}

// allocated is what fn allocated, freed or not: an upper bound of what it held.
func allocated(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestHostileExpressionsAreStopped(t *testing.T) {
	env, err := cel.NewEnv(cel.WithLimits(tight))
	if err != nil {
		t.Fatal(err)
	}
	act := cel.BindVars(cel.Activation{}, hostileVars())
	for name, src := range hostile {
		t.Run(name, func(t *testing.T) {
			x, err := env.Compile(src)
			if err != nil {
				t.Fatal(err)
			}
			var evalErr error
			start := time.Now()
			n := allocated(func() { _, evalErr = x.Eval(act) })
			var ce *cel.Error
			if !errors.As(evalErr, &ce) || ce.Code != cel.CodeLimit {
				t.Fatalf("err = %v, want expression_limit", evalErr)
			}
			t.Logf("%s: %d MiB allocated, %s", name, n>>20, time.Since(start))
			if n > 256<<20 {
				t.Errorf("allocated %d MiB before it stopped", n>>20)
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("took %s", d)
			}
		})
	}
}

// A limit cannot be absorbed by the expression it happens in.
func TestLimitCannotBeAbsorbed(t *testing.T) {
	env, err := cel.NewEnv(cel.WithLimits(tight))
	if err != nil {
		t.Fatal(err)
	}
	x, err := env.Compile(`true || lists.range(2000000000).size() > 0`)
	if err != nil {
		t.Fatal(err)
	}
	// true decides this one before the other side matters.
	if _, err := x.Eval(cel.Activation{}); err != nil {
		t.Logf("evaluated both sides: %v", err)
	}
	y, err := env.Compile(`[1, 2].exists(i, i == 2 || lists.range(2000000000).size() > 0)`)
	if err != nil {
		t.Fatal(err)
	}
	var ce *cel.Error
	if _, err := y.Eval(cel.Activation{}); !errors.As(err, &ce) || ce.Code != cel.CodeLimit {
		t.Fatalf("err = %v, want expression_limit", err)
	}
}

// The limits bound a whole template or value tree, not each leaf alone.
func TestLimitsBoundTheWholeRendering(t *testing.T) {
	env, err := cel.NewEnv(cel.WithLimits(tight))
	if err != nil {
		t.Fatal(err)
	}
	act := cel.BindVars(cel.Activation{}, map[string]any{"big": strings.Repeat("a", 1<<20)})
	leaves := map[string]any{}
	for _, k := range []string{"a", "b", "c", "d", "e"} {
		leaves[k] = "{{ vars.big }}"
	}
	v, err := env.CompileValue("with", leaves)
	if err != nil {
		t.Fatal(err)
	}
	var ce *cel.Error
	if _, err := v.Render(act); !errors.As(err, &ce) || ce.Code != cel.CodeLimit {
		t.Errorf("value tree: %v, want expression_limit", err)
	}
	tmpl, err := env.CompileTemplate(strings.Repeat("{{ vars.big }} ", 5))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tmpl.Render(act); !errors.As(err, &ce) || ce.Code != cel.CodeLimit {
		t.Errorf("template: %v, want expression_limit", err)
	}
}

// Ordinary expressions are unaffected.
func TestLimitsLeaveOrdinaryExpressions(t *testing.T) {
	env, err := cel.NewEnv(cel.WithLimits(tight))
	if err != nil {
		t.Fatal(err)
	}
	act := cel.BindVars(cel.Activation{}, map[string]any{"s": "a,b,c"})
	for src, want := range map[string]any{
		`vars.s.replace(",", "; ")`:                 "a; b; c",
		`vars.s.split(",").join("+")`:               "a+b+c",
		`"%s and %d".format([vars.s, 3])`:           "a,b,c and 3",
		`size(lists.range(100).map(i, i * 2))`:      int64(100),
		`size([[1], [2, 3]].flatten())`:             int64(3),
		`size([1, 1, 2].distinct())`:                int64(2),
		`[1, 2].exists(i, i == 2)`:                  true,
		`vars.s.replace("a", "aaaa", 1).size() > 5`: true,
	} {
		x, err := env.Compile(src)
		if err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if got, err := x.Eval(act); err != nil || got != want {
			t.Errorf("%s = %v, %v; want %v", src, got, err, want)
		}
	}
}

func TestEvaluationStopsWithItsContext(t *testing.T) {
	env, err := cel.NewEnv(cel.WithLimits(cel.Limits{Cost: 1 << 60, ValueBytes: 4 << 20}))
	if err != nil {
		t.Fatal(err)
	}
	x, err := env.Compile(`lists.range(100000).all(i, lists.range(100000).all(j, i + j >= 0))`)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := x.EvalContext(ctx, cel.Activation{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context's", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("stopped after %s", d)
	}
}

func TestConstantExpressionsAreCheckedBeforeARun(t *testing.T) {
	for name, src := range map[string]string{
		"with":  "    with: { lead: '{{ " + replaceChain(9) + " }}' }\n",
		"when":  "    when: 'lists.range(5000).all(i, lists.range(5000).all(j, i + j >= 0))'\n",
		"items": "    for_each: '{{ lists.range(2000000000) }}'\n",
	} {
		doc := "flow: f\nversion: 1.0.0\nsteps:\n  - id: a\n    uses: p/x@1\n" + src
		f, err := cel.ParseFlow(strings.NewReader(doc), "flow.yaml")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var found cel.Errors
		if err := cel.CheckConstants(context.Background(), f, "", cel.WithLimits(tight)); !errors.As(err, &found) || found[0].Code != cel.CodeLimit {
			t.Errorf("%s: %v, want expression_limit", name, err)
		}
	}
	ok := &spec.Flow{Name: "f", Version: "1", Steps: []spec.Step{{ID: "a", When: "vars.x == 1"}}, Vars: map[string]spec.VarDef{"x": {Type: "integer"}}}
	if err := cel.CheckConstants(context.Background(), ok, `{{ "a" + "b" }}`); err != nil {
		t.Errorf("ordinary: %v", err)
	}
}

// A conversion reads its whole text, so it costs by its length: repeating one
// over a long text passes the limit instead of running on.
func TestConversionsAreCharged(t *testing.T) {
	// A var the checker knows to be a string: CEL prices its conversion as
	// one unit.
	env, err := cel.EnvForFlow(&spec.Flow{Vars: map[string]spec.VarDef{"s": {Type: "string"}}},
		cel.WithLimits(cel.Limits{Cost: 1_000_000, PriceConversions: true}))
	if err != nil {
		t.Fatal(err)
	}
	act := cel.BindVars(cel.Activation{}, map[string]any{"s": strings.Repeat("0", 1<<20) + "1"})
	for _, conv := range []string{"int", "uint", "double"} {
		term := conv + "(s) == " + conv + "(s)"
		x, err := env.Compile(strings.TrimSuffix(strings.Repeat(term+" && false || ", 8), " && false || "))
		if err != nil {
			t.Fatal(err)
		}
		_, err = x.Eval(act)
		var ce *cel.Error
		if !errors.As(err, &ce) || ce.Code != cel.CodeLimit {
			t.Errorf("%s: %v", conv, err)
		}
	}
}
