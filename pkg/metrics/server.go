package metrics

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// Snapshot holds all Prometheus telemetry exported by basewire-agent.
type Snapshot struct {
	Ready                      bool
	PeersTotal                 int
	IPAMAllocated              int
	IPAMCapacity               int
	IPAMOrphansReclaimedTotal  uint64
	NetPolPoliciesTotal        int
	NetPolLocalPodsEnforced    int
	NetPolReconcileDurationSec float64
	WatchReconnectsTotal       uint64
	K8sCertReloadsTotal        uint64
	CNIAddOK                   uint64
	CNIAddErr                  uint64
	CNIDelOK                   uint64
	CNIDelErr                  uint64
}

// Server serves /healthz, /readyz, and Prometheus text /metrics over HTTP.
type Server struct {
	addr     string
	provider func() Snapshot
	srv      *http.Server
}

// NewServer constructs an observability HTTP server listening on addr.
func NewServer(addr string, provider func() Snapshot) *Server {
	s := &Server{
		addr:     addr,
		provider: provider,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/readyz", s.handleReadyz)
	mux.HandleFunc("/metrics", s.handleMetrics)
	s.srv = &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	return s
}

func (s *Server) Handler() http.Handler {
	return s.srv.Handler
}

// Start binds the TCP listener and serves until ctx is cancelled.
func (s *Server) Start(ctx context.Context) (string, error) {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return "", err
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(shutCtx)
	}()
	go func() {
		_ = s.srv.Serve(ln)
	}()
	return ln.Addr().String(), nil
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	snap := s.provider()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if snap.Ready {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready\n"))
		return
	}
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte("not ready\n"))
}

func (s *Server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	snap := s.provider()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(RenderPrometheus(snap)))
}

// RenderPrometheus renders a Snapshot in standard Prometheus text exposition format.
func RenderPrometheus(snap Snapshot) string {
	readyVal := 0
	if snap.Ready {
		readyVal = 1
	}
	var sb strings.Builder
	sb.WriteString("# HELP basewire_ready 1 when dataplane and CNI conflist are ready, 0 otherwise.\n")
	sb.WriteString("# TYPE basewire_ready gauge\n")
	fmt.Fprintf(&sb, "basewire_ready %d\n", readyVal)

	sb.WriteString("# HELP basewire_peers_total Number of remote VXLAN overlay peers currently programmed.\n")
	sb.WriteString("# TYPE basewire_peers_total gauge\n")
	fmt.Fprintf(&sb, "basewire_peers_total %d\n", snap.PeersTotal)

	sb.WriteString("# HELP basewire_ipam_allocated Number of local pod IPv4 addresses currently allocated.\n")
	sb.WriteString("# TYPE basewire_ipam_allocated gauge\n")
	fmt.Fprintf(&sb, "basewire_ipam_allocated %d\n", snap.IPAMAllocated)

	sb.WriteString("# HELP basewire_ipam_capacity Total usable local pod IPv4 addresses in node CIDR.\n")
	sb.WriteString("# TYPE basewire_ipam_capacity gauge\n")
	fmt.Fprintf(&sb, "basewire_ipam_capacity %d\n", snap.IPAMCapacity)

	sb.WriteString("# HELP basewire_ipam_orphans_reclaimed_total Cumulative count of leaked IPAM entries reclaimed during kernel reconciliation.\n")
	sb.WriteString("# TYPE basewire_ipam_orphans_reclaimed_total counter\n")
	fmt.Fprintf(&sb, "basewire_ipam_orphans_reclaimed_total %d\n", snap.IPAMOrphansReclaimedTotal)

	sb.WriteString("# HELP basewire_netpol_policies_total Total NetworkPolicy objects observed in the cluster.\n")
	sb.WriteString("# TYPE basewire_netpol_policies_total gauge\n")
	fmt.Fprintf(&sb, "basewire_netpol_policies_total %d\n", snap.NetPolPoliciesTotal)

	sb.WriteString("# HELP basewire_netpol_local_pods_enforced Number of local pods currently governed by NetworkPolicy rules.\n")
	sb.WriteString("# TYPE basewire_netpol_local_pods_enforced gauge\n")
	fmt.Fprintf(&sb, "basewire_netpol_local_pods_enforced %d\n", snap.NetPolLocalPodsEnforced)

	sb.WriteString("# HELP basewire_netpol_reconcile_duration_seconds Duration of the most recent NetworkPolicy nftables reconciliation.\n")
	sb.WriteString("# TYPE basewire_netpol_reconcile_duration_seconds gauge\n")
	fmt.Fprintf(&sb, "basewire_netpol_reconcile_duration_seconds %.6f\n", snap.NetPolReconcileDurationSec)

	sb.WriteString("# HELP basewire_watch_reconnects_total Cumulative number of Kubernetes Watch reconnects across reflectors.\n")
	sb.WriteString("# TYPE basewire_watch_reconnects_total counter\n")
	fmt.Fprintf(&sb, "basewire_watch_reconnects_total %d\n", snap.WatchReconnectsTotal)

	sb.WriteString("# HELP basewire_k8s_cert_reloads_total Cumulative number of Kubernetes client TLS/token credential reloads.\n")
	sb.WriteString("# TYPE basewire_k8s_cert_reloads_total counter\n")
	fmt.Fprintf(&sb, "basewire_k8s_cert_reloads_total %d\n", snap.K8sCertReloadsTotal)

	sb.WriteString("# HELP basewire_cni_ops_total Cumulative CNI plugin ADD/DEL invocations by command and outcome.\n")
	sb.WriteString("# TYPE basewire_cni_ops_total counter\n")
	fmt.Fprintf(&sb, "basewire_cni_ops_total{cmd=\"ADD\",result=\"ok\"} %d\n", snap.CNIAddOK)
	fmt.Fprintf(&sb, "basewire_cni_ops_total{cmd=\"ADD\",result=\"error\"} %d\n", snap.CNIAddErr)
	fmt.Fprintf(&sb, "basewire_cni_ops_total{cmd=\"DEL\",result=\"ok\"} %d\n", snap.CNIDelOK)
	fmt.Fprintf(&sb, "basewire_cni_ops_total{cmd=\"DEL\",result=\"error\"} %d\n", snap.CNIDelErr)

	return sb.String()
}
