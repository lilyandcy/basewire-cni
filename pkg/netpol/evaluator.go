package netpol

import (
	"fmt"
	"net"
	"sort"
	"strings"

	"github.com/seguler/basewire-cni/pkg/k8s"
)

// State is a point-in-time snapshot of cluster objects needed to evaluate local NetworkPolicies.
type State struct {
	LocalNodeName string
	HostIPs       []string
	Pods          []k8s.Pod
	Namespaces    map[string]k8s.Namespace
	Policies      []k8s.NetworkPolicy
}

// PortRule is a normalized L4 protocol + port or port range.
type PortRule struct {
	Proto   string // "tcp", "udp", "sctp"
	Port    int
	EndPort int // >= Port
}

// IPBlockSpec is a normalized IPv4 CIDR with optional except CIDRs.
type IPBlockSpec struct {
	CIDR   string
	Except []string
}

// RuleAllow is one unioned allow clause for a pod's ingress or egress chain.
type RuleAllow struct {
	AllowAllPeers bool
	PeerIPs       []string
	IPBlocks      []IPBlockSpec
	AllowAllPorts bool
	Ports         []PortRule
}

// PodPolicyPlan holds the compiled ingress/egress enforcement plan for one local pod.
type PodPolicyPlan struct {
	PodIP           string
	PodKey          string
	IngressEnforced bool
	IngressRules    []RuleAllow
	EgressEnforced  bool
	EgressRules     []RuleAllow
}

// EvaluatedPlan is the complete node-local NetworkPolicy evaluation output.
type EvaluatedPlan struct {
	HostIPs          []string
	LocalPods        []PodPolicyPlan
	EnforcedPodCount int
	PolicyCount      int
}

// Evaluate computes the local-pod-only L3/L4 NetworkPolicy plan from a cluster snapshot.
func Evaluate(st State) *EvaluatedPlan {
	hostIPs := dedupeSortedIPv4(st.HostIPs)
	plan := &EvaluatedPlan{
		HostIPs:     hostIPs,
		PolicyCount: len(st.Policies),
	}
	if len(st.Policies) == 0 {
		return plan
	}

	activePods := make([]k8s.Pod, 0, len(st.Pods))
	podsByNS := make(map[string][]k8s.Pod, len(st.Namespaces)+1)
	var localPods []k8s.Pod
	for _, p := range st.Pods {
		if !isEnforceablePod(p) {
			continue
		}
		activePods = append(activePods, p)
		podsByNS[p.Metadata.Namespace] = append(podsByNS[p.Metadata.Namespace], p)
		if p.Spec.NodeName == st.LocalNodeName {
			localPods = append(localPods, p)
		}
	}
	if len(localPods) == 0 {
		return plan
	}

	type cachedPeers struct {
		allowAll bool
		peerIPs  []string
		blocks   []IPBlockSpec
		empty    bool
	}
	type indexedPolicy struct {
		pol          k8s.NetworkPolicy
		ingressPeers []cachedPeers
		ingressReady []bool
		egressRules  [][]RuleAllow
		egressReady  []bool
	}

	policiesByNS := make(map[string][]*indexedPolicy)
	for _, pol := range st.Policies {
		ip := &indexedPolicy{
			pol:          pol,
			ingressPeers: make([]cachedPeers, len(pol.Spec.Ingress)),
			ingressReady: make([]bool, len(pol.Spec.Ingress)),
			egressRules:  make([][]RuleAllow, len(pol.Spec.Egress)),
			egressReady:  make([]bool, len(pol.Spec.Egress)),
		}
		policiesByNS[pol.Metadata.Namespace] = append(policiesByNS[pol.Metadata.Namespace], ip)
	}

	sort.Slice(localPods, func(i, j int) bool {
		if localPods[i].Status.PodIP != localPods[j].Status.PodIP {
			return localPods[i].Status.PodIP < localPods[j].Status.PodIP
		}
		return localPods[i].Metadata.Name < localPods[j].Metadata.Name
	})

	for _, pod := range localPods {
		nsPolicies := policiesByNS[pod.Metadata.Namespace]
		if len(nsPolicies) == 0 {
			continue
		}

		podPlan := PodPolicyPlan{
			PodIP:  pod.Status.PodIP,
			PodKey: pod.Metadata.Namespace + "/" + pod.Metadata.Name,
		}

		for _, ipol := range nsPolicies {
			pol := ipol.pol
			if !MatchesSelector(&pol.Spec.PodSelector, pod.Metadata.Labels) {
				continue
			}
			appliesIngress, appliesEgress := effectivePolicyTypes(pol.Spec)
			if appliesIngress {
				podPlan.IngressEnforced = true
				for idx, rule := range pol.Spec.Ingress {
					if !ipol.ingressReady[idx] {
						cp := cachedPeers{}
						if len(rule.From) == 0 {
							cp.allowAll = true
						} else {
							peerPods, blocks := matchPeersIndexed(pol.Metadata.Namespace, rule.From, podsByNS, st.Namespaces)
							cp.peerIPs = extractSortedPodIPs(peerPods)
							cp.blocks = blocks
							cp.empty = len(cp.peerIPs) == 0 && len(cp.blocks) == 0
						}
						ipol.ingressPeers[idx] = cp
						ipol.ingressReady[idx] = true
					}
					cp := ipol.ingressPeers[idx]
					if cp.empty {
						continue
					}
					ra := RuleAllow{
						AllowAllPeers: cp.allowAll,
						PeerIPs:       cp.peerIPs,
						IPBlocks:      cp.blocks,
					}
					if len(rule.Ports) == 0 {
						ra.AllowAllPorts = true
					} else {
						ports := resolvePortsForPod(rule.Ports, &pod)
						if len(ports) == 0 {
							continue
						}
						ra.Ports = ports
					}
					podPlan.IngressRules = append(podPlan.IngressRules, ra)
				}
			}
			if appliesEgress {
				podPlan.EgressEnforced = true
				for idx, rule := range pol.Spec.Egress {
					if !ipol.egressReady[idx] {
						ipol.egressRules[idx] = compileEgressRule(pol.Metadata.Namespace, rule, activePods, podsByNS, st.Namespaces)
						ipol.egressReady[idx] = true
					}
					podPlan.EgressRules = append(podPlan.EgressRules, ipol.egressRules[idx]...)
				}
			}
		}

		if podPlan.IngressEnforced || podPlan.EgressEnforced {
			plan.LocalPods = append(plan.LocalPods, podPlan)
			plan.EnforcedPodCount++
		}
	}

	return plan
}

func isEnforceablePod(p k8s.Pod) bool {
	if p.Spec.HostNetwork {
		return false
	}
	if p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed" {
		return false
	}
	ip := net.ParseIP(p.Status.PodIP)
	return ip != nil && ip.To4() != nil
}

// effectivePolicyTypes implements Kubernetes NetworkPolicy policyTypes defaulting:
// if omitted, Ingress is always enabled, and Egress is enabled only if spec.egress is non-empty.
func effectivePolicyTypes(spec k8s.NetworkPolicySpec) (ingress, egress bool) {
	if len(spec.PolicyTypes) == 0 {
		return true, len(spec.Egress) > 0
	}
	for _, pt := range spec.PolicyTypes {
		switch pt {
		case "Ingress":
			ingress = true
		case "Egress":
			egress = true
		}
	}
	return ingress, egress
}

func compileEgressRule(policyNS string, rule k8s.NetworkPolicyEgressRule, allPods []k8s.Pod, podsByNS map[string][]k8s.Pod, namespaces map[string]k8s.Namespace) []RuleAllow {
	var numericSpecs []k8s.NetworkPolicyPort
	var namedSpecs []k8s.NetworkPolicyPort
	for _, p := range rule.Ports {
		if p.Port != nil && p.Port.IsString {
			namedSpecs = append(namedSpecs, p)
		} else {
			numericSpecs = append(numericSpecs, p)
		}
	}

	allowAllPeers := len(rule.To) == 0
	var peerPods []k8s.Pod
	var blocks []IPBlockSpec
	if allowAllPeers {
		peerPods = allPods
	} else {
		peerPods, blocks = matchPeersIndexed(policyNS, rule.To, podsByNS, namespaces)
	}

	if len(rule.Ports) == 0 {
		if allowAllPeers {
			return []RuleAllow{{AllowAllPeers: true, AllowAllPorts: true}}
		}
		ips := extractSortedPodIPs(peerPods)
		if len(ips) == 0 && len(blocks) == 0 {
			return nil
		}
		return []RuleAllow{{PeerIPs: ips, IPBlocks: blocks, AllowAllPorts: true}}
	}

	var out []RuleAllow

	if len(numericSpecs) > 0 {
		numPorts := resolvePortsForPod(numericSpecs, nil)
		if len(numPorts) > 0 {
			if allowAllPeers {
				out = append(out, RuleAllow{AllowAllPeers: true, Ports: numPorts})
			} else {
				ips := extractSortedPodIPs(peerPods)
				if len(ips) > 0 || len(blocks) > 0 {
					out = append(out, RuleAllow{PeerIPs: ips, IPBlocks: blocks, Ports: numPorts})
				}
			}
		}
	}

	if len(namedSpecs) > 0 && len(peerPods) > 0 {
		byPort := make(map[PortRule][]string)
		for _, peer := range peerPods {
			resolved := resolvePortsForPod(namedSpecs, &peer)
			for _, pr := range resolved {
				byPort[pr] = append(byPort[pr], peer.Status.PodIP)
			}
		}
		var keys []PortRule
		for pr := range byPort {
			keys = append(keys, pr)
		}
		sortPortRules(keys)
		for _, pr := range keys {
			ips := dedupeSortedIPv4(byPort[pr])
			if len(ips) > 0 {
				out = append(out, RuleAllow{
					PeerIPs: ips,
					Ports:   []PortRule{pr},
				})
			}
		}
	}

	return out
}

func matchPeersIndexed(policyNS string, peers []k8s.NetworkPolicyPeer, podsByNS map[string][]k8s.Pod, namespaces map[string]k8s.Namespace) ([]k8s.Pod, []IPBlockSpec) {
	matchedPodMap := make(map[string]k8s.Pod)
	var blocks []IPBlockSpec

	for _, peer := range peers {
		if peer.IPBlock != nil {
			if blk, ok := normalizeIPBlock(peer.IPBlock); ok {
				blocks = append(blocks, blk)
			}
			continue
		}
		if peer.PodSelector == nil && peer.NamespaceSelector == nil {
			continue
		}

		if peer.NamespaceSelector == nil {
			for _, p := range podsByNS[policyNS] {
				if peer.PodSelector != nil && !MatchesSelector(peer.PodSelector, p.Metadata.Labels) {
					continue
				}
				matchedPodMap[p.Metadata.Namespace+"/"+p.Metadata.Name] = p
			}
			continue
		}

		for nsName, nsPods := range podsByNS {
			ns, exists := namespaces[nsName]
			nsMatches := false
			if !exists {
				nsMatches = len(peer.NamespaceSelector.MatchLabels) == 0 && len(peer.NamespaceSelector.MatchExpressions) == 0
			} else {
				nsMatches = MatchesSelector(peer.NamespaceSelector, ns.Metadata.Labels)
			}
			if !nsMatches {
				continue
			}
			for _, p := range nsPods {
				if peer.PodSelector != nil && !MatchesSelector(peer.PodSelector, p.Metadata.Labels) {
					continue
				}
				matchedPodMap[p.Metadata.Namespace+"/"+p.Metadata.Name] = p
			}
		}
	}

	pods := make([]k8s.Pod, 0, len(matchedPodMap))
	for _, p := range matchedPodMap {
		pods = append(pods, p)
	}
	sort.Slice(pods, func(i, j int) bool {
		if pods[i].Status.PodIP != pods[j].Status.PodIP {
			return pods[i].Status.PodIP < pods[j].Status.PodIP
		}
		return pods[i].Metadata.Name < pods[j].Metadata.Name
	})

	sort.Slice(blocks, func(i, j int) bool {
		if blocks[i].CIDR != blocks[j].CIDR {
			return blocks[i].CIDR < blocks[j].CIDR
		}
		return strings.Join(blocks[i].Except, ",") < strings.Join(blocks[j].Except, ",")
	})
	return pods, blocks
}

func normalizeIPBlock(b *k8s.IPBlock) (IPBlockSpec, bool) {
	_, cidrNet, err := net.ParseCIDR(strings.TrimSpace(b.CIDR))
	if err != nil || cidrNet.IP.To4() == nil {
		return IPBlockSpec{}, false
	}
	var excepts []string
	seen := make(map[string]bool)
	for _, ex := range b.Except {
		_, exNet, err := net.ParseCIDR(strings.TrimSpace(ex))
		if err != nil || exNet.IP.To4() == nil {
			continue
		}
		s := exNet.String()
		if !seen[s] {
			seen[s] = true
			excepts = append(excepts, s)
		}
	}
	sort.Strings(excepts)
	return IPBlockSpec{CIDR: cidrNet.String(), Except: excepts}, true
}

func normalizeProto(raw string) string {
	p := strings.ToLower(strings.TrimSpace(raw))
	if p == "" {
		return "tcp"
	}
	switch p {
	case "tcp", "udp", "sctp":
		return p
	default:
		return ""
	}
}

func resolvePortsForPod(specs []k8s.NetworkPolicyPort, targetPod *k8s.Pod) []PortRule {
	seen := make(map[PortRule]bool)
	var out []PortRule

	add := func(pr PortRule) {
		if !seen[pr] {
			seen[pr] = true
			out = append(out, pr)
		}
	}

	for _, s := range specs {
		proto := normalizeProto(s.Protocol)
		if proto == "" {
			continue
		}
		if s.Port == nil {
			add(PortRule{Proto: proto, Port: 0, EndPort: 0})
			continue
		}
		if s.Port.IsString {
			if targetPod == nil {
				continue
			}
			for _, c := range targetPod.Spec.Containers {
				for _, cp := range c.Ports {
					if cp.Name != s.Port.StrVal || cp.ContainerPort <= 0 || cp.ContainerPort > 65535 {
						continue
					}
					cProto := normalizeProto(cp.Protocol)
					if cProto != proto {
						continue
					}
					add(PortRule{Proto: proto, Port: cp.ContainerPort, EndPort: cp.ContainerPort})
				}
			}
			continue
		}

		portNum := s.Port.IntVal
		if portNum < 1 || portNum > 65535 {
			continue
		}
		endPort := portNum
		if s.EndPort != nil && *s.EndPort >= portNum && *s.EndPort <= 65535 {
			endPort = *s.EndPort
		}
		add(PortRule{Proto: proto, Port: portNum, EndPort: endPort})
	}

	sortPortRules(out)
	return out
}

func sortPortRules(rules []PortRule) {
	sort.Slice(rules, func(i, j int) bool {
		if rules[i].Proto != rules[j].Proto {
			return rules[i].Proto < rules[j].Proto
		}
		if rules[i].Port != rules[j].Port {
			return rules[i].Port < rules[j].Port
		}
		return rules[i].EndPort < rules[j].EndPort
	})
}

func extractSortedPodIPs(pods []k8s.Pod) []string {
	ips := make([]string, 0, len(pods))
	for _, p := range pods {
		ips = append(ips, p.Status.PodIP)
	}
	return dedupeSortedIPv4(ips)
}

func dedupeSortedIPv4(raw []string) []string {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		ip := net.ParseIP(strings.TrimSpace(s))
		if ip == nil || ip.To4() == nil {
			continue
		}
		norm := ip.To4().String()
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	sort.Strings(out)
	return out
}

func formatPortClauses(ra RuleAllow) []string {
	if ra.AllowAllPorts {
		return []string{""}
	}

	byProtoSingles := make(map[string][]int)
	var ranges []PortRule
	var protoOnly []string
	protoOnlySeen := make(map[string]bool)

	for _, pr := range ra.Ports {
		if pr.Port == 0 {
			if !protoOnlySeen[pr.Proto] {
				protoOnlySeen[pr.Proto] = true
				protoOnly = append(protoOnly, pr.Proto)
			}
			continue
		}
		if pr.EndPort > pr.Port {
			ranges = append(ranges, pr)
			continue
		}
		byProtoSingles[pr.Proto] = append(byProtoSingles[pr.Proto], pr.Port)
	}

	var clauses []string

	sort.Strings(protoOnly)
	for _, proto := range protoOnly {
		clauses = append(clauses, fmt.Sprintf("meta l4proto %s", proto))
	}

	protos := make([]string, 0, len(byProtoSingles))
	for p := range byProtoSingles {
		if protoOnlySeen[p] {
			continue
		}
		protos = append(protos, p)
	}
	sort.Strings(protos)
	for _, proto := range protos {
		ports := byProtoSingles[proto]
		sort.Ints(ports)
		if len(ports) == 1 {
			clauses = append(clauses, fmt.Sprintf("%s dport %d", proto, ports[0]))
		} else {
			parts := make([]string, len(ports))
			for i, p := range ports {
				parts[i] = fmt.Sprintf("%d", p)
			}
			clauses = append(clauses, fmt.Sprintf("%s dport { %s }", proto, strings.Join(parts, ", ")))
		}
	}

	sortPortRules(ranges)
	for _, r := range ranges {
		if protoOnlySeen[r.Proto] {
			continue
		}
		clauses = append(clauses, fmt.Sprintf("%s dport %d-%d", r.Proto, r.Port, r.EndPort))
	}

	return clauses
}
