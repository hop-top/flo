package serve

import (
	"context"
	"testing"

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
	done := e.gates.close("acme")
	defer done()
	if err := c.h(context.Background(), core.Job{Tenant: "acme"}); err == nil {
		t.Error("the job was completed")
	}
}
