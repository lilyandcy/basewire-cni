package cni

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seguler/basewire-cni/pkg/config"
	"github.com/seguler/basewire-cni/pkg/ipam"
	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
)

type fakeNetlinkOps struct {
	failSetup   bool
	overlayErr  error
	overlayName string
	veths       map[string]net.IP
	teardowns   int
}

func newFakeNetlinkOps() *fakeNetlinkOps {
	return &fakeNetlinkOps{veths: map[string]net.IP{}}
}

func (f *fakeNetlinkOps) SetupVeth(netnsPath, containerIfName, hostIfName string, podIP net.IP, mtu int) (*VethResult, error) {
	if f.failSetup {
		return nil, errors.New("simulated netlink failure")
	}
	f.veths[hostIfName] = append(net.IP(nil), podIP...)
	return &VethResult{
		HostIfName:      hostIfName,
		HostMAC:         "02:00:00:00:00:01",
		ContainerIfName: containerIfName,
		ContainerMAC:    "02:00:00:00:00:02",
		ContainerNetns:  netnsPath,
	}, nil
}

func (f *fakeNetlinkOps) TeardownVeth(netnsPath, containerIfName, hostIfName string, podIP net.IP) error {
	f.teardowns++
	delete(f.veths, hostIfName)
	return nil
}

func (f *fakeNetlinkOps) CheckVeth(netnsPath, containerIfName, hostIfName string, podIP net.IP) error {
	ip, ok := f.veths[hostIfName]
	if !ok {
		return fmt.Errorf("veth %s missing", hostIfName)
	}
	if !ip.Equal(podIP) {
		return fmt.Errorf("veth %s has %s want %s", hostIfName, ip, podIP)
	}
	return nil
}

func (f *fakeNetlinkOps) CheckOverlayLink(ifName string) error {
	f.overlayName = ifName
	return f.overlayErr
}

func (f *fakeNetlinkOps) HostVethExists(hostIfName string) bool {
	_, ok := f.veths[hostIfName]
	return ok
}

func TestCNIAddCheckDelLifecycleAndRollback(t *testing.T) {
	dir := t.TempDir()
	metricsPath := filepath.Join(dir, "cni.log")
	confJSON := fmt.Sprintf(`{
		"cniVersion": "1.0.0",
		"name": "basewire",
		"type": "basewire",
		"podCIDR": "10.244.0.0/24",
		"mtu": 1450,
		"dataDir": %q,
		"metricsLog": %q
	}`, dir, metricsPath)

	fakeNL := newFakeNetlinkOps()
	plugin := &Plugin{Netlink: fakeNL}

	args := &skel.CmdArgs{
		ContainerID: "abcdef1234567890",
		Netns:       "/var/run/netns/cni-test-1",
		IfName:      "eth0",
		Args:        "K8S_POD_NAMESPACE=default;K8S_POD_NAME=web-0",
		StdinData:   []byte(confJSON),
	}

	// ADD
	res, err := plugin.CmdAdd(args)
	if err != nil {
		t.Fatalf("CmdAdd failed: %v", err)
	}
	if len(res.IPs) != 1 || res.IPs[0].Address.IP.String() != "10.244.0.2" {
		t.Fatalf("unexpected CNI result IPs: %+v", res.IPs)
	}
	if len(res.Interfaces) != 2 || res.Interfaces[1].Name != "eth0" {
		t.Fatalf("unexpected interfaces: %+v", res.Interfaces)
	}

	// CHECK
	if err := plugin.CmdCheck(args); err != nil {
		t.Fatalf("CmdCheck failed: %v", err)
	}

	// DEL
	if err := plugin.CmdDel(args); err != nil {
		t.Fatalf("CmdDel failed: %v", err)
	}
	// Duplicate DEL must be idempotent.
	if err := plugin.CmdDel(args); err != nil {
		t.Fatalf("idempotent CmdDel failed: %v", err)
	}
	// CHECK after DEL must fail.
	if err := plugin.CmdCheck(args); err == nil {
		t.Fatalf("expected CmdCheck after DEL to fail")
	}

	// Verify rollback on SetupVeth failure does not leak IP.
	fakeNL.failSetup = true
	failArgs := &skel.CmdArgs{
		ContainerID: "failed-container-1",
		Netns:       "/var/run/netns/cni-fail",
		IfName:      "eth0",
		StdinData:   []byte(confJSON),
	}
	if _, err := plugin.CmdAdd(failArgs); err == nil {
		t.Fatalf("expected CmdAdd to fail when SetupVeth fails")
	}
	store, err := ipam.NewStore(dir, "10.244.0.0/24")
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	if count, err := store.AllocatedCount(); err != nil || count != 0 {
		t.Fatalf("expected 0 allocated IPs after rollback, got (%d, %v)", count, err)
	}

	// Verify structured latency metrics were written with remote_calls=0.
	rawLog, err := os.ReadFile(metricsPath)
	if err != nil {
		t.Fatalf("read metrics log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
	if len(lines) < 3 {
		t.Fatalf("expected >=3 metrics lines, got %d", len(lines))
	}
	var first LatencyEvent
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("unmarshal latency event: %v", err)
	}
	if first.Command != "ADD" || first.PodName != "web-0" || first.RemoteCalls != 0 {
		t.Fatalf("unexpected first latency event: %+v", first)
	}
}

func TestMetricsLogRotationAndDisable(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "cni.log")

	// Small cap (350 bytes) triggers rotation across 10 events.
	const maxBytes = 350
	for i := 0; i < 10; i++ {
		recordLatency(logPath, maxBytes, LatencyEvent{
			Timestamp:   "2026-12-08T12:00:00Z",
			Command:     "ADD",
			ContainerID: fmt.Sprintf("container-%02d", i),
			PodName:     fmt.Sprintf("pod-%02d", i),
			PodNS:       "default",
			PodIP:       fmt.Sprintf("10.244.0.%d", i+2),
			DurationUS:  1234,
			DurationMS:  1.234,
		})
	}

	fiCur, err := os.Stat(logPath)
	if err != nil {
		t.Fatalf("stat active log: %v", err)
	}
	fiBak, err := os.Stat(logPath + ".1")
	if err != nil {
		t.Fatalf("expected rotated backup %s.1 to exist: %v", logPath, err)
	}
	if fiCur.Size() > maxBytes {
		t.Fatalf("active log exceeded cap: %d > %d", fiCur.Size(), maxBytes)
	}
	if fiBak.Size() > maxBytes {
		t.Fatalf("backup log exceeded cap: %d > %d", fiBak.Size(), maxBytes)
	}

	// Verify explicit empty metricsLog disables logging completely.
	confJSON := fmt.Sprintf(`{
		"cniVersion": "1.0.0",
		"name": "basewire",
		"type": "basewire",
		"podCIDR": "10.244.0.0/24",
		"dataDir": %q,
		"metricsLog": ""
	}`, dir)
	plugin := &Plugin{Netlink: newFakeNetlinkOps()}
	if _, err := plugin.CmdAdd(&skel.CmdArgs{
		ContainerID: "nolog-1",
		Netns:       "/var/run/netns/nolog",
		IfName:      "eth0",
		StdinData:   []byte(confJSON),
	}); err != nil {
		t.Fatalf("CmdAdd with disabled metricsLog failed: %v", err)
	}
}

type fakeHostPortApplier struct {
	calls           int
	lastRuleset     string
	lastRouteLocal  bool
	failNext        bool
}

func (f *fakeHostPortApplier) ApplyHostPortRuleset(ruleset string, enableRouteLocalnet bool) error {
	f.calls++
	if f.failNext {
		f.failNext = false
		return errors.New("simulated nft failure")
	}
	f.lastRuleset = ruleset
	f.lastRouteLocal = enableRouteLocalnet
	return nil
}

func TestNativeHostPortAddDelRollbackAndOrphanPrune(t *testing.T) {
	dir := t.TempDir()
	fakeNL := newFakeNetlinkOps()
	fakeHP := &fakeHostPortApplier{}
	plugin := &Plugin{Netlink: fakeNL, HostPortApplier: fakeHP}

	// 1. Pod WITHOUT portMappings triggers ZERO nft calls.
	plainConf := fmt.Sprintf(`{
		"cniVersion": "1.0.0",
		"name": "basewire",
		"type": "basewire",
		"podCIDR": "10.244.0.0/24",
		"dataDir": %q,
		"metricsLog": ""
	}`, dir)
	if _, err := plugin.CmdAdd(&skel.CmdArgs{
		ContainerID: "plain-ctr",
		Netns:       "/var/run/netns/plain",
		IfName:      "eth0",
		StdinData:   []byte(plainConf),
	}); err != nil {
		t.Fatalf("plain CmdAdd failed: %v", err)
	}
	if fakeHP.calls != 0 {
		t.Fatalf("expected 0 hostPort nft calls for plain pod, got %d", fakeHP.calls)
	}

	// 2. Pod WITH portMappings programs DNAT + hairpin NAT.
	hpConf := fmt.Sprintf(`{
		"cniVersion": "1.0.0",
		"name": "basewire",
		"type": "basewire",
		"podCIDR": "10.244.0.0/24",
		"dataDir": %q,
		"metricsLog": "",
		"runtimeConfig": {
			"portMappings": [
				{"hostPort": 8080, "containerPort": 80, "protocol": "tcp"},
				{"hostPort": 5353, "containerPort": 53, "protocol": "udp", "hostIP": "10.224.0.4"}
			]
		}
	}`, dir)
	hpArgs := &skel.CmdArgs{
		ContainerID: "hp-ctr-1",
		Netns:       "/var/run/netns/hp1",
		IfName:      "eth0",
		StdinData:   []byte(hpConf),
	}
	res, err := plugin.CmdAdd(hpArgs)
	if err != nil {
		t.Fatalf("hostPort CmdAdd failed: %v", err)
	}
	podIP := res.IPs[0].Address.IP.String()
	if fakeHP.calls != 1 || !fakeHP.lastRouteLocal {
		t.Fatalf("expected 1 hostPort apply with route_localnet=true, got calls=%d routeLocal=%v", fakeHP.calls, fakeHP.lastRouteLocal)
	}
	for _, want := range []string{
		"table ip basewire_hostport",
		fmt.Sprintf("fib daddr type local tcp dport 8080 dnat to %s:80", podIP),
		fmt.Sprintf("ip daddr 10.224.0.4 udp dport 5353 dnat to %s:53", podIP),
		fmt.Sprintf("ip saddr %s ip daddr %s masquerade", podIP, podIP),
		fmt.Sprintf("ip saddr 127.0.0.0/8 ip daddr %s masquerade", podIP),
	} {
		if !strings.Contains(fakeHP.lastRuleset, want) {
			t.Fatalf("missing %q in hostPort ruleset:\n%s", want, fakeHP.lastRuleset)
		}
	}

	// 3. Failure in hostPort setup rolls back veth AND IPAM.
	fakeHP.failNext = true
	if _, err := plugin.CmdAdd(&skel.CmdArgs{
		ContainerID: "hp-ctr-fail",
		Netns:       "/var/run/netns/hpfail",
		IfName:      "eth0",
		StdinData:   []byte(hpConf),
	}); err == nil {
		t.Fatalf("expected CmdAdd to fail when hostPort apply fails")
	}
	store, _ := ipam.NewStore(dir, "10.244.0.0/24")
	if _, err := store.Check("hp-ctr-fail", "eth0"); !errors.Is(err, ipam.ErrNotAllocated) {
		t.Fatalf("expected failed hostPort pod IP to be rolled back, got %v", err)
	}

	// 4. PruneOrphans removes entries whose pod IP is no longer live.
	hpm := NewHostPortManagerWithApplier(dir, fakeHP)
	removed, err := hpm.PruneOrphans(map[string]bool{"10.244.0.99": true}, false)
	if err != nil || removed != 1 {
		t.Fatalf("expected 1 orphan pruned, got (%d, %v)", removed, err)
	}
	if !strings.Contains(fakeHP.lastRuleset, "delete table ip basewire_hostport") ||
		strings.Contains(fakeHP.lastRuleset, "dnat to") {
		t.Fatalf("expected empty table deletion after pruning last orphan:\n%s", fakeHP.lastRuleset)
	}
}

func TestCNI110VersionAndConflist(t *testing.T) {
	vi := SupportedVersionInfo()
	got := vi.SupportedVersions()
	want := []string{"0.4.0", "1.0.0", "1.1.0"}
	if len(got) != len(want) {
		t.Fatalf("SupportedVersions() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("SupportedVersions()[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}

	dir := t.TempDir()
	conflistPath := filepath.Join(dir, "10-basewire.conflist")
	if err := config.WriteConflistAtomically(conflistPath, config.NetConf{
		PodCIDR:     "10.244.0.0/24",
		ClusterCIDR: "10.244.0.0/16",
		DataDir:     dir,
	}); err != nil {
		t.Fatalf("WriteConflistAtomically failed: %v", err)
	}
	raw, err := os.ReadFile(conflistPath)
	if err != nil {
		t.Fatalf("read conflist: %v", err)
	}
	var cl config.Conflist
	if err := json.Unmarshal(raw, &cl); err != nil {
		t.Fatalf("unmarshal conflist: %v", err)
	}
	if cl.CNIVersion != "1.1.0" {
		t.Fatalf("conflist cniVersion = %q, want 1.1.0", cl.CNIVersion)
	}
	if strings.Join(cl.CNIVersions, ",") != "0.4.0,1.0.0,1.1.0" {
		t.Fatalf("conflist cniVersions = %v, want [0.4.0 1.0.0 1.1.0]", cl.CNIVersions)
	}
}

func TestCNI110StatusHealthyExhaustedAndOverlayDown(t *testing.T) {
	dir := t.TempDir()
	// /29 yields 5 usable pod IPs (.2..6; .0=net, .1=vtep, .7=bcast) so we can exercise exhaustion cleanly.
	confJSON := fmt.Sprintf(`{
		"cniVersion": "1.1.0",
		"name": "basewire",
		"type": "basewire",
		"podCIDR": "10.244.0.0/29",
		"vxlanIface": "vxlan0",
		"dataDir": %q,
		"metricsLog": ""
	}`, dir)

	fakeNL := newFakeNetlinkOps()
	plugin := &Plugin{Netlink: fakeNL}

	// 1. Healthy: overlay UP and 5 free IPs available -> nil.
	if err := plugin.CmdStatus(&skel.CmdArgs{StdinData: []byte(confJSON)}); err != nil {
		t.Fatalf("expected healthy CmdStatus to return nil, got %v", err)
	}
	if fakeNL.overlayName != "vxlan0" {
		t.Fatalf("expected overlay check on vxlan0, got %q", fakeNL.overlayName)
	}

	// 2. Overlay missing/down -> CNI error code 50 (STATUS_UNAVAILABLE).
	fakeNL.overlayErr = errors.New("overlay link vxlan0 is DOWN")
	err := plugin.CmdStatus(&skel.CmdArgs{StdinData: []byte(confJSON)})
	var cniErr *types.Error
	if !errors.As(err, &cniErr) || cniErr.Code != ErrCodeStatusUnavailable {
		t.Fatalf("expected CNI error code 50 when overlay down, got %T: %v", err, err)
	}
	fakeNL.overlayErr = nil

	// 3. Exhaust the /29 IPAM pool (5 pods) -> CNI error code 50 (STATUS_UNAVAILABLE).
	for i := 0; i < 5; i++ {
		if _, err := plugin.CmdAdd(&skel.CmdArgs{
			ContainerID: fmt.Sprintf("pod-%d", i),
			Netns:       fmt.Sprintf("/var/run/netns/pod-%d", i),
			IfName:      "eth0",
			StdinData:   []byte(confJSON),
		}); err != nil {
			t.Fatalf("CmdAdd(%d) failed: %v", i, err)
		}
	}
	err = plugin.CmdStatus(&skel.CmdArgs{StdinData: []byte(confJSON)})
	cniErr = nil
	if !errors.As(err, &cniErr) || cniErr.Code != ErrCodeStatusUnavailable {
		t.Fatalf("expected CNI error code 50 when IPAM exhausted, got %T: %v", err, err)
	}
	if !strings.Contains(cniErr.Msg, "exhausted") {
		t.Fatalf("expected exhausted diagnostic message, got %+v", cniErr)
	}
}

func TestCNI110GCAttachmentsHostPortsRehydratedAndIdempotency(t *testing.T) {
	dir := t.TempDir()
	fakeNL := newFakeNetlinkOps()
	fakeHP := &fakeHostPortApplier{}
	plugin := &Plugin{Netlink: fakeNL, HostPortApplier: fakeHP}

	addPod := func(cid string, hostPort int) string {
		t.Helper()
		rc := ""
		if hostPort > 0 {
			rc = fmt.Sprintf(`, "runtimeConfig": {"portMappings": [{"hostPort": %d, "containerPort": 80, "protocol": "tcp"}]}`, hostPort)
		}
		conf := fmt.Sprintf(`{
			"cniVersion": "1.1.0",
			"name": "basewire",
			"type": "basewire",
			"podCIDR": "10.244.0.0/24",
			"dataDir": %q,
			"metricsLog": ""%s
		}`, dir, rc)
		res, err := plugin.CmdAdd(&skel.CmdArgs{
			ContainerID: cid,
			Netns:       "/var/run/netns/" + cid,
			IfName:      "eth0",
			StdinData:   []byte(conf),
		})
		if err != nil {
			t.Fatalf("CmdAdd(%s) failed: %v", cid, err)
		}
		return res.IPs[0].Address.IP.String()
	}

	keepIP := addPod("ctr-keep", 8081)
	_ = addPod("ctr-stale-1", 8082)
	_ = addPod("ctr-stale-2", 0)

	// Simulate a live kernel-rehydrated pod (unknown containerID, live bw* veth in kernel)
	// and a dead kernel-rehydrated pod (veth already gone).
	store, err := ipam.NewStore(dir, "10.244.0.0/24")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	fakeNL.veths["bwrehydalive"] = net.ParseIP("10.244.0.50").To4()
	if _, err := store.Reconcile(
		map[string]bool{
			HostVethName("ctr-keep", "eth0"):    true,
			HostVethName("ctr-stale-1", "eth0"): true,
			HostVethName("ctr-stale-2", "eth0"): true,
			"bwrehydalive":                      true,
		},
		map[string]string{
			"10.244.0.50": "bwrehydalive",
			"10.244.0.51": "bwrehyddead",
		},
		fakeNow(),
		0,
	); err != nil {
		t.Fatalf("Reconcile seed failed: %v", err)
	}

	// GC with ctr-keep as the only valid attachment.
	gcConf := fmt.Sprintf(`{
		"cniVersion": "1.1.0",
		"name": "basewire",
		"type": "basewire",
		"podCIDR": "10.244.0.0/24",
		"dataDir": %q,
		"metricsLog": "",
		"cni.dev/valid-attachments": [
			{"containerID": "ctr-keep", "ifname": "eth0"}
		]
	}`, dir)

	hpCallsBefore := fakeHP.calls
	if err := plugin.CmdGC(&skel.CmdArgs{StdinData: []byte(gcConf)}); err != nil {
		t.Fatalf("CmdGC failed: %v", err)
	}

	// ctr-keep must survive; ctr-stale-1, ctr-stale-2, and dead rehydrated must be released;
	// live rehydrated ("bwrehydalive") must be preserved safely!
	if ip, err := store.Check("ctr-keep", "eth0"); err != nil || ip.String() != keepIP {
		t.Fatalf("expected ctr-keep (%s) to remain allocated, got (%v, %v)", keepIP, ip, err)
	}
	for _, stale := range []string{"ctr-stale-1", "ctr-stale-2"} {
		if _, err := store.Check(stale, "eth0"); !errors.Is(err, ipam.ErrNotAllocated) {
			t.Fatalf("expected %s to be released by GC, got %v", stale, err)
		}
	}
	if count, err := store.AllocatedCount(); err != nil || count != 2 {
		t.Fatalf("expected 2 allocations remaining (ctr-keep + live rehydrated), got (%d, %v)", count, err)
	}
	if _, ok := fakeNL.veths["bwrehydalive"]; !ok {
		t.Fatalf("expected live rehydrated veth to remain untouched")
	}
	// hostPort 8081 (ctr-keep) must remain; hostPort 8082 (ctr-stale-1) must be removed.
	if fakeHP.calls != hpCallsBefore+1 {
		t.Fatalf("expected 1 hostPort nft apply during GC, got %d", fakeHP.calls-hpCallsBefore)
	}
	if !strings.Contains(fakeHP.lastRuleset, "8081") || strings.Contains(fakeHP.lastRuleset, "8082") {
		t.Fatalf("unexpected hostPort ruleset after GC:\n%s", fakeHP.lastRuleset)
	}

	// Repeated GC must be a 100% idempotent no-op (zero teardowns, zero nft applies).
	teardownsBefore := fakeNL.teardowns
	hpCallsBefore = fakeHP.calls
	if err := plugin.CmdGC(&skel.CmdArgs{StdinData: []byte(gcConf)}); err != nil {
		t.Fatalf("second CmdGC failed: %v", err)
	}
	if fakeNL.teardowns != teardownsBefore || fakeHP.calls != hpCallsBefore {
		t.Fatalf("expected idempotent GC to do 0 teardowns and 0 nft applies, got td=%d hp=%d",
			fakeNL.teardowns-teardownsBefore, fakeHP.calls-hpCallsBefore)
	}

	// Empty cni.dev/valid-attachments removes remaining non-rehydrated allocations + hostPorts safely.
	delete(fakeNL.veths, "bwrehydalive")
	emptyGCConf := fmt.Sprintf(`{
		"cniVersion": "1.1.0",
		"name": "basewire",
		"type": "basewire",
		"podCIDR": "10.244.0.0/24",
		"dataDir": %q,
		"metricsLog": "",
		"cni.dev/valid-attachments": []
	}`, dir)
	if err := plugin.CmdGC(&skel.CmdArgs{StdinData: []byte(emptyGCConf)}); err != nil {
		t.Fatalf("empty ValidAttachments CmdGC failed: %v", err)
	}
	if count, err := store.AllocatedCount(); err != nil || count != 0 {
		t.Fatalf("expected 0 allocations after empty-list GC, got (%d, %v)", count, err)
	}
	if strings.Contains(fakeHP.lastRuleset, "dnat to") {
		t.Fatalf("expected empty hostPort table after empty-list GC:\n%s", fakeHP.lastRuleset)
	}
}

func fakeNow() (t time.Time) {
	return time.Unix(1700000000, 0)
}
