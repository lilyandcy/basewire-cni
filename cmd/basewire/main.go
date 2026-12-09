package main

import (
	"github.com/seguler/basewire-cni/pkg/cni"
	"github.com/containernetworking/cni/pkg/skel"
)

func main() {
	plugin := cni.NewPlugin()

	skel.PluginMainFuncs(
		plugin.CNIFuncs(),
		cni.SupportedVersionInfo(),
		"basewire: minimal local-IPAM IPv4 overlay CNI plugin",
	)
}
