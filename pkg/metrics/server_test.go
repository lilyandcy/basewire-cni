package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHealthzReadyzAndPrometheusMetrics(t *testing.T) {
	snap := Snapshot{
		Ready:                      false,
		PeersTotal:                 3,
		IPAMAllocated:              12,
		IPAMCapacity:               253,
		IPAMOrphansReclaimedTotal:  2,
		NetPolPoliciesTotal:        4,
		NetPolLocalPodsEnforced:    5,
		NetPolReconcileDurationSec: 0.0042,
		WatchReconnectsTotal:       1,
		K8sCertReloadsTotal:        2,
		CNIAddOK:                   30,
		CNIAddErr:                  1,
		CNIDelOK:                   18,
		CNIDelErr:                  0,
	}

	srv := NewServer("127.0.0.1:0", func() Snapshot { return snap })

	// /healthz always 200.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz expected 200, got %d", rec.Code)
	}

	// /readyz returns 503 before ready.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz expected 503 when not ready, got %d", rec.Code)
	}

	// /readyz returns 200 once ready.
	snap.Ready = true
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/readyz expected 200 when ready, got %d", rec.Code)
	}

	// /metrics includes all required Prometheus metrics.
	rec = httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics expected 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"basewire_ready 1",
		"basewire_peers_total 3",
		"basewire_ipam_allocated 12",
		"basewire_ipam_capacity 253",
		"basewire_ipam_orphans_reclaimed_total 2",
		"basewire_netpol_policies_total 4",
		"basewire_netpol_local_pods_enforced 5",
		"basewire_netpol_reconcile_duration_seconds 0.004200",
		"basewire_watch_reconnects_total 1",
		"basewire_k8s_cert_reloads_total 2",
		`basewire_cni_ops_total{cmd="ADD",result="ok"} 30`,
		`basewire_cni_ops_total{cmd="ADD",result="error"} 1`,
		`basewire_cni_ops_total{cmd="DEL",result="ok"} 18`,
		`basewire_cni_ops_total{cmd="DEL",result="error"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in /metrics output:\n%s", want, body)
		}
	}
}
