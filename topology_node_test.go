package memcached

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yeqown/memcached/resolver"
)

func TestNodeBorrowAllocationBudget(t *testing.T) {
	n := newTestNode(t, resolver.NewAddr("tcp", "a:11211"), 1)
	ctx := context.Background()
	allocs := testing.AllocsPerRun(100, func() {
		var borrowed borrowedConn
		if err := n.getConn(ctx, &borrowed); err != nil {
			t.Fatal(err)
		}
		borrowed.release()
	})
	if !(allocs <= float64(1)) {
		t.Fatalf("borrowing must only allocate the single-use release handle: got %v > %v", allocs, float64(1))
	}
}

func TestNodeConcurrentReleaseWaitsForCleanup(t *testing.T) {
	n := newTestNode(t, resolver.NewAddr("tcp", "a:11211"), 1)
	raw := newTestConn()
	closing, proceed := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	defer unblock.Do(func() { close(proceed) })
	raw.onClose = func() {
		close(closing)
		<-proceed
	}
	n.pool.createConn = func(context.Context) (memcachedConn, error) { return raw, nil }
	_, releaseFn, err := getTestNodeConn(t.Context(), n)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := n.close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	returned := make(chan struct{}, 2)
	go func() { releaseFn(); returned <- struct{}{} }()
	select {
	case <-closing:
	case <-time.After(time.Second):
		t.Fatal("release did not start connection cleanup")
	}
	started := make(chan struct{})
	go func() { close(started); releaseFn(); returned <- struct{}{} }()
	<-started
	var returnedEarly bool
	select {
	case <-returned:
		returnedEarly = true
	case <-time.After(20 * time.Millisecond):
	}
	unblock.Do(func() { close(proceed) })
	remaining := 2
	if returnedEarly {
		remaining--
	}
	for range remaining {
		select {
		case <-returned:
		case <-time.After(time.Second):
			t.Fatal("release did not finish after allowing cleanup")
		}
	}
	if returnedEarly {
		t.Fatalf("concurrent release calls must wait for cleanup to finish")
	}
	releaseFn()
	if !testEqualValues(raw.closes.Load(), 1) {
		t.Fatalf("got %#v, want %#v", raw.closes.Load(), 1)
	}
	if !reflect.DeepEqual(n.status(), nodeClosed) {
		t.Fatalf("got %#v, want %#v", n.status(), nodeClosed)
	}
	if !testIsZero(n.pool.stats().TotalConns) {
		t.Fatalf("got non-zero %#v", n.pool.stats().TotalConns)
	}
}

func TestNodeReleaseDoesNotRepeatPanic(t *testing.T) {
	n := newTestNode(t, resolver.NewAddr("tcp", "a:11211"), 1)
	raw := newTestConn()
	const failure = "connection close panicked"
	raw.onClose = func() { panic(failure) }
	n.pool.createConn = func(context.Context) (memcachedConn, error) { return raw, nil }
	_, releaseFn, err := getTestNodeConn(t.Context(), n)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := n.close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The deliberately panicking Close prevents the pool from releasing its slot.
	defer n.pool.releaseSlot()
	func() {
		defer func() {
			r := recover()
			if r != failure {
				t.Fatalf("got panic %#v, want %#v", r, failure)
			}
		}()
		releaseFn()
	}()
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("a completed release must not repeat an earlier panic")
			}
		}()
		releaseFn()
	}()
	if !testEqualValues(raw.closes.Load(), 1) {
		t.Fatalf("a panicking cleanup must not be retried: got %#v, want %#v", raw.closes.Load(), 1)
	}
}

func TestNodeCloseRejectsWaitingBorrow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := resolver.NewAddr("tcp", "a:11211")
		c := newTestClient(t, []*resolver.Addr{a}, WithMaxConns(1))
		n := clientView(c).nodes[*a]
		raw := newTestConn()
		n.pool.createConn = func(context.Context) (memcachedConn, error) { return raw, nil }
		_, releaseOwner, err := getTestNodeConn(t.Context(), n)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer releaseOwner()
		result := make(chan poolGetResult, 1)
		go func() {
			cn, releaseFn, err := getTestNodeConn(t.Context(), n)
			if releaseFn != nil {
				releaseFn()
			}
			result <- poolGetResult{cn, err}
		}()
		synctest.Wait()
		if !testIsEmpty(result) {
			t.Fatalf("got non-empty %#v", result)
		}
		if err := n.close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		got := <-result
		if got.err == nil {
			t.Fatalf("expected error, got nil")
		}
		if got.cn != nil {
			t.Fatalf("got %#v, want nil", got.cn)
		}
		if !reflect.DeepEqual(n.status(), nodeDraining) {
			t.Fatalf("got %#v, want %#v", n.status(), nodeDraining)
		}
		if !testIsZero(raw.closes.Load()) {
			t.Fatalf("got non-zero %#v", raw.closes.Load())
		}
		releaseOwner()
		if !reflect.DeepEqual(n.status(), nodeClosed) {
			t.Fatalf("got %#v, want %#v", n.status(), nodeClosed)
		}
		if !testEqualValues(raw.closes.Load(), 1) {
			t.Fatalf("got %#v, want %#v", raw.closes.Load(), 1)
		}
	})
}

func TestNodeCloseRejectsDialingBorrow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := resolver.NewAddr("tcp", "a:11211")
		c := newTestClient(t, []*resolver.Addr{a})
		n := clientView(c).nodes[*a]
		started, proceed := make(chan struct{}), make(chan struct{})
		raw := newTestConn()
		n.pool.createConn = func(context.Context) (memcachedConn, error) {
			close(started)
			<-proceed
			return raw, nil
		}
		result := make(chan poolGetResult, 1)
		go func() {
			cn, releaseFn, err := getTestNodeConn(t.Context(), n)
			if releaseFn != nil {
				releaseFn()
			}
			result <- poolGetResult{cn, err}
		}()
		<-started
		if err := n.close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(n.status(), nodeDraining) {
			t.Fatalf("dial reservation keeps draining incomplete: got %#v, want %#v", n.status(), nodeDraining)
		}
		close(proceed)
		got := <-result
		if got.err == nil {
			t.Fatalf("expected error, got nil")
		}
		if got.cn != nil {
			t.Fatalf("got %#v, want nil", got.cn)
		}
		if !testEqualValues(raw.closes.Load(), 1) {
			t.Fatalf("got %#v, want %#v", raw.closes.Load(), 1)
		}
		if !reflect.DeepEqual(n.status(), nodeClosed) {
			t.Fatalf("got %#v, want %#v", n.status(), nodeClosed)
		}
	})
}

func TestNodeConfirmsAvailabilityAfterPoolBorrow(t *testing.T) {
	a := resolver.NewAddr("tcp", "a:11211")
	n := newTestNode(t, a, 1)
	raw := newTestConn()
	n.pool.createConn = func(context.Context) (memcachedConn, error) {
		// Model close's interval between marking draining and stopping the pool.
		// The pool can still return a connection, but node must reject the borrow.
		n.state.Store(uint32(nodeDraining))
		return raw, nil
	}
	cn, releaseFn, err := getTestNodeConn(t.Context(), n)
	if releaseFn != nil {
		releaseFn()
	}
	if !errors.Is(err, ErrInstanceAbnormal) {
		t.Fatalf("got error %v, want %v", err, ErrInstanceAbnormal)
	}
	if cn != nil {
		t.Fatalf("got %#v, want nil", cn)
	}
	if releaseFn != nil {
		t.Fatal("got non-nil releaseFn, want nil")
	}
	if !reflect.DeepEqual(n.pool.stats().IdleConns, 1) {
		t.Fatalf("rejected connection must be returned: got %#v, want %#v", n.pool.stats().IdleConns, 1)
	}
	// Complete the pool shutdown after manually marking the node as draining.
	if err := n.pool.close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !testEqualValues(raw.closes.Load(), 1) {
		t.Fatalf("got %#v, want %#v", raw.closes.Load(), 1)
	}
	if !reflect.DeepEqual(n.status(), nodeClosed) {
		t.Fatalf("got %#v, want %#v", n.status(), nodeClosed)
	}
}

func getTestNodeConn(ctx context.Context, n *node) (memcachedConn, func(), error) {
	var borrowed borrowedConn
	if err := n.getConn(ctx, &borrowed); err != nil {
		return nil, nil, err
	}
	return borrowed.conn, borrowed.release, nil
}

func newTestNode(t *testing.T, addr *resolver.Addr, maxConns int) *node {
	t.Helper()
	n := &node{addr: addr.Clone()}
	n.pool = newConnPool(maxConns, maxConns, 0, 0, createTestConn)
	t.Cleanup(func() {
		if err := n.close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	return n
}

func requireNodeClosed(t *testing.T, n *node) {
	t.Helper()
	if !testWaitUntil(time.Second, time.Millisecond, func() bool { return n.status() == nodeClosed }) {
		t.Fatalf("node must finish asynchronous connection cleanup")
	}
	requirePoolClosed(t, n.pool)
}
