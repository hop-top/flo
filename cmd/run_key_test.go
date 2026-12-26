//go:build !windows

package cmd

import (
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
