package netpol

import (
	"context"
	"crypto/sha256"
	"log"
	"sync"
	"time"

	"github.com/seguler/basewire-cni/pkg/k8s"
)

// Applier applies a rendered nftables ruleset for table ip basewire_netpol.
type Applier interface {
	ApplyNetPolRuleset(ruleset string) error
}

// Stats captures NetworkPolicy controller telemetry for Prometheus /metrics.
type Stats struct {
	PoliciesTotal         int
	LocalPodsEnforced     int
	LastReconcileDuration time.Duration
	ReconcileCount        uint64
	ReconcileErrors       uint64
}

// Controller maintains in-memory caches of Pods, Namespaces, and NetworkPolicies
// fed by Reflectors, coalesces bursts via a debounce window, and atomically applies
// nftables rulesets only when the rendered ruleset hash changes.
type Controller struct {
	localNodeName string
	hostIPs       []string
	applier       Applier
	debounce      time.Duration

	mu         sync.Mutex
	pods       map[string]k8s.Pod
	namespaces map[string]k8s.Namespace
	policies   map[string]k8s.NetworkPolicy

	lastHash   [32]byte
	hasApplied bool
	stats      Stats
	dirtyCh    chan struct{}
}

// NewController creates a NetworkPolicy controller with the given debounce duration (default 75ms).
func NewController(localNodeName string, hostIPs []string, applier Applier, debounce time.Duration) *Controller {
	if applier == nil {
		applier = newDefaultApplier()
	}
	if debounce <= 0 {
		debounce = 75 * time.Millisecond
	}
	return &Controller{
		localNodeName: localNodeName,
		hostIPs:       dedupeSortedIPv4(hostIPs),
		applier:       applier,
		debounce:      debounce,
		pods:          make(map[string]k8s.Pod),
		namespaces:    make(map[string]k8s.Namespace),
		policies:      make(map[string]k8s.NetworkPolicy),
		dirtyCh:       make(chan struct{}, 1),
	}
}

func (c *Controller) trigger() {
	select {
	case c.dirtyCh <- struct{}{}:
	default:
	}
}

func (c *Controller) SyncPods(items []k8s.Pod) {
	c.mu.Lock()
	next := make(map[string]k8s.Pod, len(items))
	for _, p := range items {
		next[p.Metadata.Namespace+"/"+p.Metadata.Name] = p
	}
	c.pods = next
	c.mu.Unlock()
	c.trigger()
}

func (c *Controller) UpsertPod(p k8s.Pod) {
	c.mu.Lock()
	c.pods[p.Metadata.Namespace+"/"+p.Metadata.Name] = p
	c.mu.Unlock()
	c.trigger()
}

func (c *Controller) DeletePod(p k8s.Pod) {
	c.mu.Lock()
	delete(c.pods, p.Metadata.Namespace+"/"+p.Metadata.Name)
	c.mu.Unlock()
	c.trigger()
}

func (c *Controller) SyncNamespaces(items []k8s.Namespace) {
	c.mu.Lock()
	next := make(map[string]k8s.Namespace, len(items))
	for _, ns := range items {
		next[ns.Metadata.Name] = ns
	}
	c.namespaces = next
	c.mu.Unlock()
	c.trigger()
}

func (c *Controller) UpsertNamespace(ns k8s.Namespace) {
	c.mu.Lock()
	c.namespaces[ns.Metadata.Name] = ns
	c.mu.Unlock()
	c.trigger()
}

func (c *Controller) DeleteNamespace(ns k8s.Namespace) {
	c.mu.Lock()
	delete(c.namespaces, ns.Metadata.Name)
	c.mu.Unlock()
	c.trigger()
}

func (c *Controller) SyncPolicies(items []k8s.NetworkPolicy) {
	c.mu.Lock()
	next := make(map[string]k8s.NetworkPolicy, len(items))
	for _, pol := range items {
		next[pol.Metadata.Namespace+"/"+pol.Metadata.Name] = pol
	}
	c.policies = next
	c.mu.Unlock()
	c.trigger()
}

func (c *Controller) UpsertPolicy(pol k8s.NetworkPolicy) {
	c.mu.Lock()
	c.policies[pol.Metadata.Namespace+"/"+pol.Metadata.Name] = pol
	c.mu.Unlock()
	c.trigger()
}

func (c *Controller) DeletePolicy(pol k8s.NetworkPolicy) {
	c.mu.Lock()
	delete(c.policies, pol.Metadata.Namespace+"/"+pol.Metadata.Name)
	c.mu.Unlock()
	c.trigger()
}

// ReconcileNow evaluates current caches and applies the nftables ruleset if changed (or force=true).
func (c *Controller) ReconcileNow(force bool) error {
	start := time.Now()

	c.mu.Lock()
	st := State{
		LocalNodeName: c.localNodeName,
		HostIPs:       c.hostIPs,
		Pods:          make([]k8s.Pod, 0, len(c.pods)),
		Namespaces:    make(map[string]k8s.Namespace, len(c.namespaces)),
		Policies:      make([]k8s.NetworkPolicy, 0, len(c.policies)),
	}
	for _, p := range c.pods {
		st.Pods = append(st.Pods, p)
	}
	for k, ns := range c.namespaces {
		st.Namespaces[k] = ns
	}
	for _, pol := range c.policies {
		st.Policies = append(st.Policies, pol)
	}
	c.mu.Unlock()

	plan := Evaluate(st)
	ruleset := RenderRuleset(plan)
	hash := sha256.Sum256([]byte(ruleset))

	c.mu.Lock()
	unchanged := c.hasApplied && !force && hash == c.lastHash
	c.mu.Unlock()

	if unchanged {
		c.mu.Lock()
		c.stats.PoliciesTotal = plan.PolicyCount
		c.stats.LocalPodsEnforced = plan.EnforcedPodCount
		c.mu.Unlock()
		return nil
	}

	err := c.applier.ApplyNetPolRuleset(ruleset)
	dur := time.Since(start)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.stats.PoliciesTotal = plan.PolicyCount
	c.stats.LocalPodsEnforced = plan.EnforcedPodCount
	c.stats.LastReconcileDuration = dur
	c.stats.ReconcileCount++
	if err != nil {
		c.stats.ReconcileErrors++
		return err
	}
	c.lastHash = hash
	c.hasApplied = true
	return nil
}

// Run processes debounced reconciliation triggers until ctx is cancelled.
func (c *Controller) Run(ctx context.Context) {
	var timer *time.Timer
	var timerC <-chan time.Time

	for {
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-c.dirtyCh:
			if timer == nil {
				timer = time.NewTimer(c.debounce)
				timerC = timer.C
			}
		case <-timerC:
			timer = nil
			timerC = nil
			if err := c.ReconcileNow(false); err != nil {
				log.Printf("[netpol] reconcile error: %v", err)
			}
		}
	}
}

// Stats returns a snapshot of NetworkPolicy controller telemetry.
func (c *Controller) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats
}
