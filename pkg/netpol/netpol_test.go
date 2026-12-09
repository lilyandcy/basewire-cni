package netpol

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/seguler/basewire-cni/pkg/k8s"
)

func intPort(p int) *k8s.IntOrString {
	return &k8s.IntOrString{IntVal: p}
}

func strPort(s string) *k8s.IntOrString {
	return &k8s.IntOrString{IsString: true, StrVal: s}
}

func intPtr(v int) *int { return &v }

func TestMatchesSelectorOperators(t *testing.T) {
	labels := map[string]string{"app": "web", "tier": "frontend", "env": "prod"}

	if !MatchesSelector(&k8s.LabelSelector{}, labels) {
		t.Fatal("empty selector {} must match all")
	}
	if MatchesSelector(nil, labels) {
		t.Fatal("nil selector must not match")
	}
	if !MatchesSelector(&k8s.LabelSelector{
		MatchLabels: map[string]string{"app": "web"},
		MatchExpressions: []k8s.LabelSelectorRequirement{
			{Key: "tier", Operator: "In", Values: []string{"frontend", "edge"}},
			{Key: "env", Operator: "NotIn", Values: []string{"dev", "staging"}},
			{Key: "app", Operator: "Exists"},
			{Key: "canary", Operator: "DoesNotExist"},
		},
	}, labels) {
		t.Fatal("expected compound MatchLabels + MatchExpressions to match")
	}
	if MatchesSelector(&k8s.LabelSelector{
		MatchExpressions: []k8s.LabelSelectorRequirement{
			{Key: "env", Operator: "NotIn", Values: []string{"prod"}},
		},
	}, labels) {
		t.Fatal("expected NotIn matching value to return false")
	}
}

func TestEvaluateAndRenderFullKubernetesNetworkPolicySemantics(t *testing.T) {
	namespaces := map[string]k8s.Namespace{
		"app":  {Metadata: k8s.ObjectMeta{Name: "app", Labels: map[string]string{"kubernetes.io/metadata.name": "app", "team": "core"}}},
		"mgmt": {Metadata: k8s.ObjectMeta{Name: "mgmt", Labels: map[string]string{"kubernetes.io/metadata.name": "mgmt", "role": "ops"}}},
	}

	pods := []k8s.Pod{
		// Local pod 1: web (selected by ingress + egress policies)
		{
			Metadata: k8s.ObjectMeta{Name: "web-1", Namespace: "app", Labels: map[string]string{"app": "web"}},
			Spec: k8s.PodSpec{
				NodeName: "node-1",
				Containers: []k8s.Container{{
					Name: "nginx",
					Ports: []k8s.ContainerPort{
						{Name: "http", ContainerPort: 8080, Protocol: "TCP"},
						{Name: "metrics", ContainerPort: 9090, Protocol: "TCP"},
					},
				}},
			},
			Status: k8s.PodStatus{PodIP: "10.244.0.10", Phase: "Running"},
		},
		// Local pod 2: unselected pod -> MUST remain default-allow (not in vmap)
		{
			Metadata: k8s.ObjectMeta{Name: "unselected", Namespace: "app", Labels: map[string]string{"app": "batch"}},
			Spec:     k8s.PodSpec{NodeName: "node-1"},
			Status:   k8s.PodStatus{PodIP: "10.244.0.11", Phase: "Running"},
		},
		// Local pod 3: default-deny-all pod
		{
			Metadata: k8s.ObjectMeta{Name: "locked", Namespace: "app", Labels: map[string]string{"app": "locked"}},
			Spec:     k8s.PodSpec{NodeName: "node-1"},
			Status:   k8s.PodStatus{PodIP: "10.244.0.12", Phase: "Running"},
		},
		// Remote pod in same namespace: client (allowed by podSelector)
		{
			Metadata: k8s.ObjectMeta{Name: "client-1", Namespace: "app", Labels: map[string]string{"app": "client"}},
			Spec:     k8s.PodSpec{NodeName: "node-2"},
			Status:   k8s.PodStatus{PodIP: "10.244.1.20", Phase: "Running"},
		},
		// Remote pod in mgmt namespace with role=ops & label scraper=true (ANDed namespace+pod selector)
		{
			Metadata: k8s.ObjectMeta{Name: "prom-1", Namespace: "mgmt", Labels: map[string]string{"scraper": "true"}},
			Spec: k8s.PodSpec{
				NodeName: "node-2",
				Containers: []k8s.Container{{
					Name:  "prom",
					Ports: []k8s.ContainerPort{{Name: "api", ContainerPort: 9100, Protocol: "TCP"}},
				}},
			},
			Status: k8s.PodStatus{PodIP: "10.244.1.30", Phase: "Running"},
		},
		// Remote pod in mgmt namespace WITHOUT scraper=true (must NOT match combined selector)
		{
			Metadata: k8s.ObjectMeta{Name: "other-ops", Namespace: "mgmt", Labels: map[string]string{"scraper": "false"}},
			Spec:     k8s.PodSpec{NodeName: "node-2"},
			Status:   k8s.PodStatus{PodIP: "10.244.1.31", Phase: "Running"},
		},
		// Remote target DB pods with DIFFERENT container port numbers for the same named port "db"
		{
			Metadata: k8s.ObjectMeta{Name: "db-a", Namespace: "app", Labels: map[string]string{"app": "db"}},
			Spec: k8s.PodSpec{
				NodeName:   "node-2",
				Containers: []k8s.Container{{Name: "db", Ports: []k8s.ContainerPort{{Name: "db", ContainerPort: 5432, Protocol: "TCP"}}}},
			},
			Status: k8s.PodStatus{PodIP: "10.244.1.40", Phase: "Running"},
		},
		{
			Metadata: k8s.ObjectMeta{Name: "db-b", Namespace: "app", Labels: map[string]string{"app": "db"}},
			Spec: k8s.PodSpec{
				NodeName:   "node-2",
				Containers: []k8s.Container{{Name: "db", Ports: []k8s.ContainerPort{{Name: "db", ContainerPort: 5433, Protocol: "TCP"}}}},
			},
			Status: k8s.PodStatus{PodIP: "10.244.1.41", Phase: "Running"},
		},
		// HostNetwork pod on node-1 -> MUST be ignored by NetworkPolicy
		{
			Metadata: k8s.ObjectMeta{Name: "kube-proxy", Namespace: "app", Labels: map[string]string{"app": "locked"}},
			Spec:     k8s.PodSpec{NodeName: "node-1", HostNetwork: true},
			Status:   k8s.PodStatus{PodIP: "10.224.0.4", Phase: "Running"},
		},
	}

	policies := []k8s.NetworkPolicy{
		// Policy 1: web ingress from client-1 on named port "http" (resolves to 8080) + endPort range 8100-8110,
		// AND from mgmt/scraper=true on named port "metrics" (9090).
		// PolicyTypes omitted -> Ingress defaulted to true, Egress false (egress empty).
		{
			Metadata: k8s.ObjectMeta{Name: "web-ingress-1", Namespace: "app"},
			Spec: k8s.NetworkPolicySpec{
				PodSelector: k8s.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
				Ingress: []k8s.NetworkPolicyIngressRule{
					{
						From: []k8s.NetworkPolicyPeer{
							{PodSelector: &k8s.LabelSelector{MatchLabels: map[string]string{"app": "client"}}},
						},
						Ports: []k8s.NetworkPolicyPort{
							{Protocol: "TCP", Port: strPort("http")},
							{Protocol: "TCP", Port: intPort(8100), EndPort: intPtr(8110)},
						},
					},
					{
						From: []k8s.NetworkPolicyPeer{
							{
								NamespaceSelector: &k8s.LabelSelector{MatchLabels: map[string]string{"role": "ops"}},
								PodSelector:       &k8s.LabelSelector{MatchLabels: map[string]string{"scraper": "true"}},
							},
						},
						Ports: []k8s.NetworkPolicyPort{
							{Protocol: "TCP", Port: strPort("metrics")},
						},
					},
				},
			},
		},
		// Policy 2 (multi-policy union on web): adds ipBlock ingress + egress to db named port + DNS + external CIDR with except.
		{
			Metadata: k8s.ObjectMeta{Name: "web-union-egress", Namespace: "app"},
			Spec: k8s.NetworkPolicySpec{
				PodSelector: k8s.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
				PolicyTypes: []string{"Ingress", "Egress"},
				Ingress: []k8s.NetworkPolicyIngressRule{
					{
						From: []k8s.NetworkPolicyPeer{
							{IPBlock: &k8s.IPBlock{CIDR: "192.168.0.0/16", Except: []string{"192.168.1.0/24", "192.168.2.0/24"}}},
						},
						Ports: []k8s.NetworkPolicyPort{{Protocol: "TCP", Port: intPort(443)}},
					},
				},
				Egress: []k8s.NetworkPolicyEgressRule{
					{
						To: []k8s.NetworkPolicyPeer{
							{PodSelector: &k8s.LabelSelector{MatchLabels: map[string]string{"app": "db"}}},
						},
						Ports: []k8s.NetworkPolicyPort{{Protocol: "TCP", Port: strPort("db")}},
					},
					{
						To:    []k8s.NetworkPolicyPeer{{IPBlock: &k8s.IPBlock{CIDR: "0.0.0.0/0", Except: []string{"169.254.169.254/32"}}}},
						Ports: []k8s.NetworkPolicyPort{{Protocol: "UDP", Port: intPort(53)}},
					},
				},
			},
		},
		// Policy 3: default deny both ingress & egress for app=locked.
		{
			Metadata: k8s.ObjectMeta{Name: "locked-deny-all", Namespace: "app"},
			Spec: k8s.NetworkPolicySpec{
				PodSelector: k8s.LabelSelector{MatchLabels: map[string]string{"app": "locked"}},
				PolicyTypes: []string{"Ingress", "Egress"},
			},
		},
	}

	plan := Evaluate(State{
		LocalNodeName: "node-1",
		HostIPs:       []string{"10.224.0.4", "10.244.0.1"},
		Pods:          pods,
		Namespaces:    namespaces,
		Policies:      policies,
	})

	// Only web-1 (10.244.0.10) and locked (10.244.0.12) should be enforced locally; unselected & hostNetwork pods excluded.
	if plan.EnforcedPodCount != 2 {
		t.Fatalf("expected 2 enforced local pods, got %d (%+v)", plan.EnforcedPodCount, plan.LocalPods)
	}

	ruleset := RenderRuleset(plan)
	// Determinism check: rendering twice produces identical bytes.
	if ruleset != RenderRuleset(plan) {
		t.Fatal("RenderRuleset is not deterministic")
	}

	mustContain := []string{
		"table ip basewire_netpol {",
		"type filter hook forward priority filter + 10; policy accept;",
		"ct state established,related accept",
		"10.244.0.10 : jump in_0",
		"10.244.0.12 : jump in_1",
		"10.244.0.10 : jump out_0",
		"10.244.0.12 : jump out_1",
		// Host kubelet probe allow in ingress chains
		"ip saddr { 10.224.0.4, 10.244.0.1 } return",
		// Named port "http" resolved to 8080 + endPort 8100-8110
		"ip saddr 10.244.1.20 tcp dport 8080 return",
		"ip saddr 10.244.1.20 tcp dport 8100-8110 return",
		// Combined namespace+pod selector matched prom-1 (10.244.1.30) on metrics=9090
		"ip saddr 10.244.1.30 tcp dport 9090 return",
		// Multi-policy union ipBlock + multiple excepts
		"ip saddr 192.168.0.0/16 ip saddr != 192.168.1.0/24 ip saddr != 192.168.2.0/24 tcp dport 443 return",
		// Egress named port "db" resolved per destination pod (5432 on db-a, 5433 on db-b)
		"ip daddr 10.244.1.40 tcp dport 5432 return",
		"ip daddr 10.244.1.41 tcp dport 5433 return",
		// Egress ipBlock excluding IMDS
		"ip daddr 0.0.0.0/0 ip daddr != 169.254.169.254/32 udp dport 53 return",
		// Input chain enforces egress on pod->host traffic
		"type filter hook input priority filter + 10; policy accept;",
	}
	for _, want := range mustContain {
		if !strings.Contains(ruleset, want) {
			t.Fatalf("missing %q in rendered nftables ruleset:\n%s", want, ruleset)
		}
	}

	mustNotContain := []string{
		"10.244.0.11", // unselected pod remains default-allow
		"10.244.1.31", // other-ops pod did not match combined selector
	}
	for _, bad := range mustNotContain {
		if strings.Contains(ruleset, bad) {
			t.Fatalf("unexpected %q in rendered nftables ruleset:\n%s", bad, ruleset)
		}
	}
}

type fakeApplier struct {
	mu       sync.Mutex
	calls    int
	rulesets []string
}

func (f *fakeApplier) ApplyNetPolRuleset(ruleset string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.rulesets = append(f.rulesets, ruleset)
	return nil
}

func TestControllerDebounceAndHashDeduplication(t *testing.T) {
	applier := &fakeApplier{}
	ctrl := NewController("node-1", []string{"10.224.0.4"}, applier, 30*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ctrl.Run(ctx)

	// Burst of 20 pod upserts should coalesce into ~1 nft apply.
	ctrl.UpsertPolicy(k8s.NetworkPolicy{
		Metadata: k8s.ObjectMeta{Name: "deny", Namespace: "default"},
		Spec:     k8s.NetworkPolicySpec{PolicyTypes: []string{"Ingress"}},
	})
	for i := 0; i < 20; i++ {
		ctrl.UpsertPod(k8s.Pod{
			Metadata: k8s.ObjectMeta{Name: "p", Namespace: "default"},
			Spec:     k8s.PodSpec{NodeName: "node-1"},
			Status:   k8s.PodStatus{PodIP: "10.244.0.2"},
		})
	}

	time.Sleep(120 * time.Millisecond)

	applier.mu.Lock()
	callsAfterBurst := applier.calls
	applier.mu.Unlock()
	if callsAfterBurst != 1 {
		t.Fatalf("expected 1 debounced nft apply for identical burst, got %d", callsAfterBurst)
	}

	// Updating an unrelated pod on another node with no matching selector should NOT invoke nft again.
	ctrl.UpsertPod(k8s.Pod{
		Metadata: k8s.ObjectMeta{Name: "other", Namespace: "kube-system"},
		Spec:     k8s.PodSpec{NodeName: "node-9"},
		Status:   k8s.PodStatus{PodIP: "10.244.9.5"},
	})
	time.Sleep(80 * time.Millisecond)

	applier.mu.Lock()
	callsAfterUnrelated := applier.calls
	applier.mu.Unlock()
	if callsAfterUnrelated != 1 {
		t.Fatalf("expected hash deduplication to skip unchanged nft apply, got %d calls", callsAfterUnrelated)
	}

	// Deleting the policy removes enforcement cleanly (empty table delete).
	ctrl.DeletePolicy(k8s.NetworkPolicy{Metadata: k8s.ObjectMeta{Name: "deny", Namespace: "default"}})
	time.Sleep(80 * time.Millisecond)

	applier.mu.Lock()
	last := applier.rulesets[len(applier.rulesets)-1]
	applier.mu.Unlock()
	if !strings.Contains(last, "delete table ip basewire_netpol") || strings.Contains(last, "chain forward") {
		t.Fatalf("expected empty table deletion when last policy deleted, got:\n%s", last)
	}
}
