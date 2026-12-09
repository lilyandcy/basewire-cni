package netpol

import (
	"fmt"
	"strings"
)

// RenderRuleset renders a deterministic atomic nftables script for table ip basewire_netpol.
//
// Design invariants:
//   - Dedicated table `ip basewire_netpol` never touches kube-proxy or basewire SNAT tables.
//   - Base chains use `priority filter + 10` so kube-proxy nftables DNAT in prerouting/output runs
//     first and forward sees resolved destination Pod IPs.
//   - Per-pod chains (`in_N`, `out_N`) end with `drop` and use `return` (NOT `accept`) on matched
//     allow rules so that when local Pod A (egress-enforced) talks to local Pod B (ingress-enforced),
//     BOTH `in_B` and `out_A` are evaluated.
//   - Host-originated traffic to local pods (kubelet probes / node traffic) is always allowed.
func RenderRuleset(plan *EvaluatedPlan) string {
	if plan == nil || plan.EnforcedPodCount == 0 {
		return "table ip basewire_netpol\ndelete table ip basewire_netpol\n"
	}

	var sb strings.Builder
	sb.WriteString("table ip basewire_netpol\n")
	sb.WriteString("delete table ip basewire_netpol\n")
	sb.WriteString("table ip basewire_netpol {\n")

	var ingressVmap []string
	var egressVmap []string

	for i, pod := range plan.LocalPods {
		if pod.IngressEnforced {
			chainName := fmt.Sprintf("in_%d", i)
			ingressVmap = append(ingressVmap, fmt.Sprintf("%s : jump %s", pod.PodIP, chainName))
			writePodChain(&sb, chainName, "saddr", plan.HostIPs, true, pod.IngressRules)
		}
		if pod.EgressEnforced {
			chainName := fmt.Sprintf("out_%d", i)
			egressVmap = append(egressVmap, fmt.Sprintf("%s : jump %s", pod.PodIP, chainName))
			writePodChain(&sb, chainName, "daddr", nil, false, pod.EgressRules)
		}
	}

	sb.WriteString("\tchain forward {\n")
	sb.WriteString("\t\ttype filter hook forward priority filter + 10; policy accept;\n")
	sb.WriteString("\t\tct state established,related accept\n")
	if len(ingressVmap) > 0 {
		sb.WriteString(fmt.Sprintf("\t\tip daddr vmap { %s }\n", strings.Join(ingressVmap, ", ")))
	}
	if len(egressVmap) > 0 {
		sb.WriteString(fmt.Sprintf("\t\tip saddr vmap { %s }\n", strings.Join(egressVmap, ", ")))
	}
	sb.WriteString("\t}\n")

	if len(egressVmap) > 0 {
		sb.WriteString("\tchain input {\n")
		sb.WriteString("\t\ttype filter hook input priority filter + 10; policy accept;\n")
		sb.WriteString("\t\tct state established,related accept\n")
		sb.WriteString(fmt.Sprintf("\t\tip saddr vmap { %s }\n", strings.Join(egressVmap, ", ")))
		sb.WriteString("\t}\n")
	}

	sb.WriteString("}\n")
	return sb.String()
}

func writePodChain(sb *strings.Builder, chainName, peerAddrField string, hostIPs []string, allowHost bool, rules []RuleAllow) {
	sb.WriteString(fmt.Sprintf("\tchain %s {\n", chainName))
	if allowHost && len(hostIPs) > 0 {
		if len(hostIPs) == 1 {
			sb.WriteString(fmt.Sprintf("\t\tip saddr %s return\n", hostIPs[0]))
		} else {
			sb.WriteString(fmt.Sprintf("\t\tip saddr { %s } return\n", strings.Join(hostIPs, ", ")))
		}
	}

	seenLines := make(map[string]bool)
	emit := func(line string) {
		if !seenLines[line] {
			seenLines[line] = true
			sb.WriteString("\t\t")
			sb.WriteString(line)
			sb.WriteByte('\n')
		}
	}

	for _, ra := range rules {
		portClauses := formatPortClauses(ra)
		if ra.AllowAllPeers {
			for _, pc := range portClauses {
				if pc == "" {
					emit("return")
				} else {
					emit(pc + " return")
				}
			}
			continue
		}

		if len(ra.PeerIPs) > 0 {
			var peerExpr string
			if len(ra.PeerIPs) == 1 {
				peerExpr = fmt.Sprintf("ip %s %s", peerAddrField, ra.PeerIPs[0])
			} else {
				peerExpr = fmt.Sprintf("ip %s { %s }", peerAddrField, strings.Join(ra.PeerIPs, ", "))
			}
			for _, pc := range portClauses {
				if pc == "" {
					emit(peerExpr + " return")
				} else {
					emit(peerExpr + " " + pc + " return")
				}
			}
		}

		for _, blk := range ra.IPBlocks {
			var blkExpr strings.Builder
			blkExpr.WriteString(fmt.Sprintf("ip %s %s", peerAddrField, blk.CIDR))
			for _, ex := range blk.Except {
				blkExpr.WriteString(fmt.Sprintf(" ip %s != %s", peerAddrField, ex))
			}
			base := blkExpr.String()
			for _, pc := range portClauses {
				if pc == "" {
					emit(base + " return")
				} else {
					emit(base + " " + pc + " return")
				}
			}
		}
	}

	sb.WriteString("\t\tdrop\n")
	sb.WriteString("\t}\n")
}
