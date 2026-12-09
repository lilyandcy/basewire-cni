package ipam

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestAllocateCheckReleaseAndReuse(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir, "10.244.0.0/29") // 8 IPs: .0 net, .1 gw, .2..6 usable (5), .7 bcast
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	if got := store.Capacity(); got != 5 {
		t.Fatalf("expected capacity 5, got %d", got)
	}

	// Fill entire /29.
	allocated := make(map[string]string)
	for i := 0; i < 5; i++ {
		cid := fmt.Sprintf("ctr-%d", i)
		ip, err := store.Allocate(cid, "eth0")
		if err != nil {
			t.Fatalf("Allocate %s failed: %v", cid, err)
		}
		if _, dup := allocated[ip.String()]; dup {
			t.Fatalf("duplicate IP allocated: %s", ip)
		}
		allocated[ip.String()] = cid
	}

	// Next allocation must fail with ErrNoAvailableIPs.
	if _, err := store.Allocate("ctr-overflow", "eth0"); !errors.Is(err, ErrNoAvailableIPs) {
		t.Fatalf("expected ErrNoAvailableIPs, got %v", err)
	}

	// Idempotent Allocate returns same IP.
	ip0, err := store.Allocate("ctr-0", "eth0")
	if err != nil {
		t.Fatalf("idempotent Allocate failed: %v", err)
	}
	if ip0.String() != "10.244.0.2" {
		t.Fatalf("expected 10.244.0.2, got %s", ip0)
	}

	// Check succeeds for allocated container and fails for unknown.
	checkedIP, err := store.Check("ctr-2", "eth0")
	if err != nil || checkedIP.String() != "10.244.0.4" {
		t.Fatalf("Check ctr-2 got (%v, %v), want 10.244.0.4", checkedIP, err)
	}
	if _, err := store.Check("missing", "eth0"); !errors.Is(err, ErrNotAllocated) {
		t.Fatalf("expected ErrNotAllocated for missing container, got %v", err)
	}

	// Release ctr-2 (.4) and verify immediate deterministic reuse.
	freed, err := store.Release("ctr-2", "eth0")
	if err != nil || freed.String() != "10.244.0.4" {
		t.Fatalf("Release ctr-2 got (%v, %v), want 10.244.0.4", freed, err)
	}

	// Duplicate Release is idempotent.
	if freed2, err := store.Release("ctr-2", "eth0"); err != nil || freed2 != nil {
		t.Fatalf("duplicate Release should be (nil, nil), got (%v, %v)", freed2, err)
	}

	// New allocation reuses 10.244.0.4.
	reused, err := store.Allocate("ctr-new", "eth0")
	if err != nil {
		t.Fatalf("Allocate after release failed: %v", err)
	}
	if reused.String() != "10.244.0.4" {
		t.Fatalf("expected reused IP 10.244.0.4, got %s", reused)
	}
}

func TestConcurrentAllocationsNoDuplicates(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir, "10.244.1.0/24")
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	if store.Capacity() != 253 {
		t.Fatalf("expected /24 capacity 253, got %d", store.Capacity())
	}

	const workers = 64
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := make(map[string]string, workers)
	errs := make([]error, 0)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			cid := fmt.Sprintf("pod-%03d", idx)
			ip, err := store.Allocate(cid, "eth0")
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			if prev, exists := seen[ip.String()]; exists {
				errs = append(errs, fmt.Errorf("IP collision %s between %s and %s", ip, prev, cid))
				return
			}
			seen[ip.String()] = cid
		}(i)
	}
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("concurrent allocation errors: %v", errs)
	}
	if len(seen) != workers {
		t.Fatalf("expected %d unique IPs, got %d", workers, len(seen))
	}

	// Verify persistence across new Store instance.
	store2, err := NewStore(dir, "10.244.1.0/24")
	if err != nil {
		t.Fatalf("reload NewStore failed: %v", err)
	}
	count, err := store2.AllocatedCount()
	if err != nil || count != workers {
		t.Fatalf("expected persisted count %d, got (%d, %v)", workers, count, err)
	}
}

func TestReconcileOrphanGCGraceWindowAndLiveRehydration(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir, "10.244.2.0/24")
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	baseTime := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	store.nowFn = func() time.Time { return baseTime }

	// Allocate two pods at t=0: pod-stale (will become orphan) and pod-alive.
	ipStale, err := store.AllocateWithMeta("ctr-stale", "eth0", "bw11111111111")
	if err != nil {
		t.Fatal(err)
	}
	ipAlive, err := store.AllocateWithMeta("ctr-alive", "eth0", "bw22222222222")
	if err != nil {
		t.Fatal(err)
	}

	// Allocate one fresh pod at t=50s (within 60s grace window of t=70s).
	store.nowFn = func() time.Time { return baseTime.Add(50 * time.Second) }
	ipFresh, err := store.AllocateWithMeta("ctr-fresh", "eth0", "bw33333333333")
	if err != nil {
		t.Fatal(err)
	}

	// Live kernel state at t=70s:
	// - bw22222222222 (ipAlive) exists
	// - bw11111111111 (ipStale) is gone (age 70s >= 60s -> MUST be reclaimed!)
	// - bw33333333333 (ipFresh) is not yet visible (age 20s < 60s -> MUST be spared!)
	// - bw99999999999 has live route 10.244.2.99/32 NOT in IPAM store -> MUST be rehydrated!
	liveVeths := map[string]bool{
		"bw22222222222": true,
		"bw99999999999": true,
	}
	livePodIPs := map[string]string{
		ipAlive.String(): "bw22222222222",
		"10.244.2.99":    "bw99999999999",
	}

	res, err := store.Reconcile(liveVeths, livePodIPs, baseTime.Add(70*time.Second), 60*time.Second)
	if err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	if len(res.ReclaimedIPs) != 1 || !res.ReclaimedIPs[0].Equal(ipStale) {
		t.Fatalf("expected only %s reclaimed, got %v", ipStale, res.ReclaimedIPs)
	}
	if len(res.RehydratedIPs) != 1 || res.RehydratedIPs[0].String() != "10.244.2.99" {
		t.Fatalf("expected 10.244.2.99 rehydrated, got %v", res.RehydratedIPs)
	}
	if res.Allocated != 3 {
		t.Fatalf("expected 3 active allocations (alive+fresh+rehydrated), got %d", res.Allocated)
	}

	// Verify fresh allocation was preserved and stale was freed.
	if _, err := store.Check("ctr-fresh", "eth0"); err != nil {
		t.Fatalf("expected ctr-fresh (%s) to survive grace window: %v", ipFresh, err)
	}
	if _, err := store.Check("ctr-stale", "eth0"); !errors.Is(err, ErrNotAllocated) {
		t.Fatalf("expected ctr-stale to be reclaimed, got %v", err)
	}

	// Verify rehydrated IP 10.244.2.99 is reserved in bitmap and never handed out as a duplicate.
	for i := 0; i < 120; i++ {
		got, err := store.Allocate(fmt.Sprintf("new-%d", i), "eth0")
		if err != nil {
			t.Fatalf("allocate %d failed: %v", i, err)
		}
		if got.String() == "10.244.2.99" {
			t.Fatalf("allocator handed out rehydrated live IP 10.244.2.99!")
		}
	}
}

func TestLegacyStringAllocationsCompatibility(t *testing.T) {
	dir := t.TempDir()
	// Write a legacy v1 ipam.json with plain string values in allocations.
	legacy := `{"cidr":"10.244.5.0/24","bitmap":[0,0,0,0],"allocations":{"old-ctr|eth0":"10.244.5.2"}}`
	if err := os.WriteFile(filepath.Join(dir, "ipam.json"), []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(dir, "10.244.5.0/24")
	if err != nil {
		t.Fatal(err)
	}
	// Allocate new container; bitmap rebuild or Reconcile keeps .2 safe, and Check reads .2.
	if _, err := store.Reconcile(map[string]bool{}, map[string]string{"10.244.5.2": "bwold"}, time.Now(), time.Minute); err != nil {
		t.Fatal(err)
	}
	ip, err := store.Check("old-ctr", "eth0")
	if err != nil || ip.String() != "10.244.5.2" {
		t.Fatalf("expected legacy IP 10.244.5.2, got (%v, %v)", ip, err)
	}
}
