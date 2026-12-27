package serve

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hop.top/flo/internal/core"
)

type capture struct {
	core.JobWorker
	h core.JobHandler
}

func (c *capture) Handle(_ core.JobType, h core.JobHandler) { c.h = h }

// A job that arrives during a purge is not reported done: a purge that fails
// leaves its runs their jobs.
func TestGatedJobIsNotCompletedDuringPurge(t *testing.T) {
	c := &capture{}
	e := &Engine{}
	gatedWorker{JobWorker: c, e: e}.Handle(core.JobRunAdvance, func(context.Context, core.Job) error {
		t.Error("ran during a purge")
		return nil
	})
	done, _ := e.gates.close("acme", 0)
	defer done(false)
	if err := c.h(context.Background(), core.Job{Tenant: "acme"}); err == nil {
		t.Error("the job was completed")
	}
}

// A purge waits for the tenant's work in hand before it removes anything.
func TestGateCloseWaitsForWork(t *testing.T) {
	var g gates
	ctx, release, err := g.use(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	go func() {
		done, _ := g.close("acme", 0)
		close(closed)
		done(true)
	}()
	<-ctx.Done() // the work is told to stop
	select {
	case <-closed:
		t.Fatal("closed with work in hand")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("never closed")
	}
}

// A job left over for a tenant that is gone is dropped: running it would make
// the tenant again.
func TestGatedJobOfARemovedTenantIsDropped(t *testing.T) {
	root := t.TempDir()
	e, err := Open(context.Background(), Config{Root: root, NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e.Close(context.Background()) }()
	c := &capture{}
	gatedWorker{JobWorker: c, e: e}.Handle(core.JobRunAdvance, func(context.Context, core.Job) error {
		t.Error("ran for a tenant that is gone")
		return nil
	})
	if err := c.h(context.Background(), core.Job{Tenant: "gone"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "tenants", "gone")); !os.IsNotExist(err) {
		t.Errorf("the tenant's directory: %v", err)
	}
}
