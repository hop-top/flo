//go:build !windows

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hop.top/flo/internal/core"
)

// The same --idempotency-key with other inputs is refused, not answered with
// the run the first inputs made.
func TestRunCreateKeyReuse(t *testing.T) {
	r := newFlowRig(t)
	for _, args := range [][]string{
		{"flow", "apply", "-f", r.bundle, "--yes"},
		{"flow", "test", "dependency-watch", "--record", "--yes", "--allow-live"},
		{"flow", "set", "dependency-watch", "--state", "active", "--yes"},
	} {
		if _, _, err := r.run(args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	create := func(stdin string, extra ...string) error {
		_, _, err := r.runIn(stdin, append([]string{"run", "create", "--flow", "dependency-watch",
			"--idempotency-key", "k", "--trigger-file", "-"}, extra...)...)
		return err
	}
	if err := create(`{"a":"1"}`); err != nil {
		t.Fatal(err)
	}
	if err := create(`{"a":"1"}`); err != nil {
		t.Fatalf("same inputs: %v", err)
	}
	wantCode(t, create(`{"a":"2"}`), core.CodeKeyReused)
	wantCode(t, create(`{"a":"2"}`, "--dry-run"), core.CodeKeyReused)
}

// A repeat that leaves a required var out is answered with the run; another
// value is refused.
func TestRunCreateRepeatWithoutVars(t *testing.T) {
	r := newFlowRig(t)
	doc := filepath.Join(t.TempDir(), "flow.yaml")
	if err := os.WriteFile(doc, []byte("flow: asks\nversion: 1.0.0\nvars:\n  who: { type: string, required: true }\n"+
		"steps:\n  - id: a\n    uses: flo/dedupe@1\n    with: { items: [], key: \"{{ item }}\" }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"flow", "apply", "-f", doc, "--yes"},
		{"flow", "test", "asks", "--record", "--yes", "--allow-live", "--var", "who=ann"},
		{"flow", "set", "asks", "--state", "active", "--yes"},
	} {
		if _, _, err := r.run(args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	create := func(extra ...string) error {
		_, _, err := r.run(append([]string{"run", "create", "--flow", "asks", "--idempotency-key", "k"}, extra...)...)
		return err
	}
	if err := create("--var", "who=ann"); err != nil {
		t.Fatal(err)
	}
	if err := create(); err != nil {
		t.Fatalf("the key alone: %v", err)
	}
	if err := create("--var", "who=ann"); err != nil {
		t.Fatalf("the same var: %v", err)
	}
	wantCode(t, create("--var", "who=bob"), core.CodeKeyReused)
}

// The service refuses a data root the CLI has used, unless told otherwise.
func TestAPIServeRefusesAForeignDataRoot(t *testing.T) {
	r := newFlowRig(t)
	if _, _, err := r.run("flow", "apply", "-f", r.bundle, "--yes"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLO_API_PACK", "platform")
	t.Setenv("FLO_API_TOKEN", "")
	_, _, err := r.run("api", "serve")
	wantCode(t, err, core.CodeUsage)
	if !strings.Contains(err.Error(), "did not make") {
		t.Fatalf("err = %v", err)
	}
	// told to share it, it goes on to what else it needs
	t.Setenv("FLO_API_SHARE_DATA_ROOT", "true")
	_, _, err = r.run("api", "serve")
	wantCode(t, err, core.CodeUsage)
	if !strings.Contains(err.Error(), "service token") {
		t.Fatalf("shared: %v", err)
	}
}
