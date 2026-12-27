//go:build !windows

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/engine/serve"
)

// `flo run create` on a service tenant runs the applied values: a required
// value without a default is not asked of the operator.
func TestRunCreateOfAServiceFlowTakesItsValues(t *testing.T) {
	root := t.TempDir()
	pack := filepath.Join(root, "packs", "platform")
	if err := os.CopyFS(pack, os.DirFS(filepath.Join("..", "testdata", "packs", "platform"))); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pack, "templates"), 0o750); err != nil {
		t.Fatal(err)
	}
	template := "flow: r\nversion: 1.0.0\nx-values: { who: { max_length: 8 } }\nvars: { who: { type: string, required: true } }\nsteps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: \"{{ vars.who }}\" }\n"
	if err := os.WriteFile(filepath.Join(pack, "templates", "r.yaml"), []byte(template), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	e, err := serve.Open(ctx, serve.Config{Root: root, NoSync: true, Platform: "platform", ActivationGate: serve.GateValidated})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close(ctx) }()
	if _, err := e.ProvisionTenant(ctx, "acme"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ApplyTemplate(ctx, "acme", "r", "1.0.0", map[string]any{"who": "bob"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Flows.SetState(ctx, "acme", e.Config.Engine, "r", "", core.FlowActive); err != nil {
		t.Fatal(err)
	}
	req, err := startRequest(ctx, e.Services, "acme", e.Config.Engine, createArgs{flow: "r"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.Services.Starter.Start(ctx, req)
	if err != nil || res.Run.Vars["who"] != "bob" {
		t.Fatalf("run: %v %v", res.Run.Vars, err)
	}
	if _, err := startRequest(ctx, e.Services, "acme", e.Config.Engine, createArgs{flow: "r"}, map[string]string{"who": "ann"}, nil); !core.IsCode(err, core.CodeInvalidVar) {
		t.Fatalf("--var: %v", err)
	}
}
