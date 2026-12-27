package cel

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	celast "cel.dev/cel-go/common/ast"

	"hop.top/flo/spec"
)

// The values accepted expressions are run over: large enough that a form that
// builds or compares more than it reads shows.
const (
	fuzzText  = 64 << 10
	fuzzItems = 1000
)

func fuzzActivation() Activation {
	text := strings.Repeat("a", fuzzText)
	list := make([]any, fuzzItems)
	for i := range list {
		list[i] = int64(i)
	}
	m := map[string]any{}
	for i := range 100 {
		m[fmt.Sprintf("k%d", i)] = strings.Repeat("b", 100)
	}
	nested := []any{list, list, []any{list, m}}
	ns := map[string]any{"s": text, "t": text, "l": list, "m": m, "d": nested, "n": int64(3), "f": 1.5, "b": true, "z": nil}
	return Activation{
		"trigger": ns, "vars": ns, "results": map[string]any{"a": ns}, "state": ns, "config": ns, "steps": ns,
		"in": ns, "run": ns, "item": ns, "index": int64(7), "result": ns,
	}
}

type gen struct{ *rand.Rand }

func (g gen) of(xs ...string) string { return xs[g.IntN(len(xs))] }

func (g gen) read() string {
	root := g.of("trigger", "vars", "state", "config", "steps", "results.a", "in", "item", "result", "run")
	field := g.of(".s", ".t", ".l", ".m", ".d", ".n", ".f", ".b", ".z", `["s"]`, `.m.k1`, `.l[0]`, `.d[2][0]`, `.d[0]`)
	return g.of(root+field, root+field, "index", root)
}

func (g gen) literal() string {
	return g.of("1", "0", "-1", "2u", "1.5", `"a"`, `""`, "true", "false", "null", `b"a"`)
}

// listed is an expression made of the listed forms, mostly well typed.
func (g gen) listed(depth int) string {
	if depth <= 0 {
		return g.of(g.read(), g.read(), g.literal())
	}
	a := func() string { return g.listed(depth - 1) }
	switch g.IntN(12) {
	case 0:
		return "has(" + g.read() + ")"
	case 1:
		return "(" + a() + g.of(" == ", " != ") + g.literal() + ")"
	case 2:
		return "(string(" + a() + ")" + g.of(" == ", " != ", " < ", " >= ") + a() + ")"
	case 3:
		return "(" + a() + " in [" + g.literal() + ", " + g.literal() + "])"
	case 4:
		return "(" + a() + g.of(" && ", " || ") + a() + ")"
	case 5:
		return "!(" + a() + ")"
	case 6:
		return "(" + a() + " ? " + a() + " : " + a() + ")"
	case 7:
		return "(" + a() + g.of(" + ", " - ", " * ", " / ", " % ") + g.of("1", "2", "int("+a()+")", "index") + ")"
	case 8:
		return g.read() + g.of(".startsWith(", ".endsWith(", ".contains(") + g.of(`"a"`, `"b"`, `"aaaaaaaaaaaaaaaaab"`) + ")"
	case 9:
		return g.of("int", "uint", "double", "string", "bool") + "(" + a() + ")"
	case 10:
		return "(" + a() + g.of(" < ", " > ", " <= ") + a() + ")"
	}
	return g.read()
}

// whole is an expression of the whole language, the listed forms among it.
func (g gen) whole(depth int) string {
	if depth <= 0 {
		return g.of(g.read(), g.literal(), "x")
	}
	a := func() string { return g.whole(depth - 1) }
	switch g.IntN(16) {
	case 0:
		return a() + g.of(".map(x, ", ".filter(x, ", ".all(x, ", ".exists(x, ", ".exists_one(x, ", ".sortBy(x, ") + a() + ")"
	case 1:
		return "lists.range(" + g.of("10", "500000", "size("+a()+")") + ")"
	case 2:
		return a() + g.of(".reverse()", ".sort()", ".distinct()", ".flatten()", ".size()", ".join(\"\")", ".split(\"\")", ".lowerAscii()", ".trim()")
	case 3:
		return a() + ".replace(" + g.of(`"a"`, a()) + ", " + g.of(`"aaaaaaaaaa"`, a()) + ")"
	case 4:
		return a() + g.of(".matches(", ".indexOf(", ".lastIndexOf(", ".contains(", ".startsWith(", ".split(", ".charAt(") + a() + ")"
	case 5:
		return g.of("size", "dyn", "type", "bytes", "timestamp", "duration", "int", "string") + "(" + a() + ")"
	case 6:
		return "[" + a() + ", " + a() + "]"
	case 7:
		return "{" + g.literal() + ": " + a() + "}"
	case 8:
		return "(" + a() + g.of(" == ", " != ", " + ", " in ", " < ") + a() + ")"
	case 9:
		return a() + "[" + a() + "]"
	case 10:
		return `"%s%s".format([` + a() + ", " + a() + "])"
	case 11:
		return "(" + a() + " ? " + a() + " : " + a() + ")"
	}
	return g.listed(depth)
}

// expression is one generated expression, at times past the size bounds.
func (g gen) expression() string {
	depth := 1 + g.IntN(5)
	var src string
	if g.IntN(2) == 0 {
		src = g.listed(depth)
	} else {
		src = g.whole(depth)
	}
	if g.IntN(50) == 0 { // long and wide
		op := g.of(" || ", " && ", " == true || ")
		src = strings.TrimSuffix(strings.Repeat(src+op, 2+g.IntN(60)), op)
	}
	return src
}

type fuzzCounts struct {
	accepted, refused, invalid int
	evaluated, failed, limited int
	nodes                      int
	alloc                      uint64
	slowest                    time.Duration
}

var listedCalls = map[string]bool{
	"!_": true, "_&&_": true, "_||_": true, "_?_:_": true, "_==_": true, "_!=_": true, "@in": true,
	"_<_": true, "_<=_": true, "_>_": true, "_>=_": true, "-_": true, "_+_": true, "_-_": true,
	"_*_": true, "_/_": true, "_%_": true, "_[_]": true,
	"startsWith": true, "endsWith": true, "contains": true,
	"int": true, "uint": true, "double": true, "string": true, "bool": true,
}

type fuzzer struct {
	env, whole *Env
	act        Activation
	counts     fuzzCounts
}

func newFuzzer(t testing.TB) *fuzzer {
	env, err := NewEnv(WithLimits(Limits{Cost: 1_000_000, ValueBytes: 4 << 20, AllowList: true}))
	if err != nil {
		t.Fatal(err)
	}
	whole, err := NewEnv()
	if err != nil {
		t.Fatal(err)
	}
	f := &fuzzer{env: env, whole: whole, act: fuzzActivation()}
	return f
}

// check holds one source to the contract: refused with an error that says
// why, or accepted, made of listed forms and, run over large values, within
// the stated cost.
func (f *fuzzer) check(t testing.TB, src string) {
	x, err := f.env.Compile(src)
	if err != nil {
		var es Errors
		if !errors.As(err, &es) || len(es) == 0 {
			t.Fatalf("%q: refused without a code: %v", src, err)
		}
		if es[0].Code == CodeForm {
			f.counts.refused++
		} else {
			f.counts.invalid++
		}
		return
	}
	f.counts.accepted++

	// A second look, on the whole language's own parse of the text.
	norm, _ := normalizeRefs(src, f.env.known)
	parsed, iss := f.whole.env.Parse(norm)
	if iss.Err() != nil {
		t.Fatalf("%q: accepted, and the whole language does not parse it: %v", src, iss.Err())
	}
	nodes := 0
	celast.PreOrderVisit(parsed.NativeRep().Expr(), celast.NewExprVisitor(func(e celast.Expr) {
		nodes++
		switch {
		case e.Kind() == celast.ComprehensionKind, e.Kind() == celast.MapKind, e.Kind() == celast.StructKind:
			t.Fatalf("%q: accepted with a comprehension, map or message", src)
		case e.Kind() == celast.CallKind && !listedCalls[e.AsCall().FunctionName()]:
			t.Fatalf("%q: accepted with a call of %s", src, e.AsCall().FunctionName())
		}
	}))
	if nodes > MaxExprNodes || len(src) > MaxExprBytes {
		t.Fatalf("%q: accepted with %d nodes and %d bytes", src, nodes, len(src))
	}
	f.counts.nodes = max(f.counts.nodes, nodes)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	began := time.Now()
	v, err := x.EvalContext(ctx, f.act)
	took := time.Since(began)
	runtime.ReadMemStats(&after)
	f.counts.evaluated++
	if ctx.Err() != nil || took > time.Second {
		t.Fatalf("%q: took %s", src, took)
	}
	// Its size times the size of the values it reads.
	alloc := after.TotalAlloc - before.TotalAlloc
	if bound := uint64(256<<10 + nodes*2*fuzzText); alloc > bound {
		t.Fatalf("%q: allocated %d bytes, the bound of %d nodes is %d", src, alloc, nodes, bound)
	}
	f.counts.alloc, f.counts.slowest = max(f.counts.alloc, alloc), max(f.counts.slowest, took)
	var ce *Error
	switch {
	case errors.As(err, &ce) && ce.Code == CodeLimit:
		f.counts.limited++
	case err != nil:
		f.counts.failed++
		if len(err.Error()) > maxMessage+200 {
			t.Fatalf("%q: an error of %d bytes", src, len(err.Error()))
		}
	case ValueSize(v, 4<<20) > 4<<20:
		t.Fatalf("%q: a value over the limit", src)
	}
}

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return def
}

// Generated expressions of the listed forms and of the whole language. The
// short run stays in the suite; FLO_FUZZ_N and FLO_FUZZ_SEED make a long one.
func TestAllowListGenerated(t *testing.T) {
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(1 << 30))
	n, seed := envInt("FLO_FUZZ_N", 3000), envInt("FLO_FUZZ_SEED", 1)
	f := newFuzzer(t)
	g := gen{rand.New(rand.NewPCG(uint64(seed), 1))} //nolint:gosec // reproducible test input
	for range n {
		f.check(t, g.expression())
	}
	c := f.counts
	t.Logf("seed %d: %d expressions: %d accepted, %d refused by form, %d that do not compile; %d run (%d over a limit, %d other errors); most nodes %d, most allocated %d bytes, slowest %s",
		seed, n, c.accepted, c.refused, c.invalid, c.evaluated, c.limited, c.failed, c.nodes, c.alloc, c.slowest)
	if c.accepted < n/10 || c.refused < n/10 {
		t.Errorf("the generator no longer reaches both sides: %+v", c)
	}
}

// The probes of both reviews, each refused before it can run.
var reviewProbes = []string{
	`"aaaaaaaaaa".replace("a", "aaaaaaaaaa").replace("a", "aaaaaaaaaa")`,
	`lists.range(20000).all(i, lists.range(20000).all(j, i + j >= 0))`,
	`lists.range(600)`,
	`[dyn(lists.range(500000))].map(r, [r.reverse(), r.reverse()]).size() > 0`,
	`[lists.range(1000)].map(a, a + a).map(a, a + a).all(x, x == x)`,
	`[[0, 0]].map(a, [a, a]).map(a, [a, a]).all(x, x == x)`,
	`[[0, 0]].map(a, [a, a]).all(x, x != x)`,
	`[[0, 0]].map(a, [a, a]).all(x, x in [x])`,
	`trigger.s.matches("(a?){900}b")`,
	`trigger.s.indexOf(trigger.sub)`,
	`"aaaaaaaaaaaaaaaaaaaaaaaa".indexOf("aaaaaaaaaaab")`,
	`lists.range(500000 + size(run.id) - size(run.id))`,
}

func TestReviewProbesAreRefused(t *testing.T) {
	f := newFuzzer(t)
	for _, src := range reviewProbes {
		if _, err := f.env.Compile(src); !FormRefused(err) {
			t.Errorf("%q: %v", src, err)
		}
	}
}

// FuzzAllowList mutates source text: go test -fuzz FuzzAllowList ./cel/.
func FuzzAllowList(f *testing.F) {
	g := gen{rand.New(rand.NewPCG(7, 7))} //nolint:gosec // reproducible test input
	for range 200 {
		f.Add(g.expression())
	}
	for _, src := range reviewProbes {
		f.Add(src)
	}
	fz := newFuzzer(f)
	f.Fuzz(func(t *testing.T, src string) { fz.check(t, src) })
}

// A conversion reads its whole text, so it costs by its length: repeating one
// over a long text passes the limit instead of running on.
func TestConversionsAreCharged(t *testing.T) {
	// A var the checker knows to be a string: CEL prices its conversion as
	// one unit.
	env, err := EnvForFlow(&spec.Flow{Vars: map[string]spec.VarDef{"s": {Type: "string"}}},
		WithLimits(Limits{Cost: 1_000_000, AllowList: true}))
	if err != nil {
		t.Fatal(err)
	}
	act := BindVars(Activation{}, map[string]any{"s": strings.Repeat("0", 1<<20) + "1"})
	for _, conv := range []string{"int", "uint", "double"} {
		term := conv + "(s) == " + conv + "(s)"
		x, err := env.Compile(strings.TrimSuffix(strings.Repeat(term+" && false || ", 8), " && false || "))
		if err != nil {
			t.Fatal(err)
		}
		_, err = x.Eval(act)
		var ce *Error
		if !errors.As(err, &ce) || ce.Code != CodeLimit {
			t.Errorf("%s: %v", conv, err)
		}
	}
}
