//go:build !linux

package agent

func discoverClusterCIDRFromProc() string {
	return ""
}
