package memcached

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/yeqown/memcached/internal/testutil"
	"github.com/yeqown/memcached/picker"
	"github.com/yeqown/memcached/resolver"
	"github.com/yeqown/memcached/telemetry"
)

func TestTopologyUpdatesMembership(t *testing.T) {
	a, b, d := resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211"), resolver.NewAddr("tcp", "d:11211")
	for _, test := range []struct {
		name    string
		next    []*resolver.Addr
		removed bool
	}{
		{"same identities", []*resolver.Addr{a.Clone(), b.Clone()}, false},
		{"reordered", []*resolver.Addr{b, a}, false},
		{"addition", []*resolver.Addr{a, b, d}, false},
		{"removal", []*resolver.Addr{b}, true},
		{"replacement", []*resolver.Addr{b, d}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			top := newTestTopology(t, []*resolver.Addr{a, b})
			old := topologyView(top)
			if err := applyTopology(top, test.next); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			current := topologyView(top)
			if len(current.nodes) != len(test.next) {
				t.Fatalf("got len=%d, want %d", len(current.nodes), len(test.next))
			}
			if !testElementsMatch(current.addrs, test.next) {
				t.Fatalf("published routing addresses must match the resolved membership: elements mismatch: got %#v, want %#v", current.addrs, test.next)
			}
			if current.nodes[*b] != old.nodes[*b] {
				t.Fatalf("got %p, want %p", current.nodes[*b], old.nodes[*b])
			}
			if test.removed {
				if _, ok := current.nodes[*a]; ok {
					t.Fatalf("%v unexpectedly contains %v", current.nodes, *a)
				}
				requireNodeClosed(t, old.nodes[*a])
			} else {
				if current.nodes[*a] != old.nodes[*a] {
					t.Fatalf("got %p, want %p", current.nodes[*a], old.nodes[*a])
				}
			}
		})
	}
}

func TestTopologyKeepsResolverOrder(t *testing.T) {
	a, b, c := resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211"), resolver.NewAddr("tcp", "c:11211")
	top := newTestTopology(t, []*resolver.Addr{b, a})
	if !reflect.DeepEqual(topologyView(top).addrs, []*resolver.Addr{b, a}) {
		t.Fatalf("got %#v, want %#v", topologyView(top).addrs, []*resolver.Addr{b, a})
	}
	if err := applyTopology(top, []*resolver.Addr{c, a, b}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(topologyView(top).addrs, []*resolver.Addr{c, a, b}) {
		t.Fatalf("got %#v, want %#v", topologyView(top).addrs, []*resolver.Addr{c, a, b})
	}
}

func TestTopologyUsesNetworkAndAddressIdentity(t *testing.T) {
	a, b := resolver.NewAddr("tcp", "127.0.0.1:11211"), resolver.NewAddr("tcp4", "127.0.0.1:11211")
	top := newTestTopology(t, []*resolver.Addr{a, b})
	before := topologyView(top)
	if len(before.nodes) != 2 {
		t.Fatalf("got len=%d, want %d", len(before.nodes), 2)
	}
	if before.nodes[*a] == before.nodes[*b] {
		t.Fatalf("got same pointer %p", before.nodes[*a])
	}
	if err := applyTopology(top, []*resolver.Addr{a.Clone(), b.Clone()}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	current := topologyView(top)
	if current.nodes[*a] != before.nodes[*a] {
		t.Fatalf("got %p, want %p", current.nodes[*a], before.nodes[*a])
	}
	if current.nodes[*b] != before.nodes[*b] {
		t.Fatalf("got %p, want %p", current.nodes[*b], before.nodes[*b])
	}
}

func TestTopologyOwnsRoutingInputs(t *testing.T) {
	a := resolver.NewAddr("tcp", "cache.example:11211")
	top := newTestTopology(t, []*resolver.Addr{resolver.NewAddr("tcp", "other:11211")})
	if err := applyTopology(top, []*resolver.Addr{a}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	a.Network, a.Address = "udp", "changed:11211"
	view := topologyView(top)
	if !reflect.DeepEqual(*view.addrs[0], resolver.Addr{Network: "tcp", Address: "cache.example:11211"}) {
		t.Fatalf("got %#v, want %#v", *view.addrs[0], resolver.Addr{Network: "tcp", Address: "cache.example:11211"})
	}
	if _, ok := view.nodes[resolver.Addr{Network: "tcp", Address: "cache.example:11211"}]; !ok {
		t.Fatalf("%v does not contain %v", view.nodes, resolver.Addr{Network: "tcp", Address: "cache.example:11211"})
	}
}

func TestTopologyInvalidRefreshPreservesNodes(t *testing.T) {
	a := resolver.NewAddr("tcp", "a:11211")
	top := newTestTopology(t, []*resolver.Addr{a})
	before := topologyView(top)
	for _, addrs := range [][]*resolver.Addr{nil, {nil}, {a, a.Clone(), nil}} {
		if applyTopology(top, addrs) == nil {
			t.Fatalf("expected error, got nil")
		}
		if !reflect.DeepEqual(topologyView(top), before) {
			t.Fatalf("got %#v, want %#v", topologyView(top), before)
		}
	}
}

func TestTopologyResolveSkipsDuplicateNodes(t *testing.T) {
	a, b := resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211")
	udpA := resolver.NewAddr("udp", "a:11211")
	top := newTestTopology(t, []*resolver.Addr{a, b})
	before := topologyView(top)
	next := time.Now().Add(time.Minute)
	top.resolver = resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
		return resolver.ResolveResult{
			Generation: 2,
			Addrs:      []*resolver.Addr{b, b.Clone(), udpA, udpA.Clone(), a, a.Clone()},
		}, &next, nil
	})

	nextAt, err := top.resolve(t.Context())
	if err != nil {
		t.Fatalf("duplicate identities must not prevent publication: %v", err)
	}
	if !reflect.DeepEqual(nextAt, &next) {
		t.Fatalf("got %#v, want %#v", nextAt, &next)
	}
	view := topologyView(top)
	want := []*resolver.Addr{b, udpA, a}
	if !reflect.DeepEqual(view.addrs, want) {
		t.Fatalf("routing must preserve the first occurrence of each identity: got %#v, want %#v", view.addrs, want)
	}
	if !reflect.DeepEqual(view.generation, uint64(2)) {
		t.Fatalf("got %#v, want %#v", view.generation, uint64(2))
	}
	if len(view.nodes) != 3 {
		t.Fatalf("got len=%d, want %d", len(view.nodes), 3)
	}
	if view.nodes[*a] != before.nodes[*a] {
		t.Fatalf("got %p, want %p", view.nodes[*a], before.nodes[*a])
	}
	if view.nodes[*b] != before.nodes[*b] {
		t.Fatalf("got %p, want %p", view.nodes[*b], before.nodes[*b])
	}
	nodes, err := top.allNodes()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(nodes) != len(want) {
		t.Fatalf("broadcast must target each identity once: got len=%d, want %d", len(nodes), len(want))
	}
	for i, addr := range want {
		if !reflect.DeepEqual(nodes[i].addr, addr) {
			t.Fatalf("got %#v, want %#v", nodes[i].addr, addr)
		}
	}
}

func TestTopologyCloseDrainsRemovedNode(t *testing.T) {
	top := newTestTopology(t, []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")})
	n, err := top.pickNode(picker.NewCRC32HashPicker(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	raw := newTestConn()
	n.pool.createConn = func(context.Context) (memcachedConn, error) { return raw, nil }
	_, releaseFn, err := getTestNodeConn(t.Context(), n)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer releaseFn()
	if err := applyTopology(top, []*resolver.Addr{resolver.NewAddr("tcp", "b:11211")}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := top.close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(n.status(), nodeDraining) {
		t.Fatalf("got %#v, want %#v", n.status(), nodeDraining)
	}
	if !testIsZero(raw.closes.Load()) {
		t.Fatalf("shutdown preserves the borrowed connection: got non-zero %#v", raw.closes.Load())
	}
	releaseFn()
	requireNodeClosed(t, n)
	if !testEqualValues(raw.closes.Load(), 1) {
		t.Fatalf("got %#v, want %#v", raw.closes.Load(), 1)
	}
}

func TestTopologySelectionAndLookupUseSameMembership(t *testing.T) {
	entered, proceed := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(proceed) })
	defer finish()
	p := testPickerFunc(func(addrs []*resolver.Addr, _, _ []byte) (*resolver.Addr, error) {
		close(entered)
		<-proceed
		return addrs[0], nil
	})
	top := newTestTopology(t, []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")})
	raw := newTestConn()
	topologyView(top).nodes[resolver.Addr{Network: "tcp", Address: "a:11211"}].pool.createConn = func(context.Context) (memcachedConn, error) { return raw, nil }
	picked := make(chan struct{})
	var inst *node
	var pickErr error
	go func() {
		inst, pickErr = top.pickNode(p, nil, nil)
		close(picked)
	}()
	<-entered
	updated := make(chan error, 1)
	go func() {
		updated <- applyTopology(top, []*resolver.Addr{resolver.NewAddr("tcp", "b:11211")})
	}()
	// Mutex waits are not durable in synctest; use a real bounded wait.
	select {
	case err := <-updated:
		t.Fatalf("update split routing from node lookup: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	finish()
	<-picked
	if pickErr != nil {
		t.Fatalf("unexpected error: %v", pickErr)
	}
	if <-updated != nil {
		t.Fatalf("unexpected error: %v", <-updated)
	}
	cn, releaseFn, err := getTestNodeConn(context.Background(), inst)
	if !errors.Is(err, ErrInstanceAbnormal) {
		t.Fatalf("selection does not reserve a connection before removal: got error %v, want %v", err, ErrInstanceAbnormal)
	}
	if cn != nil {
		t.Fatalf("got %#v, want nil", cn)
	}
	if releaseFn != nil {
		t.Fatal("got non-nil releaseFn, want nil")
	}
	requireNodeClosed(t, inst)
}

func TestTopologyRemovalAndReaddUsesNewPool(t *testing.T) {
	a, b := resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211")
	top := newTestTopology(t, []*resolver.Addr{a})
	old := topologyView(top).nodes[*a]
	raw := newTestConn()
	old.pool.createConn = func(context.Context) (memcachedConn, error) { return raw, nil }
	_, releaseOld, err := getTestNodeConn(t.Context(), old)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer releaseOld()
	if err := applyTopology(top, []*resolver.Addr{b}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(old.status(), nodeDraining) {
		t.Fatalf("got %#v, want %#v", old.status(), nodeDraining)
	}
	cn, releaseFn, err := getTestNodeConn(t.Context(), old)
	if !errors.Is(err, ErrInstanceAbnormal) {
		t.Fatalf("removal rejects a selected node before borrowing: got error %v, want %v", err, ErrInstanceAbnormal)
	}
	if cn != nil {
		t.Fatalf("got %#v, want nil", cn)
	}
	if releaseFn != nil {
		t.Fatal("got non-nil releaseFn, want nil")
	}
	if err := applyTopology(top, []*resolver.Addr{a, b}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	current := topologyView(top).nodes[*a]
	if old == current {
		t.Fatalf("got same pointer %p", old)
	}
	if old.pool == current.pool {
		t.Fatalf("got same pointer %p", old.pool)
	}
	if !testIsZero(raw.closes.Load()) {
		t.Fatalf("got non-zero %#v", raw.closes.Load())
	}
	releaseOld()
	requireNodeClosed(t, old)
	if !testEqualValues(raw.closes.Load(), 1) {
		t.Fatalf("got %#v, want %#v", raw.closes.Load(), 1)
	}
	if !reflect.DeepEqual(current.status(), nodeAvailable) {
		t.Fatalf("got %#v, want %#v", current.status(), nodeAvailable)
	}
}

func TestTopologyRemovalDoesNotWaitForOtherNodes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211")
		top := newTestTopology(t, []*resolver.Addr{a, b})
		initial := topologyView(top)
		raw := newTestConn()
		initial.nodes[*b].pool.createConn = func(context.Context) (memcachedConn, error) { return raw, nil }
		_, release, err := getTestNodeConn(t.Context(), initial.nodes[*b])
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer release()
		done := make(chan error, 1)
		go func() { done <- applyTopology(top, []*resolver.Addr{b}) }()
		synctest.Wait()
		if len(done) != 1 {
			t.Fatalf("a lease on a retained node must not delay removal: got len=%d, want %d", len(done), 1)
		}
		if <-done != nil {
			t.Fatalf("unexpected error: %v", <-done)
		}
		requirePoolClosed(t, initial.nodes[*a].pool)
		if !testIsZero(raw.closes.Load()) {
			t.Fatalf("got non-zero %#v", raw.closes.Load())
		}
		release()
		if !reflect.DeepEqual(raw.pool.stats().IdleConns, 1) {
			t.Fatalf("got %#v, want %#v", raw.pool.stats().IdleConns, 1)
		}
	})
}

func TestTopologyRemovalRejectsBorrowingDuringIdleClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b, c := resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211"), resolver.NewAddr("tcp", "c:11211")
		top := newTestTopology(t, []*resolver.Addr{a, b, c})
		before := topologyView(top)
		proceed := make(chan struct{})
		finish := sync.OnceFunc(func() { close(proceed) })
		defer finish()

		for _, addr := range []*resolver.Addr{a, b} {
			n := before.nodes[*addr]
			raw := newTestConn()
			raw.onClose = func() { <-proceed }
			n.pool.createConn = func(context.Context) (memcachedConn, error) { return raw, nil }
			_, release, err := getTestNodeConn(t.Context(), n)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			release()
		}

		done := make(chan error, 1)
		go func() { done <- applyTopology(top, []*resolver.Addr{c}) }()
		synctest.Wait()
		if !reflect.DeepEqual(topologyView(top).addrs, []*resolver.Addr{c}) {
			t.Fatalf("got %#v, want %#v", topologyView(top).addrs, []*resolver.Addr{c})
		}
		for _, addr := range []*resolver.Addr{a, b} {
			n := before.nodes[*addr]
			cn, release, err := getTestNodeConn(t.Context(), n)
			if release != nil {
				release()
			}
			if !errors.Is(err, ErrInstanceAbnormal) {
				t.Fatalf("every removed node must reject borrowing while idle closes are blocked: got error %v, want %v", err, ErrInstanceAbnormal)
			}
			if cn != nil {
				t.Fatalf("got %#v, want nil", cn)
			}
			if !n.pool.stats().Closed {
				t.Fatalf("a slow close must not delay another node's pool shutdown")
			}
		}
		if len(done) != 1 {
			t.Fatalf("publication must not wait for idle connection closes: got len=%d, want %d", len(done), 1)
		}
		if <-done != nil {
			t.Fatalf("unexpected error: %v", <-done)
		}
		finish()
		synctest.Wait()
		for _, addr := range []*resolver.Addr{a, b} {
			if !reflect.DeepEqual(before.nodes[*addr].status(), nodeClosed) {
				t.Fatalf("got %#v, want %#v", before.nodes[*addr].status(), nodeClosed)
			}
		}
	})
}

func TestTopologyIdleCloseDoesNotDelayRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211")
		var calls atomic.Int32
		r := resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
			call := calls.Add(1)
			var nextAt *time.Time
			if call < 3 {
				next := time.Now().Add(time.Minute)
				nextAt = &next
			}
			if call == 1 {
				return resolver.ResolveResult{Addrs: []*resolver.Addr{a, b}}, nextAt, nil
			}
			return resolver.ResolveResult{Addrs: []*resolver.Addr{b}}, nextAt, nil
		})
		top, err := newTopology(t.Context(), "directory", r, time.Second, func(addr *resolver.Addr) *node {
			return newTestNode(t, addr, 4)
		}, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer func() {
			if err := top.close(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		}()
		removed := topologyView(top).nodes[*a]
		proceed := make(chan struct{})
		finish := sync.OnceFunc(func() { close(proceed) })
		defer finish()
		raw := newTestConn()
		raw.onClose = func() { <-proceed }
		removed.pool.createConn = func(context.Context) (memcachedConn, error) { return raw, nil }
		_, release, err := getTestNodeConn(t.Context(), removed)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		release()

		time.Sleep(time.Minute)
		synctest.Wait()
		if !reflect.DeepEqual(calls.Load(), int32(2)) {
			t.Fatalf("got %#v, want %#v", calls.Load(), int32(2))
		}
		if !reflect.DeepEqual(removed.status(), nodeDraining) {
			t.Fatalf("got %#v, want %#v", removed.status(), nodeDraining)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if !reflect.DeepEqual(calls.Load(), int32(3)) {
			t.Fatalf("the next discovery must run while a removed node's idle close is blocked: got %#v, want %#v", calls.Load(), int32(3))
		}
		finish()
		synctest.Wait()
		if !reflect.DeepEqual(removed.status(), nodeClosed) {
			t.Fatalf("got %#v, want %#v", removed.status(), nodeClosed)
		}
	})
}

func TestTopologyResolverScheduleAndError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		r := resolverFunc(func(ctx context.Context, target string) (resolver.ResolveResult, *time.Time, error) {
			if target != "http://directory" {
				return resolver.ResolveResult{}, nil, fmt.Errorf("unexpected target %q", target)
			}
			if _, ok := ctx.Deadline(); !ok {
				return resolver.ResolveResult{}, nil, errors.New("missing resolve deadline")
			}
			call := calls.Add(1)
			next := time.Now().Add(time.Hour)
			switch call {
			case 1:
				return resolver.ResolveResult{Addrs: []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")}}, &next, nil
			case 2:
				return resolver.ResolveResult{}, &next, errors.New("directory unavailable")
			default:
				return resolver.ResolveResult{Addrs: []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")}}, nil, nil
			}
		})
		top, err := newTopology(t.Context(), "http://directory", r, 5*time.Second, func(addr *resolver.Addr) *node { return newTestNode(t, addr, 4) }, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer func() {
			if err := top.close(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		}()
		synctest.Wait()
		if !reflect.DeepEqual(calls.Load(), int32(1)) {
			t.Fatalf("got %#v, want %#v", calls.Load(), int32(1))
		}
		time.Sleep(time.Hour - time.Second)
		synctest.Wait()
		if !reflect.DeepEqual(calls.Load(), int32(1)) {
			t.Fatalf("resolution must wait for the supplied schedule: got %#v, want %#v", calls.Load(), int32(1))
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if !reflect.DeepEqual(calls.Load(), int32(2)) {
			t.Fatalf("got %#v, want %#v", calls.Load(), int32(2))
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if !reflect.DeepEqual(calls.Load(), int32(3)) {
			t.Fatalf("an error with a retry schedule must continue discovery: got %#v, want %#v", calls.Load(), int32(3))
		}
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if !reflect.DeepEqual(calls.Load(), int32(3)) {
			t.Fatalf("a nil schedule stops discovery: got %#v, want %#v", calls.Load(), int32(3))
		}
	})
}

func TestTopologyResolverNilErrorScheduleStopsRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		r := resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
			calls++
			if calls == 1 {
				next := time.Now().Add(time.Minute)
				return resolver.ResolveResult{Addrs: []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")}}, &next, nil
			}
			return resolver.ResolveResult{}, nil, errors.New("stop refreshing")
		})
		top, err := newTopology(t.Context(), "directory", r, time.Second, func(addr *resolver.Addr) *node { return newTestNode(t, addr, 4) }, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer func() {
			if err := top.close(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		}()
		time.Sleep(time.Minute)
		synctest.Wait()
		if !reflect.DeepEqual(calls, 2) {
			t.Fatalf("got %#v, want %#v", calls, 2)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if !reflect.DeepEqual(calls, 2) {
			t.Fatalf("a nil schedule also stops discovery on error: got %#v, want %#v", calls, 2)
		}
	})
}

func TestTopologyResolverTimeoutAndClose(t *testing.T) {
	for _, initial := range []bool{true, false} {
		t.Run(map[bool]string{true: "initial", false: "background"}[initial], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				resolveErrors := make(chan error, 1)
				r := resolverFunc(func(ctx context.Context, _ string) (resolver.ResolveResult, *time.Time, error) {
					calls++
					if initial || calls > 1 {
						<-ctx.Done()
						resolveErrors <- ctx.Err()
						next := time.Now().Add(time.Minute)
						return resolver.ResolveResult{}, &next, ctx.Err()
					}
					next := time.Now().Add(time.Minute)
					return resolver.ResolveResult{Addrs: []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")}}, &next, nil
				})
				top, err := newTopology(t.Context(), "directory", r, time.Second, func(addr *resolver.Addr) *node { return newTestNode(t, addr, 4) }, nil)
				if initial {
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("got error %v, want %v", err, context.DeadlineExceeded)
					}
					if !errors.Is(<-resolveErrors, context.DeadlineExceeded) {
						t.Fatalf("got error %v, want %v", <-resolveErrors, context.DeadlineExceeded)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				if err := top.close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				synctest.Wait()
				if !errors.Is(<-resolveErrors, context.Canceled) {
					t.Fatalf("shutdown cancels the active resolve context: got error %v, want %v", <-resolveErrors, context.Canceled)
				}
				time.Sleep(2 * time.Minute)
				synctest.Wait()
				if !reflect.DeepEqual(calls, 2) {
					t.Fatalf("shutdown stops refreshing even when the resolver returns a retry time: got %#v, want %#v", calls, 2)
				}
				if err := top.close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				_, closedErr := top.allNodes()
				if !errors.Is(closedErr, ErrClientClosed) {
					t.Fatalf("got error %v, want %v", closedErr, ErrClientClosed)
				}
			})
		})
	}
}

func TestTopologyCloseStopsScheduledResolve(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		r := resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
			calls.Add(1)
			next := time.Now().Add(time.Minute)
			return resolver.ResolveResult{Addrs: []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")}}, &next, nil
		})
		top, err := newTopology(t.Context(), "directory", r, time.Second, func(addr *resolver.Addr) *node { return newTestNode(t, addr, 4) }, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer func() {
			if err := top.close(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		}()
		synctest.Wait()
		if !testEqualValues(calls.Load(), 1) {
			t.Fatalf("got %#v, want %#v", calls.Load(), 1)
		}

		if err := top.close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		synctest.Wait()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if !testEqualValues(calls.Load(), 1) {
			t.Fatalf("shutdown cancels the wait for the next scheduled resolve: got %#v, want %#v", calls.Load(), 1)
		}
	})
}

func TestTopologyResolverCopiesReturnedSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := resolver.NewAddr("tcp", "a:11211")
		top := newTestTopology(t, []*resolver.Addr{a})
		var calls atomic.Int32
		schedule := time.Now().Add(time.Hour)
		top.resolver = resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
			call := calls.Add(1)
			result := resolver.ResolveResult{Generation: 1, Addrs: []*resolver.Addr{a}}
			if call == 1 {
				return result, &schedule, nil
			}
			return result, nil, nil
		})
		next, err := top.resolve(t.Context())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if next == nil {
			t.Fatalf("got nil, want non-nil")
		}
		// Mutate before starting the loop so this ownership check has no data race.
		schedule = time.Now().Add(time.Minute)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go top.resolverLoop(ctx, next)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if !reflect.DeepEqual(int(calls.Load()), 1) {
			t.Fatalf("resolver-owned timestamp changes must not alter the captured schedule: got %#v, want %#v", int(calls.Load()), 1)
		}
		time.Sleep(58 * time.Minute)
		synctest.Wait()
		if !reflect.DeepEqual(int(calls.Load()), 2) {
			t.Fatalf("got %#v, want %#v", int(calls.Load()), 2)
		}
	})
}

func TestTopologyResolverBackgroundTimeoutAndRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		timeoutErrors := make(chan error, 1)
		r := resolverFunc(func(ctx context.Context, _ string) (resolver.ResolveResult, *time.Time, error) {
			call := calls.Add(1)
			next := time.Now().Add(time.Minute)
			if call == 1 {
				return resolver.ResolveResult{Generation: 1, Addrs: []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")}}, &next, nil
			}
			if call == 2 {
				<-ctx.Done()
				timeoutErrors <- ctx.Err()
				next = time.Now().Add(time.Minute)
				return resolver.ResolveResult{}, &next, ctx.Err()
			}
			return resolver.ResolveResult{Generation: 2, Addrs: []*resolver.Addr{resolver.NewAddr("tcp", "b:11211")}}, nil, nil
		})
		top, err := newTopology(t.Context(), "directory", r, time.Second, func(addr *resolver.Addr) *node { return newTestNode(t, addr, 4) }, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer func() {
			if err := top.close(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		}()
		initial := topologyView(top)
		time.Sleep(time.Minute)
		synctest.Wait()
		if !reflect.DeepEqual(calls.Load(), int32(2)) {
			t.Fatalf("got %#v, want %#v", calls.Load(), int32(2))
		}
		if !testIsEmpty(timeoutErrors) {
			t.Fatalf("got non-empty %#v", timeoutErrors)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if !errors.Is(<-timeoutErrors, context.DeadlineExceeded) {
			t.Fatalf("got error %v, want %v", <-timeoutErrors, context.DeadlineExceeded)
		}
		if !reflect.DeepEqual(topologyView(top), initial) {
			t.Fatalf("got %#v, want %#v", topologyView(top), initial)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if !reflect.DeepEqual(calls.Load(), int32(3)) {
			t.Fatalf("got %#v, want %#v", calls.Load(), int32(3))
		}
		view := topologyView(top)
		if len(view.addrs) != 1 {
			t.Fatalf("a successful retry must publish the recovered topology: got len=%d, want %d", len(view.addrs), 1)
		}
		if !reflect.DeepEqual(view.addrs[0].Address, "b:11211") {
			t.Fatalf("got %#v, want %#v", view.addrs[0].Address, "b:11211")
		}
		if !reflect.DeepEqual(view.generation, uint64(2)) {
			t.Fatalf("got %#v, want %#v", view.generation, uint64(2))
		}
	})
}

func TestTopologyResolveAcceptsCachedResultAfterTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		addr := resolver.NewAddr("tcp", "a:11211")
		top := newTestTopology(t, []*resolver.Addr{addr})
		before := topologyView(top)
		top.resolver = resolverFunc(func(ctx context.Context, _ string) (resolver.ResolveResult, *time.Time, error) {
			<-ctx.Done()
			next := time.Now().Add(time.Minute)
			return resolver.ResolveResult{Generation: 1, Addrs: []*resolver.Addr{addr}}, &next, nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		next, err := top.resolve(ctx)
		if err != nil {
			t.Fatalf("a resolver may recover a timeout with its complete cached result: %v", err)
		}
		if next == nil {
			t.Fatalf("got nil, want non-nil")
		}
		if !reflect.DeepEqual(topologyView(top), before) {
			t.Fatalf("got %#v, want %#v", topologyView(top), before)
		}
	})
}

func TestTopologyCloseRejectsLateResolveSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		top := newTestTopology(t, []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")})
		started := make(chan struct{})
		proceed := make(chan struct{})
		finish := sync.OnceFunc(func() { close(proceed) })
		defer finish()
		top.resolver = resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
			close(started)
			<-proceed
			// Discovery can finish successfully after the topology has closed.
			return resolver.ResolveResult{Generation: 2, Addrs: []*resolver.Addr{resolver.NewAddr("tcp", "b:11211")}}, nil, nil
		})
		finished := make(chan error, 1)
		go func() {
			_, err := top.resolve(t.Context())
			finished <- err
		}()
		<-started
		if err := top.close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		finish()
		err := <-finished
		if !errors.Is(err, ErrClientClosed) {
			t.Fatalf("a late result must not publish after shutdown: got error %v, want %v", err, ErrClientClosed)
		}
		_, closedErr := top.allNodes()
		if !errors.Is(closedErr, ErrClientClosed) {
			t.Fatalf("got error %v, want %v", closedErr, ErrClientClosed)
		}
		if !reflect.DeepEqual(topologyView(top).addrs[0].Address, "a:11211") {
			t.Fatalf("a late result must not replace retained fields: got %#v, want %#v", topologyView(top).addrs[0].Address, "a:11211")
		}
	})
}

func TestTopologyResolveGeneration(t *testing.T) {
	for _, test := range []struct {
		name       string
		generation uint64
	}{
		{name: "unversioned"},
		{name: "unchanged", generation: 1},
		{name: "changed", generation: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			a := resolver.NewAddr("tcp", "a:11211")
			b := resolver.NewAddr("tcp", "b:11211")
			top := newTestTopology(t, []*resolver.Addr{a})
			before := topologyView(top)
			next := time.Now().Add(time.Hour)
			top.resolver = resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
				return resolver.ResolveResult{Generation: test.generation, Addrs: []*resolver.Addr{b}}, &next, nil
			})
			gotNext, err := top.resolve(t.Context())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotNext == nil {
				t.Fatalf("got nil, want non-nil")
			}
			if !reflect.DeepEqual(*gotNext, next) {
				t.Fatalf("got %#v, want %#v", *gotNext, next)
			}
			if test.generation == 1 {
				if !reflect.DeepEqual(topologyView(top), before) {
					t.Fatalf("the same generation preserves the published topology: got %#v, want %#v", topologyView(top), before)
				}
			} else {
				view := topologyView(top)
				if len(view.addrs) != 1 {
					t.Fatalf("got len=%d, want %d", len(view.addrs), 1)
				}
				if !reflect.DeepEqual(view.addrs[0].Address, "b:11211") {
					t.Fatalf("got %#v, want %#v", view.addrs[0].Address, "b:11211")
				}
				if !reflect.DeepEqual(view.generation, test.generation) {
					t.Fatalf("got %#v, want %#v", view.generation, test.generation)
				}
				requireNodeClosed(t, before.nodes[*a])
			}
		})
	}
}

func TestTopologyOwnsResolverClose(t *testing.T) {
	for _, initialFailure := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "initial failure"}[initialFailure], func(t *testing.T) {
			r := &closingTopologyResolver{resolverFunc: func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
				if initialFailure {
					return resolver.ResolveResult{}, nil, errors.New("discovery failed")
				}
				return resolver.ResolveResult{Addrs: []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")}}, nil, nil
			}}
			top, err := newTopology(t.Context(), "directory", r, time.Second, func(addr *resolver.Addr) *node { return newTestNode(t, addr, 4) }, nil)
			if initialFailure {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if err := top.close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if err := top.close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			if !testEqualValues(r.closes.Load(), 1) {
				t.Fatalf("got %#v, want %#v", r.closes.Load(), 1)
			}
		})
	}
}

func TestTopologyResolvePublishesSuccessfulResultAfterCancellation(t *testing.T) {
	top := newTestTopology(t, []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")})
	before := topologyView(top)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	top.resolver = resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
		cancel()
		return resolver.ResolveResult{Generation: 2, Addrs: []*resolver.Addr{resolver.NewAddr("tcp", "b:11211")}}, nil, nil
	})
	_, err := top.resolve(ctx)
	if err != nil {
		t.Fatalf("a resolver's successful result remains publishable after cancellation: %v", err)
	}
	if err := ctx.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("got error %v, want %v", err, context.Canceled)
	}
	view := topologyView(top)
	if len(view.addrs) != 1 {
		t.Fatalf("got len=%d, want %d", len(view.addrs), 1)
	}
	if !reflect.DeepEqual(view.addrs[0].Address, "b:11211") {
		t.Fatalf("got %#v, want %#v", view.addrs[0].Address, "b:11211")
	}
	if !reflect.DeepEqual(view.generation, uint64(2)) {
		t.Fatalf("got %#v, want %#v", view.generation, uint64(2))
	}
	requireNodeClosed(t, before.nodes[resolver.Addr{Network: "tcp", Address: "a:11211"}])
}

type closingTopologyResolver struct {
	resolverFunc
	closes atomic.Int32
}

func (r *closingTopologyResolver) Close() error { r.closes.Add(1); return nil }

type resolverFunc func(context.Context, string) (resolver.ResolveResult, *time.Time, error)

func (resolverFunc) Close() error { return nil }

func (f resolverFunc) Resolve(ctx context.Context, target string) (resolver.ResolveResult, *time.Time, error) {
	return f(ctx, target)
}

type testPickerFunc func([]*resolver.Addr, []byte, []byte) (*resolver.Addr, error)

func (p testPickerFunc) Pick(addrs []*resolver.Addr, cmd, key []byte) (*resolver.Addr, error) {
	return p(addrs, cmd, key)
}

func newTestTopology(t *testing.T, addrs []*resolver.Addr, metrics ...*telemetry.Metrics) *topology {
	t.Helper()
	r := resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
		return resolver.ResolveResult{Addrs: addrs, Generation: 1}, nil, nil
	})
	var m *telemetry.Metrics
	if len(metrics) != 0 {
		m = metrics[0]
	}
	top, err := newTopology(t.Context(), "directory", r, time.Second, func(addr *resolver.Addr) *node {
		return newTestNode(t, addr, 4)
	}, m)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	t.Cleanup(func() {
		if err := top.close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	return top
}

type topologySnapshot struct {
	addrs      []*resolver.Addr
	nodes      map[resolver.Addr]*node
	generation uint64
}

// Match discovery's lock; published addresses remain immutable.
func topologyView(top *topology) topologySnapshot {
	top.mu.RLock()
	defer top.mu.RUnlock()
	return topologySnapshot{addrs: slices.Clone(top.cachedAddrs), nodes: maps.Clone(top.nodes), generation: top.generation}
}

func updateTopology(c *client, addrs []*resolver.Addr) error {
	return applyTopology(c.topology, addrs)
}

func applyTopology(top *topology, addrs []*resolver.Addr) error {
	return top.apply(context.Background(), resolver.ResolveResult{Addrs: addrs})
}

func TestTopologyEmitsDiscoveryMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		meter := &testutil.CaptureMeter{}
		initialAddrs := []*resolver.Addr{
			resolver.NewAddr("tcp", "a.example:11211"),
			resolver.NewAddr("tcp", "b.example:11211"),
		}
		calls := 0
		failure := errors.New("directory temporarily unavailable")
		r := resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
			calls++
			// Fake time exposes duration without waiting on a discovery schedule.
			time.Sleep(100 * time.Millisecond)
			switch calls {
			case 1:
				return resolver.ResolveResult{Generation: 1, Addrs: initialAddrs}, nil, nil
			case 2:
				return resolver.ResolveResult{}, nil, failure
			default:
				return resolver.ResolveResult{Generation: 2, Addrs: []*resolver.Addr{
					resolver.NewAddr("tcp", "b.example:11211"),
					resolver.NewAddr("tcp", "c.example:11211"),
					resolver.NewAddr("tcp", "d.example:11211"),
				}}, nil, nil
			}
		})
		top, err := newTopology(t.Context(), "directory", r, time.Second, func(addr *resolver.Addr) *node { return newTestNode(t, addr, 4) }, telemetry.NewConfig(telemetry.WithMeterProvider(meter.Provider())).Metrics())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		t.Cleanup(func() {
			if err := top.close(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
		if top.metrics == nil {
			t.Fatalf("got nil, want non-nil")
		}
		if !reflect.DeepEqual(meter.Values("memcached.discovery.resolve.calls"), []float64{1}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.discovery.resolve.calls"), []float64{1})
		}
		if !testIsEmpty(meter.Values("memcached.discovery.resolve.errors")) {
			t.Fatalf("got non-empty %#v", meter.Values("memcached.discovery.resolve.errors"))
		}
		firstSuccess := float64(time.Now().Unix())
		if !reflect.DeepEqual(meter.Values("memcached.discovery.resolve.last_success"), []float64{firstSuccess}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.discovery.resolve.last_success"), []float64{firstSuccess})
		}
		if !reflect.DeepEqual(meter.Values("memcached.topology.nodes"), []float64{2}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.topology.nodes"), []float64{2})
		}
		if !reflect.DeepEqual(meter.Values("memcached.topology.generation"), []float64{1}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.topology.generation"), []float64{1})
		}

		_, err = top.resolve(t.Context())
		if !errors.Is(err, failure) {
			t.Fatalf("got error %v, want %v", err, failure)
		}
		if !reflect.DeepEqual(meter.Values("memcached.discovery.resolve.calls"), []float64{1, 1}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.discovery.resolve.calls"), []float64{1, 1})
		}
		if !reflect.DeepEqual(meter.Values("memcached.discovery.resolve.errors"), []float64{1}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.discovery.resolve.errors"), []float64{1})
		}
		if !reflect.DeepEqual(meter.Values("memcached.discovery.resolve.last_success"), []float64{firstSuccess}) {
			t.Fatalf("failed discovery must preserve the last successful timestamp: got %#v, want %#v", meter.Values("memcached.discovery.resolve.last_success"), []float64{firstSuccess})
		}
		if !reflect.DeepEqual(meter.Values("memcached.topology.nodes"), []float64{2}) {
			t.Fatalf("failed discovery must preserve the current topology: got %#v, want %#v", meter.Values("memcached.topology.nodes"), []float64{2})
		}

		time.Sleep(time.Second)
		_, err = top.resolve(t.Context())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(meter.Values("memcached.discovery.resolve.calls"), []float64{1, 1, 1}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.discovery.resolve.calls"), []float64{1, 1, 1})
		}
		if !reflect.DeepEqual(meter.Values("memcached.discovery.resolve.errors"), []float64{1}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.discovery.resolve.errors"), []float64{1})
		}
		if !reflect.DeepEqual(meter.Values("memcached.discovery.resolve.duration"), []float64{0.1, 0.1, 0.1}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.discovery.resolve.duration"), []float64{0.1, 0.1, 0.1})
		}
		successes := meter.Values("memcached.discovery.resolve.last_success")
		if len(successes) != 2 {
			t.Fatalf("got len=%d, want %d", len(successes), 2)
		}
		if !reflect.DeepEqual(successes[0], firstSuccess) {
			t.Fatalf("got %#v, want %#v", successes[0], firstSuccess)
		}
		if !(successes[1] > firstSuccess) {
			t.Fatalf("got %v <= %v", successes[1], firstSuccess)
		}
		if !reflect.DeepEqual(meter.Values("memcached.topology.nodes"), []float64{2, 3}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.topology.nodes"), []float64{2, 3})
		}
		if !reflect.DeepEqual(meter.Values("memcached.topology.generation"), []float64{1, 2}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.topology.generation"), []float64{1, 2})
		}

		beforeClose := meter.Measurements()
		if err := top.close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := top.close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(meter.Measurements(), beforeClose) {
			t.Fatalf("close must not publish topology measurements: got %#v, want %#v", meter.Measurements(), beforeClose)
		}

		var clientID string
		for _, point := range meter.Measurements() {
			if !reflect.DeepEqual(point.Attributes.Len(), 1) {
				t.Fatalf("discovery attributes must not expose the target or topology: got %#v, want %#v", point.Attributes.Len(), 1)
			}
			id, ok := point.Attributes.Value("memcached.client.id")
			if !ok {
				t.Fatalf("got false, want true")
			}
			if id.AsString() == "" {
				t.Fatalf("got empty client id")
			}
			if clientID == "" {
				clientID = id.AsString()
			}
			if !reflect.DeepEqual(id.AsString(), clientID) {
				t.Fatalf("got %#v, want %#v", id.AsString(), clientID)
			}
		}
	})
}

func TestTopologyUnchangedGenerationOnlyUpdatesDiscoveryMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		meter := &testutil.CaptureMeter{}
		top := newTestTopology(t, []*resolver.Addr{
			resolver.NewAddr("tcp", "a.example:11211"),
			resolver.NewAddr("tcp", "b.example:11211"),
		}, telemetry.NewConfig(telemetry.WithMeterProvider(meter.Provider())).Metrics())
		top.resolver = resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
			time.Sleep(100 * time.Millisecond)
			// New address objects describe the same ordered topology.
			return resolver.ResolveResult{Generation: 1, Addrs: []*resolver.Addr{
				resolver.NewAddr("tcp", "a.example:11211"),
				resolver.NewAddr("tcp", "b.example:11211"),
			}}, nil, nil
		})
		firstSuccess := meter.Values("memcached.discovery.resolve.last_success")
		if len(firstSuccess) != 1 {
			t.Fatalf("got len=%d, want %d", len(firstSuccess), 1)
		}

		time.Sleep(time.Second)
		_, err := top.resolve(t.Context())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(meter.Values("memcached.discovery.resolve.calls"), []float64{1, 1}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.discovery.resolve.calls"), []float64{1, 1})
		}
		if !testIsEmpty(meter.Values("memcached.discovery.resolve.errors")) {
			t.Fatalf("got non-empty %#v", meter.Values("memcached.discovery.resolve.errors"))
		}
		successes := meter.Values("memcached.discovery.resolve.last_success")
		if len(successes) != 2 {
			t.Fatalf("got len=%d, want %d", len(successes), 2)
		}
		if !reflect.DeepEqual(successes[0], firstSuccess[0]) {
			t.Fatalf("got %#v, want %#v", successes[0], firstSuccess[0])
		}
		if !(successes[1] > successes[0]) {
			t.Fatalf("unchanged topology still counts as successful discovery: got %v <= %v", successes[1], successes[0])
		}
		if !reflect.DeepEqual(meter.Values("memcached.topology.generation"), []float64{1}) {
			t.Fatalf("an unchanged source generation must not emit another topology measurement: got %#v, want %#v", meter.Values("memcached.topology.generation"), []float64{1})
		}
		if !reflect.DeepEqual(meter.Values("memcached.topology.nodes"), []float64{2}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.topology.nodes"), []float64{2})
		}
	})
}

func TestTopologySourceGenerationChangeUpdatesGauge(t *testing.T) {
	meter := &testutil.CaptureMeter{}
	addrs := []*resolver.Addr{resolver.NewAddr("tcp", "a.example:11211")}
	top := newTestTopology(t, addrs, telemetry.NewConfig(telemetry.WithMeterProvider(meter.Provider())).Metrics())
	if err := top.apply(t.Context(), resolver.ResolveResult{Generation: 2, Addrs: addrs}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(meter.Values("memcached.topology.generation"), []float64{1, 2}) {
		t.Fatalf("source generation changes must be observable without replacing nodes: got %#v, want %#v", meter.Values("memcached.topology.generation"), []float64{1, 2})
	}
	if !reflect.DeepEqual(meter.Values("memcached.topology.nodes"), []float64{1, 1}) {
		t.Fatalf("got %#v, want %#v", meter.Values("memcached.topology.nodes"), []float64{1, 1})
	}
}

func TestTopologyMetricsDoNotBlockMembershipOperations(t *testing.T) {
	for _, operation := range []string{"routing", "broadcast", "retirement", "close"} {
		t.Run(operation, func(t *testing.T) {
			meter := &blockingTopologyMeter{CaptureMeter: &testutil.CaptureMeter{}, entered: make(chan struct{}), proceed: make(chan struct{})}
			metrics := telemetry.NewConfig(telemetry.WithMeterProvider(blockingTopologyMeterProvider{meter: meter})).Metrics()
			a, b := resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211")
			top := newTestTopology(t, []*resolver.Addr{a, b}, metrics)
			removed := topologyView(top).nodes[*a]
			idleClosed := make(chan struct{})
			raw := newTestConn()
			raw.onClose = func() { close(idleClosed) }
			removed.pool.createConn = func(context.Context) (memcachedConn, error) { return raw, nil }
			_, release, err := getTestNodeConn(t.Context(), removed)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			release()

			finish := sync.OnceFunc(func() { close(meter.proceed) })
			defer finish()
			meter.armed.Store(true)
			updated := make(chan error, 1)
			go func() {
				updated <- top.apply(t.Context(), resolver.ResolveResult{Addrs: []*resolver.Addr{b}, Generation: 2})
			}()
			select {
			case <-meter.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("topology update did not reach metric recording")
			}

			completed := make(chan error, 1)
			go func() {
				var err error
				switch operation {
				case "routing":
					var selected *node
					selected, err = top.pickNode(picker.NewCRC32HashPicker(), nil, nil)
					if err == nil && *selected.addr != *b {
						err = fmt.Errorf("routing selected %v instead of %v", selected.addr, b)
					}
				case "broadcast":
					var targets []*node
					targets, err = top.allNodes()
					if err == nil && (len(targets) != 1 || *targets[0].addr != *b) {
						err = errors.New("broadcast did not see the published topology")
					}
				case "retirement":
					<-idleClosed
				case "close":
					err = top.close()
				}
				completed <- err
			}()
			completedBeforeMetric := false
			select {
			case err := <-completed:
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				completedBeforeMetric = true
			case <-time.After(2 * time.Second):
			}
			finish()
			select {
			case err := <-updated:
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("topology update did not finish after metric recording resumed")
			}
			if !completedBeforeMetric {
				select {
				case err := <-completed:
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("%s did not finish after metric recording resumed", operation)
				}
			}
			if !completedBeforeMetric {
				t.Fatalf("%s must proceed while topology metric recording is blocked", operation)
			}
			if !reflect.DeepEqual(meter.Values("memcached.topology.nodes"), []float64{2, 1}) {
				t.Fatalf("got %#v, want %#v", meter.Values("memcached.topology.nodes"), []float64{2, 1})
			}
			if !reflect.DeepEqual(meter.Values("memcached.topology.generation"), []float64{1, 2}) {
				t.Fatalf("got %#v, want %#v", meter.Values("memcached.topology.generation"), []float64{1, 2})
			}
		})
	}
}

// blockingTopologyMeter lets initialization finish before blocking the update's
// node-count measurement until the test releases it.
type blockingTopologyMeter struct {
	*testutil.CaptureMeter
	armed            atomic.Bool
	entered, proceed chan struct{}
}

func (m *blockingTopologyMeter) Int64Gauge(name string, opts ...metric.Int64GaugeOption) (metric.Int64Gauge, error) {
	gauge, err := m.CaptureMeter.Int64Gauge(name, opts...)
	if name == "memcached.topology.nodes" {
		return blockingTopologyGauge{Int64Gauge: gauge, meter: m}, err
	}
	return gauge, err
}

type blockingTopologyGauge struct {
	metric.Int64Gauge
	meter *blockingTopologyMeter
}

func (g blockingTopologyGauge) Record(ctx context.Context, value int64, opts ...metric.RecordOption) {
	if g.meter.armed.Load() {
		close(g.meter.entered)
		<-g.meter.proceed
	}
	g.Int64Gauge.Record(ctx, value, opts...)
}

type blockingTopologyMeterProvider struct {
	noop.MeterProvider
	meter *blockingTopologyMeter
}

func (p blockingTopologyMeterProvider) Meter(string, ...metric.MeterOption) metric.Meter {
	return p.meter
}
