package api

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"hop.top/flo/internal/access/restrict"
	"hop.top/flo/internal/core"
	"hop.top/flo/internal/engine/serve"
)

// documented reads the limit table of the contract: row name to value.
func documented(t *testing.T) map[string]string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "spec", "service-api.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	in := false
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "| Limit | Value |"):
			in = true
		case !strings.HasPrefix(line, "|"):
			in = false
		case in && !strings.HasPrefix(line, "|---"):
			cells := strings.Split(strings.Trim(line, "|"), "|")
			out[strings.TrimSpace(cells[0])] = strings.TrimSpace(cells[1])
		}
	}
	return out
}

// number reads "4 MiB", "1,000,000 units", "1h" and the like.
func number(t *testing.T, s string) int64 {
	t.Helper()
	if d, err := time.ParseDuration(s); err == nil {
		return int64(d)
	}
	n, unit, _ := strings.Cut(strings.ReplaceAll(s, ",", ""), " ")
	v, err := strconv.ParseInt(n, 10, 64)
	if err != nil {
		t.Fatalf("%q is not a number", s)
	}
	switch unit {
	case "GiB":
		v <<= 30
	case "KiB":
		v <<= 10
	case "MiB":
		v <<= 20
	}
	return v
}

// Every row of the table is a number the code has, and every such number has
// its row. What passing each does is tested where it is enforced.
func TestDocumentedLimits(t *testing.T) {
	p := restrict.Policy{}.Limits()
	code := map[string]int64{
		"Template file":                                                 restrict.MaxDocumentBytes,
		"Trigger payload, as compact JSON":                              serve.DefaultMaxPayload,
		"Stops of the process while one run is at work":                 serve.MaxStops,
		"Triggers of one template":                                      restrict.MaxTriggers,
		"Schedules of a template fire at most every":                    int64(restrict.MinScheduleInterval),
		"CEL cost of one expression when a template is read":            restrict.MaxDryCost,
		"Vars of one template":                                          restrict.MaxVars,
		"Widest `max_length` of a value":                                restrict.MaxValueLength,
		"Widest `max_items` of a list value":                            restrict.MaxValueItems,
		"CEL cost of one rendering (an expression, or all of a `with`)": int64(p.Expr.Cost), //nolint:gosec // a small constant
		"Size built or returned by one rendering":                       int64(p.Expr.ValueBytes),
		"Rendered concurrency group":                                    core.MaxGroupName,
		"Elements of one `for_each`":                                    int64(p.MaxItems),
		"Steps a flow unrolls to":                                       restrict.MaxSteps,
		"Step and element records of one run":                           int64(p.MaxRecords),
		"Data one run keeps: step inputs, outputs, raw responses, element items, returns, state writes and its state snapshot": int64(p.MaxRunBytes),
		"Returns of one version":                             restrict.MaxReturns,
		"Returns of one run, together":                       int64(p.MaxResultBytes),
		"State keys of one version":                          restrict.MaxStateKeys,
		"State keys of one flow, over all runs and versions": int64(p.MaxStateKeys),
		"State of one flow, over all runs and versions":      int64(p.MaxStateBytes),
		"One state value":                                    core.MaxStateValueBytes,
		"Response body of an action":                         core.DefaultMaxOutput,
		"Attempts of a step":                                 int64(p.MaxAttempts),
		"Wait before a retry, `Retry-After` included":        int64(p.MaxBackoff),
		"Time of one attempt":                                int64(p.MaxStepTimeout),
		"Attempts of one run in flight":                      int64(p.MaxParallel),
		"Storage of one tenant, by default":                  serve.DefaultStorageQuota,
		"Runs of one tenant started in an hour, by default":  serve.DefaultStartRate,
		"Runs of one tenant started at once, by default":     serve.DefaultStartBurst,
		"Trigger fires kept":                                 restrict.MaxFires,
		"Trigger event log":                                  restrict.MaxEngineLog,
	}
	doc := documented(t)
	for name, want := range code {
		value, ok := doc[name]
		if !ok {
			t.Errorf("no row %q", name)
			continue
		}
		if got := number(t, value); got != want {
			t.Errorf("%s: documented %s, the code has %d", name, value, want)
		}
	}
	for name := range doc {
		if _, ok := code[name]; !ok {
			t.Errorf("row %q is not checked against the code", name)
		}
	}
	// The server's own limits, stated in text.
	b, _ := os.ReadFile(filepath.Join("..", "..", "docs", "spec", "service-api.yaml"))
	text := strings.Join(strings.Fields(string(b)), " ")
	for _, said := range []string{
		"A server handles " + strconv.Itoa(maxInFlight) + " requests at once, " + strconv.Itoa(maxPerTenant) + " of one tenant",
		"A request has " + requestTimeout.String() + " of work",
		"Headers are at most " + strconv.Itoa(maxHeaderBytes>>10) + " KiB",
		"at most " + strconv.Itoa(MaxBody>>20) + " MiB; unknown fields are refused",
		"maxLength: " + strconv.Itoa(maxFlowName),
	} {
		if !strings.Contains(text, said) {
			t.Errorf("the contract does not say %q", said)
		}
	}
}
