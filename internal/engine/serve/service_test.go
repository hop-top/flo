//go:build !windows

package serve_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hop.top/flo/internal/core"
	"hop.top/flo/internal/engine/serve"
)

// The sandbox of a flow test keeps a service tenant one: its flows read the
// platform pack's configuration only, there too.
func TestSandboxKeepsTheServiceMark(t *testing.T) {
	r := newRestricted(t)
	r.cfg.Tenant = brand
	r.open()
	v, err := r.apply(brand, "flo", doc("steps:\n  - id: a\n    uses: platform/notify@1\n    with: { lead: \"{{ config.other.url }}\" }\n"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.eng.TestFlow(bg, brand, serve.TestRequest{Flow: "f", Ref: v.Hash, Caller: "flo"})
	said := strings.ToLower(spew(res, err))
	if !strings.Contains(said, string(core.CodeUnresolvedRef)) {
		t.Fatalf("the sandbox read another pack's configuration: %s", said)
	}
}

// A new engine brings a service tenant's grants up to the installed pack.
func TestStartupResyncsGrants(t *testing.T) {
	r := newRestricted(t)
	node := filepath.Join(r.root, "packs", "platform", "nodes", "lead.yaml")
	b, err := os.ReadFile(node) //nolint:gosec // the test's own copy
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(node, []byte(strings.Replace(string(b), "[lead.read]", "[lead.read, lead.more]", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	r.open()
	r.serve()
	gs, err := r.eng.Grants.List(bg, brand, "flo")
	if err != nil {
		t.Fatal(err)
	}
	var caps []string
	for _, g := range gs {
		caps = append(caps, g.Capability)
	}
	if !slices.Contains(caps, "lead.more") {
		t.Fatalf("grants = %v", caps)
	}
}

// What a purge moved aside before the process died is removed at start.
func TestStartupSweepsRemovedTenants(t *testing.T) {
	r := newRestricted(t)
	left := filepath.Join(r.root, "purging", "acme-1", "tenant")
	if err := os.MkdirAll(left, 0o750); err != nil {
		t.Fatal(err)
	}
	r.open()
	r.serve()
	if _, err := os.Stat(filepath.Join(r.root, "purging")); !os.IsNotExist(err) {
		t.Fatalf("purging/: %v", err)
	}
}

// The tenants a service did not make and that are in use are named.
func TestForeignTenants(t *testing.T) {
	r := newRestricted(t)
	got, err := r.eng.ForeignTenants(bg)
	if err != nil || len(got) != 0 {
		t.Fatalf("a root of the service: %v, %v", got, err)
	}
	if _, err := r.apply(core.DefaultTenant, "op", doc("steps:\n"+execStep)); err != nil {
		t.Fatal(err)
	}
	got, err = r.eng.ForeignTenants(bg)
	if err != nil || !slices.Equal(got, []core.TenantID{core.DefaultTenant}) {
		t.Fatalf("after the CLI used it: %v, %v", got, err)
	}
}

// One tenant's work in hand does not hold up the removal of another.
func TestPurgeDoesNotWaitForAnotherTenant(t *testing.T) {
	r := newRestricted(t)
	if _, err := r.eng.ProvisionTenant(bg, "globex"); err != nil {
		t.Fatal(err)
	}
	_, release, err := r.eng.Use(bg, brand)
	if err != nil {
		t.Fatal(err)
	}
	slow := make(chan error, 1)
	go func() { slow <- r.eng.PurgeTenant(bg, brand) }()
	time.Sleep(100 * time.Millisecond) // acme's purge is waiting for its work
	quick := make(chan error, 1)
	go func() { quick <- r.eng.PurgeTenant(bg, "globex") }()
	select {
	case err := <-quick:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("globex's purge waited for acme")
	}
	release()
	if err := <-slow; err != nil {
		t.Fatal(err)
	}
}
