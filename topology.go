package memcached

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yeqown/memcached/picker"
	"github.com/yeqown/memcached/resolver"
	"github.com/yeqown/memcached/telemetry"
)

// probeConfig configures optional background node health probing.
// A non-positive Interval disables probing.
type probeConfig struct {
	interval         time.Duration
	failureThreshold int
	readTimeout      time.Duration
	writeTimeout     time.Duration
	enableUDP        bool
}

// topology owns discovery and node membership. Routing uses cached addresses;
// each node owns borrowing, returning and draining its connections.
type topology struct {
	target   string
	makeNode func(*resolver.Addr) *node

	resolveTimeout time.Duration
	resolver       resolver.Resolver
	metrics        *telemetry.Metrics

	probeInterval         time.Duration
	probeFailureThreshold int
	probeReadTimeout      time.Duration
	probeWriteTimeout     time.Duration
	probeEnableUDP        bool

	mu            sync.RWMutex
	cachedAddrs   []*resolver.Addr // immutable until replaced by an update
	eligibleAddrs []*resolver.Addr // routing candidates when probing is enabled
	nodes         map[resolver.Addr]*node
	generation    uint64

	closed   atomic.Bool
	cancelFn context.CancelFunc
}

func newTopology(
	ctx context.Context,
	target string,
	r resolver.Resolver,
	resolveTimeout time.Duration,
	makeNode func(*resolver.Addr) *node,
	metrics *telemetry.Metrics,
	probe ...probeConfig,
) (*topology, error) {
	var cfg probeConfig
	if len(probe) > 0 {
		cfg = probe[0]
	}
	if cfg.interval > 0 && cfg.failureThreshold <= 0 {
		cfg.failureThreshold = 1
	}

	lifetimeCtx, lifetimeCancel := context.WithCancel(context.Background())
	t := &topology{
		target:   target,
		makeNode: makeNode,

		resolveTimeout: resolveTimeout,
		resolver:       r,
		metrics:        metrics,

		probeInterval:         cfg.interval,
		probeFailureThreshold: cfg.failureThreshold,
		probeReadTimeout:      cfg.readTimeout,
		probeWriteTimeout:     cfg.writeTimeout,
		probeEnableUDP:        cfg.enableUDP,

		mu:          sync.RWMutex{},
		cachedAddrs: nil,
		nodes:       make(map[resolver.Addr]*node),
		generation:  0,

		closed:   atomic.Bool{},
		cancelFn: lifetimeCancel,
	}

	resolveCtx, cancel := context.WithTimeout(ctx, resolveTimeout)
	nextAt, err := t.resolve(resolveCtx)
	cancel()
	if err != nil {
		_ = t.close()
		// Preserve the initialization error.
		return nil, fmt.Errorf("resolve failed: %w", err)
	}

	if nextAt != nil {
		go t.resolverLoop(lifetimeCtx, nextAt)
	}
	if t.probingEnabled() {
		go t.probeLoop(lifetimeCtx)
	}

	return t, nil
}

func (t *topology) probingEnabled() bool {
	return t != nil && t.probeInterval > 0
}

// pickNode keeps routing and lookup on the same membership under a read lock.
// The caller borrows after unlocking; removal may then reject the borrow.
func (t *topology) pickNode(p picker.Picker, cmd, key []byte) (*node, error) {
	if t.closed.Load() {
		return nil, ErrClientClosed
	}

	t.mu.RLock()
	defer t.mu.RUnlock()

	addrs := t.cachedAddrs
	if t.probingEnabled() {
		addrs = t.eligibleAddrs
		if len(addrs) == 0 {
			return nil, ErrNoEligibleNodes
		}
	}

	addr, err := p.Pick(addrs, cmd, key)
	if err != nil {
		return nil, fmt.Errorf("pick node failed: %w", err)
	}
	if addr == nil {
		return nil, fmt.Errorf("nil picker address: %w", ErrInvalidAddress)
	}
	n := t.nodes[*addr]
	if n == nil {
		return nil, fmt.Errorf("picker selected a node outside the available addresses: %w", ErrInvalidAddress)
	}
	return n, nil
}

// allNodes captures one broadcast's targets. It neither borrows nor executes.
func (t *topology) allNodes() ([]*node, error) {
	if t.closed.Load() {
		return nil, ErrClientClosed
	}

	t.mu.RLock()
	defer t.mu.RUnlock()
	nodes := make([]*node, 0, len(t.cachedAddrs))
	for _, addr := range t.cachedAddrs {
		if addr == nil {
			continue
		}
		n := t.nodes[*addr]
		if n == nil {
			continue
		}
		nodes = append(nodes, n)
	}
	return nodes, nil
}

func (t *topology) apply(ctx context.Context, result resolver.ResolveResult) error {
	if t.closed.Load() {
		return ErrClientClosed
	}

	// if err := ctx.Err(); err != nil {
	// 	return err
	// }

	t.mu.Lock()
	if t.closed.Load() {
		t.mu.Unlock()
		return ErrClientClosed
	}
	if len(result.Addrs) == 0 {
		t.mu.Unlock()
		return fmt.Errorf("empty topology: %w", ErrInvalidAddress)
	}
	if result.Generation != 0 && result.Generation == t.generation {
		t.mu.Unlock()
		return nil
	}

	// Resolver validates addresses. Skip duplicate identities while preserving
	// their first occurrence's order, and own the routing inputs.
	addrs := make([]*resolver.Addr, 0, len(result.Addrs))
	seen := make(map[resolver.Addr]struct{}, len(result.Addrs))
	for _, addr := range result.Addrs {
		if addr == nil {
			t.mu.Unlock()
			return fmt.Errorf("nil topology node: %w", ErrInvalidAddress)
		}
		if _, duplicate := seen[*addr]; duplicate {
			log.Printf("topology: skipping duplicate node %s://%s", addr.Network, addr.Address)
			continue
		}
		seen[*addr] = struct{}{}
		addrs = append(addrs, addr.Clone())
	}

	nodes := make(map[resolver.Addr]*node, len(addrs))
	for _, addr := range addrs {
		n := t.nodes[*addr]
		if n == nil {
			n = t.makeNode(addr)
			n.eligible = true
			n.probeFailures = 0
		}
		nodes[*addr] = n
	}
	var removed []*node
	for key, n := range t.nodes {
		if nodes[key] == nil {
			// Reject borrows from old routing snapshots before publishing removal.
			n.drain()
			removed = append(removed, n)
		}
	}
	t.cachedAddrs, t.nodes, t.generation = addrs, nodes, result.Generation
	t.rebuildEligibleLocked()
	t.mu.Unlock()

	for _, n := range removed {
		go func() {
			_ = n.close() // Discovery has no caller to receive retirement errors.
		}()
	}
	t.metrics.RecordTopology(ctx, len(addrs), result.Generation)
	return nil
}

func (t *topology) rebuildEligibleLocked() {
	if !t.probingEnabled() {
		t.eligibleAddrs = nil
		return
	}
	eligible := make([]*resolver.Addr, 0, len(t.cachedAddrs))
	for _, addr := range t.cachedAddrs {
		if addr == nil {
			continue
		}
		n := t.nodes[*addr]
		if n == nil || !n.eligible {
			continue
		}
		eligible = append(eligible, addr)
	}
	t.eligibleAddrs = eligible
}

func (t *topology) close() error {
	if swapped := t.closed.CompareAndSwap(false, true); !swapped {
		return nil
	}

	t.cancelFn()

	var err error

	if re := t.resolver.Close(); re != nil {
		err = errors.Join(err, fmt.Errorf("resolver close: %w", re))
	}

	t.mu.RLock()
	nodes := make([]*node, 0, len(t.nodes))
	for _, n := range t.nodes {
		nodes = append(nodes, n)
	}
	t.mu.RUnlock()

	for _, n := range nodes {
		if ne := n.close(); ne != nil {
			err = errors.Join(err, fmt.Errorf("node close: %w", ne))
		}
	}

	return err
}

// resolve runs one discovery attempt. Resolver may recover the attempt timeout
// with a cached result; apply publishes successful results unless already closed.
func (t *topology) resolve(ctx context.Context) (nextAt *time.Time, err error) {
	start := time.Now()
	defer func() {
		t.metrics.RecordResolve(ctx, time.Since(start), err)
	}()

	result, next, err := t.resolver.Resolve(ctx, t.target)
	if next != nil {
		copyTime := *next
		nextAt = &copyTime
	}
	if err != nil {
		return nextAt, fmt.Errorf("resolver resolve failed: %w", err)
	}

	if err = t.apply(ctx, result); err != nil {
		return nextAt, fmt.Errorf("topology apply failed: %w", err)
	}

	return nextAt, err
}

// minResolveBackoff prevents a past or zero nextResolveAt from spinning the
// refresh loop with immediate re-resolves.
const minResolveBackoff = time.Second

func (t *topology) resolverLoop(ctx context.Context, nextAt *time.Time) {
	if nextAt == nil {
		return
	}

	var (
		err   error
		timer = time.NewTimer(resolveDelay(nextAt, time.Now()))
	)

	defer func() {
		timer.Stop()
	}()

	for nextAt != nil {
		timer.Reset(resolveDelay(nextAt, time.Now()))

		select {
		case <-ctx.Done():
			log.Printf("topology: resolver loop exiting: %v", ctx.Err())
			return
		case <-timer.C:
		}

		resolveCtx, cancel := context.WithTimeout(ctx, t.resolveTimeout)
		nextAt, err = t.resolve(resolveCtx)
		cancel()
		if err != nil {
			log.Printf("topology: resolve failed: %v", err)
		}
	}
}

// resolveDelay returns how long to wait before the next resolve. Schedules at
// or before now are clamped to minResolveBackoff so expired times do not
// collapse into a busy loop. Short positive intervals are preserved.
func resolveDelay(nextAt *time.Time, now time.Time) time.Duration {
	if nextAt == nil {
		return 0
	}
	d := nextAt.Sub(now)
	if d <= 0 {
		return minResolveBackoff
	}
	return d
}

// liveServers returns membership addresses currently eligible for routing.
// When probing is disabled, that is the full membership snapshot.
func (t *topology) liveServers() []resolver.Addr {
	t.mu.RLock()
	defer t.mu.RUnlock()
	addrs := t.cachedAddrs
	if t.probingEnabled() {
		addrs = t.eligibleAddrs
	}
	return cloneAddrs(addrs)
}

// deadServers returns membership addresses currently excluded from routing.
// When probing is disabled, the result is empty.
func (t *topology) deadServers() []resolver.Addr {
	if !t.probingEnabled() {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]resolver.Addr, 0, len(t.cachedAddrs))
	for _, addr := range t.cachedAddrs {
		if addr == nil {
			continue
		}
		n := t.nodes[*addr]
		if n == nil || n.eligible {
			continue
		}
		out = append(out, *addr)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cloneAddrs(addrs []*resolver.Addr) []resolver.Addr {
	if len(addrs) == 0 {
		return nil
	}
	out := make([]resolver.Addr, 0, len(addrs))
	for _, addr := range addrs {
		if addr == nil {
			continue
		}
		out = append(out, *addr)
	}
	return out
}
