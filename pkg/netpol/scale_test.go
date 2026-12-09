package netpol

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/seguler/basewire-cni/pkg/k8s"
)

// buildScaleState constructs a deterministic large-cluster NetworkPolicy snapshot:
//   - 10 namespaces (ns-0 .. ns-9)
//   - 1,000 running pods across 20 nodes (50 local pods on node-0, 5 per namespace)
//   - 200 NetworkPolicies (20 per namespace): mix of same-namespace podSelector,
//     cross-namespace namespaceSelector+podSelector, ipBlock+except, endPort ranges,
//     and named container ports.
func buildScaleState() State {
	const (
		numNS         = 10
		totalPods     = 1000
		localPods     = 50
		policiesPerNS = 20 // 200 policies total
	)

	namespaces := make(map[string]k8s.Namespace, numNS)
	for nsIdx := 0; nsIdx < numNS; nsIdx++ {
		name := fmt.Sprintf("ns-%d", nsIdx)
		namespaces[name] = k8s.Namespace{
			Metadata: k8s.ObjectMeta{
				Name: name,
				Labels: map[string]string{
					"kubernetes.io/metadata.name": name,
					"tenant":                      fmt.Sprintf("team-%d", nsIdx%4),
					"env":                         "prod",
				},
			},
		}
	}

	pods := make([]k8s.Pod, 0, totalPods)
	tiers := []string{"frontend", "api", "worker", "cache", "db"}
	for i := 0; i < totalPods; i++ {
		nsIdx := i % numNS
		tier := tiers[(i/numNS)%len(tiers)]
		nodeIdx := 0
		if i >= localPods {
			nodeIdx = 1 + ((i - localPods) % 19)
		}
		ipThird := i / 250
		ipFourth := (i % 250) + 2

		pods = append(pods, k8s.Pod{
			Metadata: k8s.ObjectMeta{
				Name:      fmt.Sprintf("pod-%04d", i),
				Namespace: fmt.Sprintf("ns-%d", nsIdx),
				Labels: map[string]string{
					"app":  fmt.Sprintf("svc-%d", (i/numNS)%10),
					"tier": tier,
				},
			},
			Spec: k8s.PodSpec{
				NodeName: fmt.Sprintf("node-%d", nodeIdx),
				Containers: []k8s.Container{{
					Name: "app",
					Ports: []k8s.ContainerPort{
						{Name: "http", ContainerPort: 8080, Protocol: "TCP"},
						{Name: "metrics", ContainerPort: 9090, Protocol: "TCP"},
					},
				}},
			},
			Status: k8s.PodStatus{
				PodIP: fmt.Sprintf("10.244.%d.%d", ipThird, ipFourth),
				Phase: "Running",
			},
		})
	}

	policies := make([]k8s.NetworkPolicy, 0, numNS*policiesPerNS)
	endPort8090 := 8090
	for nsIdx := 0; nsIdx < numNS; nsIdx++ {
		nsName := fmt.Sprintf("ns-%d", nsIdx)
		peerNS := fmt.Sprintf("ns-%d", (nsIdx+1)%numNS)
		for pIdx := 0; pIdx < policiesPerNS; pIdx++ {
			tier := tiers[pIdx%len(tiers)]
			pol := k8s.NetworkPolicy{
				Metadata: k8s.ObjectMeta{
					Name:      fmt.Sprintf("pol-%02d", pIdx),
					Namespace: nsName,
				},
				Spec: k8s.NetworkPolicySpec{
					PodSelector: k8s.LabelSelector{
						MatchLabels: map[string]string{"tier": tier},
					},
					PolicyTypes: []string{"Ingress", "Egress"},
					Ingress: []k8s.NetworkPolicyIngressRule{
						{
							From: []k8s.NetworkPolicyPeer{
								{PodSelector: &k8s.LabelSelector{MatchLabels: map[string]string{"tier": tiers[(pIdx+1)%len(tiers)]}}},
								{
									NamespaceSelector: &k8s.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": peerNS}},
									PodSelector:       &k8s.LabelSelector{MatchLabels: map[string]string{"tier": "frontend"}},
								},
							},
							Ports: []k8s.NetworkPolicyPort{
								{Protocol: "TCP", Port: strPort("http")},
								{Protocol: "TCP", Port: intPort(8081), EndPort: &endPort8090},
							},
						},
					},
					Egress: []k8s.NetworkPolicyEgressRule{
						{
							To: []k8s.NetworkPolicyPeer{
								{PodSelector: &k8s.LabelSelector{MatchLabels: map[string]string{"tier": "db"}}},
								{IPBlock: &k8s.IPBlock{CIDR: "198.51.100.0/24", Except: []string{"198.51.100.128/25"}}},
							},
							Ports: []k8s.NetworkPolicyPort{
								{Protocol: "TCP", Port: intPort(5432)},
								{Protocol: "UDP", Port: intPort(53)},
							},
						},
					},
				},
			}
			policies = append(policies, pol)
		}
	}

	return State{
		LocalNodeName: "node-0",
		HostIPs:       []string{"10.224.0.4", "10.244.0.1"},
		Pods:          pods,
		Namespaces:    namespaces,
		Policies:      policies,
	}
}

func TestScaleNetworkPolicy50Local200Policies1000Pods(t *testing.T) {
	st := buildScaleState()

	start := time.Now()
	plan := Evaluate(st)
	ruleset := RenderRuleset(plan)
	dur := time.Since(start)

	if plan.PolicyCount != 200 {
		t.Fatalf("PolicyCount = %d, want 200", plan.PolicyCount)
	}
	if plan.EnforcedPodCount != 50 {
		t.Fatalf("EnforcedPodCount = %d, want 50", plan.EnforcedPodCount)
	}
	if !strings.Contains(ruleset, "table ip basewire_netpol {") ||
		!strings.Contains(ruleset, "ip daddr vmap {") ||
		!strings.Contains(ruleset, "ip saddr vmap {") ||
		!strings.Contains(ruleset, "chain in_49 {") ||
		!strings.Contains(ruleset, "chain out_49 {") {
		t.Fatalf("rendered ruleset missing expected chains/vmaps (len=%d)", len(ruleset))
	}
	// Determinism check: second render must be byte-identical.
	if ruleset2 := RenderRuleset(Evaluate(st)); ruleset != ruleset2 {
		t.Fatalf("non-deterministic ruleset rendering at scale")
	}
	if dur > 500*time.Millisecond {
		t.Fatalf("Evaluate+Render for 50 local pods / 200 policies / 1000 pods too slow: %v (want <500ms)", dur)
	}
}

func BenchmarkNetPolEvaluate50Local200Pol1000Pods(b *testing.B) {
	st := buildScaleState()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		plan := Evaluate(st)
		if plan.EnforcedPodCount != 50 {
			b.Fatalf("EnforcedPodCount = %d, want 50", plan.EnforcedPodCount)
		}
	}
}

func BenchmarkNetPolEvaluateAndRender50Local200Pol1000Pods(b *testing.B) {
	st := buildScaleState()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		plan := Evaluate(st)
		rs := RenderRuleset(plan)
		if len(rs) == 0 {
			b.Fatal("empty ruleset")
		}
	}
}
