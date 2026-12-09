package ipam

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"time"
)

var (
	ErrNoAvailableIPs = errors.New("no available IPv4 addresses in node pod CIDR")
	ErrNotAllocated   = errors.New("container does not have an IPv4 allocation")
)

// FileLock is a cross-platform exclusive file lock exported for safe CNI plugin coordination.
type FileLock = fileLock

// AcquireFileLock acquires an exclusive lock on lockPath (flock on Linux/Unix, mutex on Windows).
func AcquireFileLock(lockPath string) (*FileLock, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, err
	}
	return acquireFileLock(lockPath)
}

// AllocationRecord stores metadata for a single local IPAM allocation.
// UnmarshalJSON accepts both the legacy string form ("10.244.0.2") and the structured object form.
type AllocationRecord struct {
	IP          string `json:"ip"`
	HostVeth    string `json:"hostVeth,omitempty"`
	AllocatedAt int64  `json:"allocatedAt,omitempty"` // Unix timestamp in seconds
}

func (r *AllocationRecord) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		var ipStr string
		if err := json.Unmarshal(data, &ipStr); err != nil {
			return err
		}
		r.IP = ipStr
		r.HostVeth = ""
		r.AllocatedAt = 0
		return nil
	}
	type alias AllocationRecord
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*r = AllocationRecord(a)
	return nil
}

// OpCounters tracks cumulative CNI plugin ADD/DEL outcomes persisted inside ipam.json
// with zero additional locks or syscalls on the fast path.
type OpCounters struct {
	AddOK  uint64 `json:"addOK,omitempty"`
	AddErr uint64 `json:"addErr,omitempty"`
	DelOK  uint64 `json:"delOK,omitempty"`
	DelErr uint64 `json:"delErr,omitempty"`
}

// Stats summarizes current IPAM utilization and cumulative CNI operation counts.
type Stats struct {
	Allocated int
	Capacity  int
	Ops       OpCounters
	ActiveIPs map[string]bool
}

// ReconcileResult reports leaked allocations reclaimed and live kernel IPs rehydrated.
type ReconcileResult struct {
	ReclaimedIPs  []net.IP
	RehydratedIPs []net.IP
	Allocated     int
}

// Store manages local, file-locked, bitmap-backed IPv4 allocations from a node's static pod CIDR.
// Zero remote API calls occur during Allocate, Release, or Check.
type Store struct {
	dataDir   string
	statePath string
	lockPath  string
	cidr      *net.IPNet
	baseIP    uint32
	totalIPs  uint32 // total addresses in CIDR
	firstHost uint32 // offset 2 (skips .0 network and .1 node/vxlan gateway)
	lastHost  uint32 // offset totalIPs-2 (skips broadcast)
	nowFn     func() time.Time
}

type persistedState struct {
	CIDR        string                      `json:"cidr"`
	Bitmap      []uint64                    `json:"bitmap"`
	Allocations map[string]AllocationRecord `json:"allocations"` // key: containerID + "|" + ifName
	Ops         OpCounters                  `json:"ops,omitempty"`
}

// NewStore initializes a local IPAM store backed by dataDir for the given IPv4 CIDR (e.g. 10.244.0.0/24).
func NewStore(dataDir, podCIDR string) (*Store, error) {
	ip, ipNet, err := net.ParseCIDR(podCIDR)
	if err != nil {
		return nil, fmt.Errorf("invalid podCIDR %q: %w", podCIDR, err)
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return nil, fmt.Errorf("podCIDR %q must be IPv4", podCIDR)
	}
	ones, bits := ipNet.Mask.Size()
	if bits != 32 || ones < 16 || ones > 29 {
		return nil, fmt.Errorf("podCIDR %q prefix /%d must be between /16 and /29", podCIDR, ones)
	}

	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir ipam dataDir %s: %w", dataDir, err)
	}

	networkIP := ipNet.IP.To4()
	base := binary.BigEndian.Uint32(networkIP)
	total := uint32(1) << uint(32-ones)

	return &Store{
		dataDir:   dataDir,
		statePath: filepath.Join(dataDir, "ipam.json"),
		lockPath:  filepath.Join(dataDir, "ipam.lock"),
		cidr:      ipNet,
		baseIP:    base,
		totalIPs:  total,
		firstHost: 2,         // reserve .0 (network) and .1 (node VXLAN/gateway)
		lastHost:  total - 2, // reserve broadcast
		nowFn:     time.Now,
	}, nil
}

// Capacity returns the number of allocatable pod IPs in the node CIDR.
func (s *Store) Capacity() int {
	if s.lastHost < s.firstHost {
		return 0
	}
	return int(s.lastHost - s.firstHost + 1)
}

func allocKey(containerID, ifName string) string {
	return containerID + "|" + ifName
}

// Allocate returns an IPv4 address for (containerID, ifName) without host veth metadata.
func (s *Store) Allocate(containerID, ifName string) (net.IP, error) {
	return s.AllocateWithMeta(containerID, ifName, "")
}

// AllocateWithMeta returns an IPv4 address for (containerID, ifName) and records hostVeth + timestamp.
// It is idempotent for the same (containerID, ifName) and uses lowest-free bitmap allocation
// so freed IPs are deterministically reclaimed on pod delete/recreate.
func (s *Store) AllocateWithMeta(containerID, ifName, hostVeth string) (net.IP, error) {
	if containerID == "" || ifName == "" {
		return nil, fmt.Errorf("containerID and ifName are required")
	}

	lock, err := acquireFileLock(s.lockPath)
	if err != nil {
		return nil, err
	}
	defer lock.Release()

	st, err := s.loadState()
	if err != nil {
		return nil, err
	}

	now := s.nowFn().Unix()
	key := allocKey(containerID, ifName)
	if existing, ok := st.Allocations[key]; ok {
		parsed := net.ParseIP(existing.IP).To4()
		if parsed != nil && s.cidr.Contains(parsed) {
			if hostVeth != "" && existing.HostVeth != hostVeth {
				existing.HostVeth = hostVeth
				st.Allocations[key] = existing
				_ = s.saveState(st)
			}
			return parsed, nil
		}
	}

	offset, ok := s.findLowestFree(st.Bitmap)
	if !ok {
		st.Ops.AddErr++
		_ = s.saveState(st)
		return nil, ErrNoAvailableIPs
	}

	setBit(st.Bitmap, offset)
	ip := uint32ToIP(s.baseIP + offset)
	st.Allocations[key] = AllocationRecord{
		IP:          ip.String(),
		HostVeth:    hostVeth,
		AllocatedAt: now,
	}
	st.Ops.AddOK++

	if err := s.saveState(st); err != nil {
		return nil, err
	}
	return ip, nil
}

// Release frees the IP allocated to (containerID, ifName). It is idempotent: releasing an
// unknown container returns (nil, nil).
func (s *Store) Release(containerID, ifName string) (net.IP, error) {
	if containerID == "" || ifName == "" {
		return nil, nil
	}

	lock, err := acquireFileLock(s.lockPath)
	if err != nil {
		return nil, err
	}
	defer lock.Release()

	st, err := s.loadState()
	if err != nil {
		return nil, err
	}

	key := allocKey(containerID, ifName)
	rec, ok := st.Allocations[key]
	if !ok {
		st.Ops.DelOK++
		_ = s.saveState(st)
		return nil, nil
	}

	delete(st.Allocations, key)
	ip := net.ParseIP(rec.IP).To4()
	if ip != nil && s.cidr.Contains(ip) {
		offset := binary.BigEndian.Uint32(ip) - s.baseIP
		if offset >= s.firstHost && offset <= s.lastHost {
			clearBit(st.Bitmap, offset)
		}
	}
	st.Ops.DelOK++

	if err := s.saveState(st); err != nil {
		return nil, err
	}
	return ip, nil
}

// RecordOpError increments AddErr or DelErr in persisted state (best-effort, used on dataplane failure).
func (s *Store) RecordOpError(cmd string) {
	lock, err := acquireFileLock(s.lockPath)
	if err != nil {
		return
	}
	defer lock.Release()

	st, err := s.loadState()
	if err != nil {
		return
	}
	switch cmd {
	case "ADD":
		st.Ops.AddErr++
	case "DEL":
		st.Ops.DelErr++
	default:
		return
	}
	_ = s.saveState(st)
}

// Check verifies that (containerID, ifName) currently owns a valid IP allocation in this store.
func (s *Store) Check(containerID, ifName string) (net.IP, error) {
	lock, err := acquireFileLock(s.lockPath)
	if err != nil {
		return nil, err
	}
	defer lock.Release()

	st, err := s.loadState()
	if err != nil {
		return nil, err
	}

	rec, ok := st.Allocations[allocKey(containerID, ifName)]
	if !ok {
		return nil, ErrNotAllocated
	}
	ip := net.ParseIP(rec.IP).To4()
	if ip == nil || !s.cidr.Contains(ip) {
		return nil, fmt.Errorf("stored IP %q invalid for CIDR %s", rec.IP, s.cidr.String())
	}
	offset := binary.BigEndian.Uint32(ip) - s.baseIP
	if !isBitSet(st.Bitmap, offset) {
		return nil, fmt.Errorf("bitmap inconsistency for IP %s", ip.String())
	}
	return ip, nil
}

// AllocatedCount returns the number of currently allocated pod IPs.
func (s *Store) AllocatedCount() (int, error) {
	lock, err := acquireFileLock(s.lockPath)
	if err != nil {
		return 0, err
	}
	defer lock.Release()

	st, err := s.loadState()
	if err != nil {
		return 0, err
	}
	return len(st.Allocations), nil
}

// Stats returns current IPAM utilization, active IPs, and cumulative CNI operation counts.
func (s *Store) Stats() (Stats, error) {
	lock, err := acquireFileLock(s.lockPath)
	if err != nil {
		return Stats{}, err
	}
	defer lock.Release()

	st, err := s.loadState()
	if err != nil {
		return Stats{}, err
	}
	active := make(map[string]bool, len(st.Allocations))
	for _, rec := range st.Allocations {
		if rec.IP != "" {
			active[rec.IP] = true
		}
	}
	return Stats{
		Allocated: len(st.Allocations),
		Capacity:  s.Capacity(),
		Ops:       st.Ops,
		ActiveIPs: active,
	}, nil
}

// ReleasedAllocation describes one stale IPAM allocation reclaimed by CNI 1.1.0 GC.
type ReleasedAllocation struct {
	ContainerID string
	IfName      string
	HostVeth    string
	IP          net.IP
}

// Status returns local IPAM utilization and available headroom under the store lock.
func (s *Store) Status() (allocated, capacity, free int, err error) {
	lock, err := acquireFileLock(s.lockPath)
	if err != nil {
		return 0, 0, 0, err
	}
	defer lock.Release()

	st, err := s.loadState()
	if err != nil {
		return 0, 0, 0, err
	}
	allocated = len(st.Allocations)
	capacity = s.Capacity()
	free = capacity - allocated
	if free < 0 {
		free = 0
	}
	return allocated, capacity, free, nil
}

// GC implements deterministic CNI 1.1.0 garbage collection under the IPAM flock:
// every allocation whose "containerID|ifName" key is absent from validAttachments is released,
// except synthetic "rehydrated-*" entries whose live kernel host veth still exists (preventing
// accidental teardown of pods rehydrated after an ipam.json recovery).
func (s *Store) GC(validAttachments map[string]bool, isVethAlive func(hostVeth string) bool) ([]ReleasedAllocation, error) {
	lock, err := acquireFileLock(s.lockPath)
	if err != nil {
		return nil, err
	}
	defer lock.Release()

	st, err := s.loadState()
	if err != nil {
		return nil, err
	}

	var released []ReleasedAllocation
	for key, rec := range st.Allocations {
		if validAttachments[key] {
			continue
		}
		if len(key) > len("rehydrated-") && key[:len("rehydrated-")] == "rehydrated-" {
			if isVethAlive != nil && rec.HostVeth != "" && isVethAlive(rec.HostVeth) {
				continue
			}
		}

		delete(st.Allocations, key)
		var cid, ifName string
		for i := 0; i < len(key); i++ {
			if key[i] == '|' {
				cid = key[:i]
				ifName = key[i+1:]
				break
			}
		}
		if cid == "" && ifName == "" {
			cid = key
		}
		ip := net.ParseIP(rec.IP).To4()
		if ip != nil && s.cidr.Contains(ip) {
			offset := binary.BigEndian.Uint32(ip) - s.baseIP
			if offset >= s.firstHost && offset <= s.lastHost {
				clearBit(st.Bitmap, offset)
			}
		}
		released = append(released, ReleasedAllocation{
			ContainerID: cid,
			IfName:      ifName,
			HostVeth:    rec.HostVeth,
			IP:          ip,
		})
	}

	if len(released) == 0 {
		return nil, nil
	}

	sort.Slice(released, func(i, j int) bool {
		if released[i].ContainerID != released[j].ContainerID {
			return released[i].ContainerID < released[j].ContainerID
		}
		return released[i].IfName < released[j].IfName
	})

	rebuilt := make([]uint64, s.bitmapWords())
	for _, rec := range st.Allocations {
		if ip := net.ParseIP(rec.IP).To4(); ip != nil && s.cidr.Contains(ip) {
			offset := binary.BigEndian.Uint32(ip) - s.baseIP
			if offset >= s.firstHost && offset <= s.lastHost {
				setBit(rebuilt, offset)
			}
		}
	}
	st.Bitmap = rebuilt

	if err := s.saveState(st); err != nil {
		return nil, err
	}
	return released, nil
}

// Reconcile synchronizes the local IPAM store against live kernel host veth interfaces (bw*)
// and live /32 pod routes inside this node's podCIDR:
//   - Any IPAM allocation whose host veth no longer exists AND whose age >= graceWindow is reclaimed.
//   - Any live kernel /32 pod route on an bw* interface missing from IPAM is rehydrated/reserved
//     so a restarted or corrupted IPAM store can never hand out a duplicate IP.
func (s *Store) Reconcile(liveVeths map[string]bool, livePodIPs map[string]string, now time.Time, graceWindow time.Duration) (ReconcileResult, error) {
	lock, err := acquireFileLock(s.lockPath)
	if err != nil {
		return ReconcileResult{}, err
	}
	defer lock.Release()

	st, err := s.loadState()
	if err != nil {
		return ReconcileResult{}, err
	}

	var res ReconcileResult
	changed := false

	// Step 1: Reclaim leaked allocations whose host veth / route no longer exists (respecting graceWindow).
	ipOwned := make(map[string]bool, len(st.Allocations))
	for key, rec := range st.Allocations {
		alive := false
		if rec.HostVeth != "" && liveVeths[rec.HostVeth] {
			alive = true
		}
		if _, ok := livePodIPs[rec.IP]; ok {
			alive = true
		}
		if !alive {
			age := time.Duration(0)
			if rec.AllocatedAt > 0 {
				age = now.Sub(time.Unix(rec.AllocatedAt, 0))
			} else {
				// Legacy record without timestamp is eligible for reclamation.
				age = graceWindow
			}
			if age >= graceWindow {
				delete(st.Allocations, key)
				if ip := net.ParseIP(rec.IP).To4(); ip != nil && s.cidr.Contains(ip) {
					offset := binary.BigEndian.Uint32(ip) - s.baseIP
					if offset >= s.firstHost && offset <= s.lastHost {
						clearBit(st.Bitmap, offset)
					}
					res.ReclaimedIPs = append(res.ReclaimedIPs, ip)
				}
				changed = true
				continue
			}
		}
		ipOwned[rec.IP] = true
	}

	// Step 2: Rehydrate any live kernel /32 pod route on bw* missing from IPAM store.
	var sortedLiveIPs []string
	for ipStr := range livePodIPs {
		sortedLiveIPs = append(sortedLiveIPs, ipStr)
	}
	sort.Strings(sortedLiveIPs)

	for _, ipStr := range sortedLiveIPs {
		if ipOwned[ipStr] {
			continue
		}
		ip := net.ParseIP(ipStr).To4()
		if ip == nil || !s.cidr.Contains(ip) {
			continue
		}
		offset := binary.BigEndian.Uint32(ip) - s.baseIP
		if offset < s.firstHost || offset > s.lastHost {
			continue
		}
		vethName := livePodIPs[ipStr]
		key := allocKey("rehydrated-"+vethName, ipStr)
		st.Allocations[key] = AllocationRecord{
			IP:          ip.String(),
			HostVeth:    vethName,
			AllocatedAt: now.Unix(),
		}
		setBit(st.Bitmap, offset)
		ipOwned[ipStr] = true
		res.RehydratedIPs = append(res.RehydratedIPs, ip)
		changed = true
	}

	// Step 3: Ensure bitmap strictly matches allocations.
	rebuilt := make([]uint64, s.bitmapWords())
	for _, rec := range st.Allocations {
		if ip := net.ParseIP(rec.IP).To4(); ip != nil && s.cidr.Contains(ip) {
			offset := binary.BigEndian.Uint32(ip) - s.baseIP
			if offset >= s.firstHost && offset <= s.lastHost {
				setBit(rebuilt, offset)
			}
		}
	}
	if len(st.Bitmap) != len(rebuilt) {
		st.Bitmap = rebuilt
		changed = true
	} else {
		for i := range rebuilt {
			if st.Bitmap[i] != rebuilt[i] {
				st.Bitmap = rebuilt
				changed = true
				break
			}
		}
	}

	res.Allocated = len(st.Allocations)
	if changed {
		if err := s.saveState(st); err != nil {
			return res, err
		}
	}
	return res, nil
}

func (s *Store) bitmapWords() int {
	return int((s.totalIPs + 63) / 64)
}

func (s *Store) emptyState() *persistedState {
	return &persistedState{
		CIDR:        s.cidr.String(),
		Bitmap:      make([]uint64, s.bitmapWords()),
		Allocations: map[string]AllocationRecord{},
	}
}

func (s *Store) loadState() (*persistedState, error) {
	raw, err := os.ReadFile(s.statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return s.emptyState(), nil
		}
		return nil, fmt.Errorf("read ipam state: %w", err)
	}
	var st persistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("unmarshal ipam state: %w", err)
	}
	if st.CIDR != s.cidr.String() {
		// Node CIDR changed; reset local state cleanly.
		return s.emptyState(), nil
	}
	if st.Allocations == nil {
		st.Allocations = map[string]AllocationRecord{}
	}
	if len(st.Bitmap) != s.bitmapWords() {
		st.Bitmap = make([]uint64, s.bitmapWords())
		for _, rec := range st.Allocations {
			ip := net.ParseIP(rec.IP).To4()
			if ip != nil && s.cidr.Contains(ip) {
				offset := binary.BigEndian.Uint32(ip) - s.baseIP
				if offset < s.totalIPs {
					setBit(st.Bitmap, offset)
				}
			}
		}
	}
	return &st, nil
}

func (s *Store) saveState(st *persistedState) error {
	data, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("marshal ipam state: %w", err)
	}
	tmp, err := os.CreateTemp(s.dataDir, ".ipam-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp ipam state: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp ipam state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp ipam state: %w", err)
	}
	if err := os.Rename(tmpPath, s.statePath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename ipam state: %w", err)
	}
	return nil
}

func (s *Store) findLowestFree(bitmap []uint64) (uint32, bool) {
	for offset := s.firstHost; offset <= s.lastHost; offset++ {
		if !isBitSet(bitmap, offset) {
			return offset, true
		}
	}
	return 0, false
}

func setBit(bitmap []uint64, offset uint32) {
	bitmap[offset/64] |= uint64(1) << (offset % 64)
}

func clearBit(bitmap []uint64, offset uint32) {
	bitmap[offset/64] &^= uint64(1) << (offset % 64)
}

func isBitSet(bitmap []uint64, offset uint32) bool {
	return (bitmap[offset/64] & (uint64(1) << (offset % 64))) != 0
}

func uint32ToIP(v uint32) net.IP {
	ip := make(net.IP, 4)
	binary.BigEndian.PutUint32(ip, v)
	return ip
}
