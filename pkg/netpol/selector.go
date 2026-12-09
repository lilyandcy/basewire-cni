package netpol

import "github.com/seguler/basewire-cni/pkg/k8s"

// MatchesSelector evaluates a Kubernetes LabelSelector against a label map.
// A nil selector matches nothing (callers distinguish nil=omitted vs &LabelSelector{}=match-all).
func MatchesSelector(sel *k8s.LabelSelector, labels map[string]string) bool {
	if sel == nil {
		return false
	}
	for k, want := range sel.MatchLabels {
		if got, ok := labels[k]; !ok || got != want {
			return false
		}
	}
	for _, expr := range sel.MatchExpressions {
		val, exists := labels[expr.Key]
		switch expr.Operator {
		case "In":
			if !exists || !containsStr(expr.Values, val) {
				return false
			}
		case "NotIn":
			if exists && containsStr(expr.Values, val) {
				return false
			}
		case "Exists":
			if !exists {
				return false
			}
		case "DoesNotExist":
			if exists {
				return false
			}
		default:
			// Fail closed on unknown selector operator.
			return false
		}
	}
	return true
}

func containsStr(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}
