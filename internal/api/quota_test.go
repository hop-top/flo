//go:build !windows

package api_test

import (
	"strings"
	"testing"
	"time"

	"hop.top/flo/internal/engine/serve"
)

func TestStartRatePerTenant(t *testing.T) {
	r := newRig(t, func(c *serve.Config) {
		writeTemplate(t, c.Root, "a.yaml", greet)
		c.StartRate, c.StartBurst = 1, 2
	})
	base, other := r.tenant("acme"), r.tenant("zeta")
	for _, b := range []string{base, other} {
		r.want(201, "POST", b+"/flows", use("greet", map[string]any{"count": 1}))
		r.want(200, "POST", b+"/flows/greet/activate", nil)
	}
	key := func(k string) map[string]any { return map[string]any{"idempotency_key": k} }
	r.want(201, "POST", base+"/flows/greet/runs", key("k1"))
	r.want(201, "POST", base+"/flows/greet/runs", key("k2"))
	x := r.do("POST", base+"/flows/greet/runs", key("k3"))
	if x.Status != 429 || x.code() != "start_rate_exceeded" || x.str("error", "class") != "transient" {
		t.Fatalf("third start: %d %s", x.Status, x.Raw)
	}
	// A repeat of a key is not a start, and another tenant has its own rate.
	r.want(200, "POST", base+"/flows/greet/runs", key("k1"))
	r.want(201, "POST", other+"/flows/greet/runs", key("k1"))
}

func TestStorageQuotaPerTenant(t *testing.T) {
	r := newRig(t, func(c *serve.Config) {
		writeTemplate(t, c.Root, "a.yaml", greet)
		c.StorageQuota, c.RunsRetention = 1<<20, time.Hour
	})
	base := r.tenant("acme")
	r.want(201, "POST", base+"/flows", use("greet", map[string]any{"count": 1}))
	r.want(200, "POST", base+"/flows/greet/activate", nil)
	r.plat.answer(`{"pad":"` + pad(300_000) + `"}`)
	n := 0
	var x resp
	for ; n < 20; n++ {
		x = r.do("POST", base+"/flows/greet/runs", map[string]any{"idempotency_key": pad(n + 1)})
		if x.Status != 201 {
			break
		}
		r.finish("acme", x.str("run", "id"))
	}
	if x.Status != 507 || x.code() != "storage_quota_exceeded" || n == 0 {
		t.Fatalf("after %d runs: %d %s", n, x.Status, x.Raw)
	}
	if y := r.do("PUT", base+"/secrets/other", map[string]any{"value": "v"}); y.Status != 507 {
		t.Errorf("secret over quota: %d %s", y.Status, y.Raw)
	}
	if y := r.do("POST", base+"/flows", use("greet", map[string]any{"count": 2})); y.Status != 507 {
		t.Errorf("apply over quota: %d %s", y.Status, y.Raw)
	}
	// Purging old runs frees it.
	r.eng.Config.RunsRetention = time.Nanosecond
	time.Sleep(time.Millisecond)
	if _, err := r.eng.PurgeRuns(t.Context(), "acme"); err != nil {
		t.Fatal(err)
	}
	r.want(201, "POST", base+"/flows/greet/runs", map[string]any{"idempotency_key": "after"})
}

func pad(n int) string { return strings.Repeat("p", n) }
