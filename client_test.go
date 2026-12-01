package memcached

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pkgerrors "github.com/pkg/errors"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	memcodec "github.com/yeqown/memcached/codec"
	"github.com/yeqown/memcached/internal/testutil"
	"github.com/yeqown/memcached/picker"
	"github.com/yeqown/memcached/resolver"
	"github.com/yeqown/memcached/telemetry"
)

func TestClientCloseConcurrent(t *testing.T) {
	c := newTestClient(t, []*resolver.Addr{
		resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211"),
	})
	initial := clientView(c)
	var conns []*testConn
	for _, n := range initial.nodes {
		raw := newTestConn()
		conns = append(conns, raw)
		n.pool.createConn = func(context.Context) (memcachedConn, error) { return raw, nil }
		cn, err := n.pool.get(t.Context())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := n.pool.put(cn); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	results := make(chan error, 20)
	for range cap(results) {
		go func() { results <- c.Close() }()
	}
	for range cap(results) {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("concurrent Close did not finish")
		}
	}
	for _, inst := range initial.nodes {
		requirePoolClosed(t, inst.pool)
	}
	for _, cn := range conns {
		if !testEqualValues(cn.closes.Load(), 1) {
			t.Fatalf("concurrent close must clean up each connection once: got %#v, want %#v", cn.closes.Load(), 1)
		}
	}
	_, closedErr := c.topology.allNodes()
	if !errors.Is(closedErr, ErrClientClosed) {
		t.Fatalf("got error %v, want %v", closedErr, ErrClientClosed)
	}
	_, err := c.Version(t.Context())
	if !errors.Is(err, ErrClientClosed) {
		t.Fatalf("got error %v, want %v", err, ErrClientClosed)
	}
}

func TestClientCloseAggregatesNodeErrors(t *testing.T) {
	firstErr, secondErr := errors.New("first node close failed"), errors.New("second node close failed")
	cc, err := New("a:11211,b:11211", WithMaxConns(1), WithMaxIdleConns(1))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The close errors are expected and checked below; cleanup must still run if setup fails.
	t.Cleanup(func() { _ = cc.Close() })
	c := cc.(*client)
	view := clientView(c)
	raws := make([]*testConn, 0, 2)
	for _, test := range []struct {
		address string
		err     error
	}{
		{address: "a:11211", err: firstErr},
		{address: "b:11211", err: secondErr},
	} {
		raw := newTestConn()
		raw.closeErr = test.err
		raws = append(raws, raw)
		n := view.nodes[resolver.Addr{Network: "tcp", Address: test.address}]
		n.pool.createConn = func(context.Context) (memcachedConn, error) { return raw, nil }
		cn, getErr := n.pool.get(t.Context())
		if getErr != nil {
			t.Fatalf("unexpected error: %v", getErr)
		}
		if err := n.pool.put(cn); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	closeErr := cc.Close()
	if !errors.Is(closeErr, firstErr) {
		t.Fatalf("got error %v, want %v", closeErr, firstErr)
	}
	if !errors.Is(closeErr, secondErr) {
		t.Fatalf("got error %v, want %v", closeErr, secondErr)
	}
	if err := cc.Close(); err != nil {
		t.Fatalf("repeated close must not retry node cleanup: %v", err)
	}
	for _, raw := range raws {
		if !testEqualValues(raw.closes.Load(), 1) {
			t.Fatalf("got %#v, want %#v", raw.closes.Load(), 1)
		}
	}
}

func TestClientAcceptsDuplicateInitialTopology(t *testing.T) {
	a := resolver.NewAddr("tcp", "a:11211")
	cc, err := New("directory", WithResolver(resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
		return resolver.ResolveResult{Generation: 1, Addrs: []*resolver.Addr{a, a.Clone()}}, nil, nil
	})))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	t.Cleanup(func() {
		if err := cc.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	top := cc.(*client).topology
	view := topologyView(top)
	if !reflect.DeepEqual(view.addrs, []*resolver.Addr{a}) {
		t.Fatalf("got %#v, want %#v", view.addrs, []*resolver.Addr{a})
	}
	if len(view.nodes) != 1 {
		t.Fatalf("got len=%d, want %d", len(view.nodes), 1)
	}
	if !reflect.DeepEqual(view.generation, uint64(1)) {
		t.Fatalf("got %#v, want %#v", view.generation, uint64(1))
	}
	nodes, err := top.allNodes()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("duplicate initial members must not create duplicate broadcast targets: got len=%d, want %d", len(nodes), 1)
	}
	if !reflect.DeepEqual(nodes[0].addr, a) {
		t.Fatalf("got %#v, want %#v", nodes[0].addr, a)
	}
}

func TestClientRejectsInvalidInitialTopology(t *testing.T) {
	for _, test := range []struct {
		name  string
		addrs []*resolver.Addr
	}{
		{name: "empty"},
		{name: "nil node", addrs: []*resolver.Addr{nil}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc, err := New("directory", WithResolver(resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
				return resolver.ResolveResult{Addrs: test.addrs}, nil, nil
			})))
			if cc != nil {
				if err := cc.Close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			if !errors.Is(err, ErrInvalidAddress) {
				t.Fatalf("got error %v, want %v", err, ErrInvalidAddress)
			}
			if cc != nil {
				t.Fatalf("got %#v, want nil", cc)
			}
		})
	}
}

func TestClientResolverCustomInitialTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := resolverFunc(func(ctx context.Context, _ string) (resolver.ResolveResult, *time.Time, error) {
			select {
			case <-time.After(6 * time.Second):
				return resolver.ResolveResult{Addrs: []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")}}, nil, nil
			case <-ctx.Done():
				return resolver.ResolveResult{}, nil, ctx.Err()
			}
		})
		c, err := New("directory", WithResolver(r), WithResolveTimeout(10*time.Second))
		if err != nil {
			t.Fatalf("the configured timeout must also apply during initialization: %v", err)
		}
		if err := c.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestClientResolverOwnsLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		r := resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
			call := calls.Add(1)
			if call == 3 {
				return resolver.ResolveResult{Addrs: []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")}}, nil, nil
			}
			next := time.Now().Add(time.Hour)
			if call == 2 {
				next = time.Now().Add(30 * time.Minute)
			}
			return resolver.ResolveResult{Addrs: []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")}}, &next, nil
		})
		initialCtx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cc, err := NewWithContext(initialCtx, "directory", WithResolver(r))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		defer func() {
			if err := cc.Close(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		}()
		cancel()
		time.Sleep(time.Hour)
		synctest.Wait()
		if !reflect.DeepEqual(int(calls.Load()), 2) {
			t.Fatalf("canceling the constructor context must not stop background discovery: got %#v, want %#v", int(calls.Load()), 2)
		}
		time.Sleep(29 * time.Minute)
		synctest.Wait()
		if !reflect.DeepEqual(int(calls.Load()), 2) {
			t.Fatalf("got %#v, want %#v", int(calls.Load()), 2)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if !reflect.DeepEqual(int(calls.Load()), 3) {
			t.Fatalf("unchanged topology must still use the new schedule: got %#v, want %#v", int(calls.Load()), 3)
		}
	})
}

func TestClientStaticResolverRemainsUsableWithoutRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cc, err := New("a:11211")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		c := cc.(*client)
		defer func() {
			if err := c.Close(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		}()
		time.Sleep(time.Hour)
		synctest.Wait()
		if len(clientView(c).addrs) != 1 {
			t.Fatalf("static resolution must publish its node: got len=%d, want %d", len(clientView(c).addrs), 1)
		}
		inst, err := c.topology.pickNode(c.options.picker, nil, nil)
		if err != nil {
			t.Fatalf("finishing static resolution must not close the client: %v", err)
		}
		if !reflect.DeepEqual(inst.addr.Address, "a:11211") {
			t.Fatalf("got %#v, want %#v", inst.addr.Address, "a:11211")
		}
		if err := c.Close(); err != nil {
			t.Fatalf("shutdown must not wait for an unstarted resolver loop: %v", err)
		}
		_, err = c.topology.pickNode(c.options.picker, nil, nil)
		if !errors.Is(err, ErrClientClosed) {
			t.Fatalf("got error %v, want %v", err, ErrClientClosed)
		}
	})
}

func TestNewWithContextPublishesInitialTopology(t *testing.T) {
	for _, generation := range []uint64{0, 7} {
		t.Run(fmt.Sprint(generation), func(t *testing.T) {
			addr := resolver.NewAddr("tcp", "cache.example:11211")
			r := resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
				return resolver.ResolveResult{Generation: generation, Addrs: []*resolver.Addr{addr}}, nil, nil
			})
			cc, err := NewWithContext(t.Context(), "directory", WithResolver(r))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			t.Cleanup(func() {
				if err := cc.Close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})
			c := cc.(*client)
			view := clientView(c)
			if len(view.addrs) != 1 {
				t.Fatalf("got len=%d, want %d", len(view.addrs), 1)
			}
			if !reflect.DeepEqual(*view.addrs[0], *addr) {
				t.Fatalf("got %#v, want %#v", *view.addrs[0], *addr)
			}
			if !reflect.DeepEqual(view.generation, generation) {
				t.Fatalf("got %#v, want %#v", view.generation, generation)
			}
			inst, err := c.topology.pickNode(c.options.picker, nil, []byte("key"))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(*inst.addr, *addr) {
				t.Fatalf("got %#v, want %#v", *inst.addr, *addr)
			}
		})
	}
}

func TestCompressionDisablesAppendPrepend(t *testing.T) {
	c := &client{options: newClientOptions()}
	c.options.codec = mustCompressCodec(t, memcodec.CompressionAlgorithmDeflate, 0, 6)
	for _, operation := range []string{"append", "prepend", "meta append", "meta prepend"} {
		t.Run(operation, func(t *testing.T) {
			var err error
			switch operation {
			case "append":
				err = c.Append(t.Context(), "key", []byte("value"), 0, 0)
			case "prepend":
				err = c.Prepend(t.Context(), "key", []byte("value"), 0, 0)
			default:
				mode := MetaSetModeAppend
				if operation == "meta prepend" {
					mode = MetaSetModePrepend
				}
				var item *MetaItem
				item, err = c.MetaSet(t.Context(), []byte("key"), []byte("value"), MetaSetFlagModeSwitch(mode))
				if item != nil {
					t.Fatalf("got %#v, want nil", item)
				}
			}
			if !errors.Is(err, ErrNotSupported) {
				t.Fatalf("got error %v, want %v", err, ErrNotSupported)
			}
		})
	}
}

func pickTestConn(ctx context.Context, c *client, cmd, key []byte) (*resolver.Addr, memcachedConn, func(), error) {
	var borrowed borrowedConn
	addr, err := c.pickConn(ctx, cmd, key, &borrowed)
	if err != nil {
		return addr, nil, nil, err
	}
	return addr, borrowed.conn, borrowed.release, nil
}

func TestClientPickConnReleaseDrainsNodeOnce(t *testing.T) {
	a := resolver.NewAddr("tcp", "a:11211")
	c := newTestClient(t, []*resolver.Addr{a})
	n := clientView(c).nodes[*a]
	raw := newTestConn()
	n.pool.createConn = func(context.Context) (memcachedConn, error) { return raw, nil }
	addr, cn, releaseFn, err := pickTestConn(t.Context(), c, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer releaseFn()
	if !reflect.DeepEqual(addr, a) {
		t.Fatalf("got %#v, want %#v", addr, a)
	}
	if cn != raw {
		t.Fatalf("got %p, want %p", cn, raw)
	}
	if err := updateTopology(c, []*resolver.Addr{resolver.NewAddr("tcp", "b:11211")}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !testIsZero(raw.closes.Load()) {
		t.Fatalf("the lease preserves the borrowed connection during shutdown: got non-zero %#v", raw.closes.Load())
	}
	releaseFn()
	releaseFn()
	requireNodeClosed(t, n)
	if !testEqualValues(raw.closes.Load(), 1) {
		t.Fatalf("got %#v, want %#v", raw.closes.Load(), 1)
	}
}

func TestClientPickConnRoutingFailureReturnsNoAddr(t *testing.T) {
	c := newTestClient(t, []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")})
	if err := c.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	addr, cn, releaseFn, err := pickTestConn(t.Context(), c, nil, nil)
	if !errors.Is(err, ErrClientClosed) {
		t.Fatalf("got error %v, want %v", err, ErrClientClosed)
	}
	if addr != nil {
		t.Fatalf("got %#v, want nil", addr)
	}
	if cn != nil {
		t.Fatalf("got %#v, want nil", cn)
	}
	if releaseFn != nil {
		t.Fatal("got non-nil releaseFn, want nil")
	}
}

func TestClientPickConnFailureDoesNotLeakRemovedNode(t *testing.T) {
	for _, stage := range []string{"dial failure", "interrupted pool wait"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := resolver.NewAddr("tcp", "a:11211")
				c := newTestClient(t, []*resolver.Addr{a}, WithMaxConns(1))
				n := clientView(c).nodes[*a]
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				failure := pkgerrors.New("dial failed")
				proceed := make(chan struct{})
				var releaseOwner func()
				if stage == "interrupted pool wait" {
					n.pool.createConn = func(context.Context) (memcachedConn, error) {
						return newTestConn(), nil
					}
					var err error
					_, _, releaseOwner, err = pickTestConn(ctx, c, nil, nil)
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					defer releaseOwner()
					failure = nil
				} else {
					n.pool.createConn = func(context.Context) (memcachedConn, error) {
						<-proceed
						return nil, failure
					}
				}
				done := make(chan poolGetResult, 1)
				go func() {
					_, cn, releaseFn, err := pickTestConn(ctx, c, nil, nil)
					if releaseFn != nil {
						releaseFn()
					}
					done <- poolGetResult{cn, err}
				}()
				synctest.Wait()
				if !testIsEmpty(done) {
					t.Fatalf("got non-empty %#v", done)
				}
				if err := updateTopology(c, []*resolver.Addr{resolver.NewAddr("tcp", "b:11211")}); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if releaseOwner == nil {
					close(proceed)
				}
				got := <-done
				if got.cn != nil {
					t.Fatalf("got %#v, want nil", got.cn)
				}
				if failure != nil {
					if !errors.Is(got.err, failure) {
						t.Fatalf("got error %v, want %v", got.err, failure)
					}
				} else {
					if got.err == nil || !strings.Contains(got.err.Error(), "connection pool is closed") {
						t.Fatalf("error %v does not contain %v", got.err, "connection pool is closed")
					}
				}
				if releaseOwner != nil {
					releaseOwner()
				}
				requireNodeClosed(t, n)
			})
		})
	}
}

func TestClientDispatchWithoutTracingDoesNotAllocateForKey(t *testing.T) {
	for _, metricsEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("metrics=%t", metricsEnabled), func(t *testing.T) {
			c := newTestClient(t, []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")})
			if metricsEnabled {
				c.metrics = telemetry.NewConfig(telemetry.WithMeterProvider(metricnoop.NewMeterProvider())).Metrics()
			}
			// A closed client isolates telemetry allocations from connection and I/O work.
			if err := c.Close(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			ctx := t.Context()
			req, resp := &request{cmd: []byte("get")}, &response{}
			var requestErr error
			measure := func(key []byte) float64 {
				req.key = key
				return testing.AllocsPerRun(100, func() {
					requestErr = c.dispatchRequest(ctx, req, resp)
				})
			}
			withoutKey := measure(nil)
			if !errors.Is(requestErr, ErrClientClosed) {
				t.Fatalf("got error %v, want %v", requestErr, ErrClientClosed)
			}
			withKey := measure([]byte(strings.Repeat("k", 250)))
			if !errors.Is(requestErr, ErrClientClosed) {
				t.Fatalf("got error %v, want %v", requestErr, ErrClientClosed)
			}
			if !reflect.DeepEqual(withKey, withoutKey) {
				t.Fatalf("request keys must not add allocations when tracing is disabled: got %#v, want %#v", withKey, withoutKey)
			}
		})
	}
}

func TestClientDispatchRecordsBorrowingAndRequestResult(t *testing.T) {
	for _, stage := range []string{"success", "routing failure", "borrow failure", "send failure", "receive failure"} {
		for _, tracingEnabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/tracing=%t", stage, tracingEnabled), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a := resolver.NewAddr("tcp", "a:11211")
					c := newTestClient(t, []*resolver.Addr{a})
					n := clientView(c).nodes[*a]
					span := &requestTraceSpan{Span: trace.SpanFromContext(t.Context())}
					provider := &requestTraceProvider{
						TracerProvider: noop.NewTracerProvider(),
						tracer:         &requestTracer{Tracer: noop.NewTracerProvider().Tracer("test"), span: span},
					}
					meter := &testutil.CaptureMeter{}
					cfg := telemetry.NewConfig(telemetry.WithTracerProvider(provider), telemetry.WithMeterProvider(meter.Provider()))
					c.metrics = cfg.Metrics()
					if tracingEnabled {
						c.tracer = cfg.Tracer()
					}
					failure := pkgerrors.New("request failed")
					raw := newTestConn()
					raw.respond = func([]byte) ([]byte, error) {
						if !testIsZero(span.ends) {
							t.Fatalf("request I/O must run before ending its span: got non-zero %#v", span.ends)
						}
						if !testIsEmpty(meter.Values("memcached.operation.calls")) {
							t.Fatalf("got non-empty %#v", meter.Values("memcached.operation.calls"))
						}
						time.Sleep(200 * time.Millisecond)
						if stage == "send failure" {
							return nil, failure
						}
						return []byte("VERSION test\r\n"), nil
					}
					if stage == "receive failure" {
						raw.readErr = failure
					}
					n.pool.createConn = func(ctx context.Context) (memcachedConn, error) {
						if tracingEnabled {
							if trace.SpanFromContext(ctx) != span {
								t.Fatalf("borrowing must use the request span context: got %p, want %p", trace.SpanFromContext(ctx), span)
							}
						}
						time.Sleep(100 * time.Millisecond)
						if stage == "borrow failure" {
							return nil, failure
						}
						return raw, nil
					}
					wantDuration := 300 * time.Millisecond
					switch stage {
					case "routing failure":
						failure = ErrClientClosed
						if err := c.Close(); err != nil {
							t.Fatalf("unexpected error: %v", err)
						}
						wantDuration = 0
					case "borrow failure":
						wantDuration = 100 * time.Millisecond
					}

					version, err := c.Version(t.Context())
					wantServer, wantNetwork := a.Address, a.Network
					if stage == "routing failure" {
						wantServer, wantNetwork = "", ""
					}
					if tracingEnabled {
						if !reflect.DeepEqual(span.attributes["net.peer.name"].AsString(), wantServer) {
							t.Fatalf("got %#v, want %#v", span.attributes["net.peer.name"].AsString(), wantServer)
						}
						if !reflect.DeepEqual(span.attributes["net.transport"].AsString(), wantNetwork) {
							t.Fatalf("got %#v, want %#v", span.attributes["net.transport"].AsString(), wantNetwork)
						}
					}
					for _, measurement := range meter.Measurements() {
						if !strings.HasPrefix(measurement.Name, "memcached.operation.") {
							continue
						}
						operation, exists := measurement.Attributes.Value("db.operation")
						if !exists {
							t.Fatalf("%s must have an operation attribute", measurement.Name)
						}
						if !reflect.DeepEqual(operation.AsString(), "version") {
							t.Fatalf("%s", measurement.Name)
						}
						server, exists := measurement.Attributes.Value("net.peer.name")
						if !exists {
							t.Fatalf("%s must have a server attribute", measurement.Name)
						}
						if !reflect.DeepEqual(server.AsString(), wantServer) {
							t.Fatalf("%s", measurement.Name)
						}
					}
					if tracingEnabled {
						if !reflect.DeepEqual(span.duration, wantDuration) {
							t.Fatalf("duration includes borrowing and request I/O: got %#v, want %#v", span.duration, wantDuration)
						}
						if !reflect.DeepEqual(span.ends, 1) {
							t.Fatalf("got %#v, want %#v", span.ends, 1)
						}
					}
					if !reflect.DeepEqual(meter.Values("memcached.operation.calls"), []float64{1}) {
						t.Fatalf("got %#v, want %#v", meter.Values("memcached.operation.calls"), []float64{1})
					}
					if !reflect.DeepEqual(meter.Values("memcached.operation.duration"), []float64{wantDuration.Seconds()}) {
						t.Fatalf("got %#v, want %#v", meter.Values("memcached.operation.duration"), []float64{wantDuration.Seconds()})
					}
					if stage == "success" {
						if err != nil {
							t.Fatalf("unexpected error: %v", err)
						}
						if !reflect.DeepEqual(version, "test") {
							t.Fatalf("got %#v, want %#v", version, "test")
						}
						if tracingEnabled {
							if span.err != nil {
								t.Fatalf("got %#v, want nil", span.err)
							}
							if !reflect.DeepEqual(span.status, codes.Ok) {
								t.Fatalf("got %#v, want %#v", span.status, codes.Ok)
							}
						}
						if !testIsEmpty(meter.Values("memcached.operation.errors")) {
							t.Fatalf("got non-empty %#v", meter.Values("memcached.operation.errors"))
						}
					} else {
						if !errors.Is(err, failure) {
							t.Fatalf("got error %v, want %v", err, failure)
						}
						if tracingEnabled {
							if !errors.Is(span.err, failure) {
								t.Fatalf("got error %v, want %v", span.err, failure)
							}
							if !reflect.DeepEqual(span.status, codes.Error) {
								t.Fatalf("got %#v, want %#v", span.status, codes.Error)
							}
						}
						if !reflect.DeepEqual(meter.Values("memcached.operation.errors"), []float64{1}) {
							t.Fatalf("got %#v, want %#v", meter.Values("memcached.operation.errors"), []float64{1})
						}
					}
					if stage != "routing failure" && stage != "borrow failure" {
						if !reflect.DeepEqual(raw.pool.stats().IdleConns, 1) {
							t.Fatalf("dispatch must release the borrowed connection: got %#v, want %#v", raw.pool.stats().IdleConns, 1)
						}
					}
				})
			})
		}
	}
}

type requestTraceProvider struct {
	trace.TracerProvider
	tracer trace.Tracer
}

func (p *requestTraceProvider) Tracer(string, ...trace.TracerOption) trace.Tracer {
	return p.tracer
}

type requestTracer struct {
	trace.Tracer
	span *requestTraceSpan
}

func (t *requestTracer) Start(ctx context.Context, _ string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	t.span.start = time.Now()
	cfg := trace.NewSpanStartConfig(opts...)
	t.span.SetAttributes(cfg.Attributes()...)
	return trace.ContextWithSpan(ctx, t.span), t.span
}

type requestTraceSpan struct {
	trace.Span
	start    time.Time
	duration time.Duration
	ends     int
	status   codes.Code
	err      error

	attributes map[attribute.Key]attribute.Value
}

func (s *requestTraceSpan) SetAttributes(attrs ...attribute.KeyValue) {
	if s.attributes == nil {
		s.attributes = make(map[attribute.Key]attribute.Value)
	}
	for _, attr := range attrs {
		s.attributes[attr.Key] = attr.Value
	}
}

func (s *requestTraceSpan) End(...trace.SpanEndOption) {
	s.ends++
	s.duration = time.Since(s.start)
}

func (s *requestTraceSpan) SetStatus(code codes.Code, _ string) { s.status = code }

func (s *requestTraceSpan) RecordError(err error, _ ...trace.EventOption) {
	s.err = err
}

func TestClientDispatchRecordsIOErrors(t *testing.T) {
	for _, stage := range []string{"send", "receive"} {
		t.Run(stage, func(t *testing.T) {
			failure := errors.New("transport failed")
			raw := newTestConn()
			if stage == "send" {
				raw.writeErr = failure
			} else {
				raw.readErr = failure
			}
			c := clientWithConn(t, raw)
			span := &requestTraceSpan{Span: trace.SpanFromContext(t.Context())}
			provider := &requestTraceProvider{
				TracerProvider: noop.NewTracerProvider(),
				tracer:         &requestTracer{Tracer: noop.NewTracerProvider().Tracer("test"), span: span},
			}
			c.tracer = telemetry.NewConfig(telemetry.WithTracerProvider(provider)).Tracer()
			_, err := c.Version(t.Context())
			if !errors.Is(err, failure) {
				t.Fatalf("got error %v, want %v", err, failure)
			}
			if !errors.Is(span.err, failure) {
				t.Fatalf("got error %v, want %v", span.err, failure)
			}
			if !reflect.DeepEqual(span.status, codes.Error) {
				t.Fatalf("got %#v, want %#v", span.status, codes.Error)
			}
			if !reflect.DeepEqual(span.ends, 1) {
				t.Fatalf("got %#v, want %#v", span.ends, 1)
			}
			if !reflect.DeepEqual(raw.pool.stats().IdleConns, 1) {
				t.Fatalf("got %#v, want %#v", raw.pool.stats().IdleConns, 1)
			}
		})
	}
}

func TestClientRequestsKeepSelectedNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211")
		started, proceed := make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(proceed) })
		defer finish()
		rawA := newTestConn()
		rawA.respond = func([]byte) ([]byte, error) {
			close(started)
			<-proceed
			return []byte("VERSION a\r\n"), nil
		}
		c := newTestClient(t, []*resolver.Addr{a})
		old := clientView(c).nodes[*a]
		old.pool.createConn = func(context.Context) (memcachedConn, error) { return rawA, nil }
		type result struct {
			version string
			err     error
		}
		done := make(chan result, 1)
		go func() { v, err := c.Version(t.Context()); done <- result{v, err} }()
		<-started
		if err := updateTopology(c, []*resolver.Addr{b}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !testIsZero(rawA.closes.Load()) {
			t.Fatalf("the selected request keeps its lease: got non-zero %#v", rawA.closes.Load())
		}
		rawB := newTestConn([]byte("VERSION b\r\n"))
		clientView(c).nodes[*b].pool.createConn = func(context.Context) (memcachedConn, error) { return rawB, nil }
		v, err := c.Version(t.Context())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(v, "b") {
			t.Fatalf("got %#v, want %#v", v, "b")
		}
		finish()
		got := <-done
		if got.err != nil {
			t.Fatalf("unexpected error: %v", got.err)
		}
		if !reflect.DeepEqual(got.version, "a") {
			t.Fatalf("got %#v, want %#v", got.version, "a")
		}
		requireNodeClosed(t, old)
		if !testEqualValues(rawA.closes.Load(), 1) {
			t.Fatalf("got %#v, want %#v", rawA.closes.Load(), 1)
		}
	})
}

func TestClientRejectsPickerOutsideActiveAddresses(t *testing.T) {
	for name, result := range map[string]*resolver.Addr{"nil": nil, "outside": resolver.NewAddr("tcp", "b:11211")} {
		t.Run(name, func(t *testing.T) {
			pickerFunc := testPickerFunc(func([]*resolver.Addr, []byte, []byte) (*resolver.Addr, error) { return result, nil })
			c := newTestClient(t, []*resolver.Addr{resolver.NewAddr("tcp", "a:11211")}, WithPicker(pickerFunc))
			_, err := c.Version(context.Background())
			if !errors.Is(err, ErrInvalidAddress) {
				t.Fatalf("got error %v, want %v", err, ErrInvalidAddress)
			}
			for _, p := range clientView(c).nodes {
				if !testIsZero(p.pool.stats().TotalConns) {
					t.Fatalf("got non-zero %#v", p.pool.stats().TotalConns)
				}
			}
		})
	}
}

func TestClientBroadcastRejectsRemovedUnborrowedTarget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211")
		c := newTestClient(t, []*resolver.Addr{a, b})
		initial := clientView(c)
		first := initial.nodes[resolver.Addr{Network: "tcp", Address: "a:11211"}]
		second := initial.nodes[resolver.Addr{Network: "tcp", Address: "b:11211"}]
		started, proceed := make(chan struct{}), make(chan struct{})
		finish := sync.OnceFunc(func() { close(proceed) })
		defer finish()
		rawA := newTestConn()
		rawB := newTestConn()
		first.pool.createConn = func(ctx context.Context) (memcachedConn, error) {
			close(started)
			select {
			case <-proceed:
				return rawA, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		second.pool.createConn = func(context.Context) (memcachedConn, error) { return rawB, nil }
		called := make(chan *connPool, 2)
		done := make(chan error, 1)
		go func() {
			done <- c.broadcastRequest(context.Background(), func(_ context.Context, cn memcachedConn) error {
				called <- cn.getConnPool()
				return nil
			}, "test")
		}()
		<-started
		synctest.Wait()
		if <-called != second.pool {
			t.Fatalf("got %p, want %p", <-called, second.pool)
		}
		if err := updateTopology(c, []*resolver.Addr{b, resolver.NewAddr("tcp", "c:11211")}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		finish()
		if <-done == nil {
			t.Fatalf("removal rejects a target that is still dialing")
		}
		if !testIsEmpty(called) {
			t.Fatalf("removed and newly added targets must not execute: got non-empty %#v", called)
		}
		requireNodeClosed(t, first)
		if !testEqualValues(rawA.closes.Load(), 1) {
			t.Fatalf("got %#v, want %#v", rawA.closes.Load(), 1)
		}
		if !testIsZero(rawB.closes.Load()) {
			t.Fatalf("the retained node keeps its idle connection: got non-zero %#v", rawB.closes.Load())
		}
		if !testIsZero(clientView(c).nodes[resolver.Addr{Network: "tcp", Address: "c:11211"}].pool.stats().TotalConns) {
			t.Fatalf("got non-zero %#v", clientView(c).nodes[resolver.Addr{Network: "tcp", Address: "c:11211"}].pool.stats().TotalConns)
		}
	})
}

func TestClientBroadcastKeepsOriginalTargets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b, d := resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211"), resolver.NewAddr("tcp", "d:11211")
		c := newTestClient(t, []*resolver.Addr{a, b})
		initial := clientView(c)
		rawA, rawB, rawD := newTestConn([]byte("OK\r\n")), newTestConn([]byte("OK\r\n")), newTestConn([]byte("OK\r\n"))
		initial.nodes[*a].pool.createConn = func(context.Context) (memcachedConn, error) { return rawA, nil }
		initial.nodes[*b].pool.createConn = func(context.Context) (memcachedConn, error) { return rawB, nil }
		gate := make(chan struct{})
		finish := sync.OnceFunc(func() { close(gate) })
		defer finish()
		entered := make(chan *connPool, 2)
		done := make(chan error, 1)
		go func() {
			done <- c.broadcastRequest(t.Context(), func(_ context.Context, cn memcachedConn) error {
				entered <- cn.getConnPool()
				<-gate
				if _, err := cn.Write([]byte("flush_all\r\n")); err != nil {
					return err
				}
				_, err := cn.readLine('\n')
				return err
			}, "test")
		}()
		targets := []*connPool{<-entered, <-entered}
		if !testElementsMatch(targets, []*connPool{initial.nodes[*a].pool, initial.nodes[*b].pool}) {
			t.Fatalf("elements mismatch: got %#v, want %#v", targets, []*connPool{initial.nodes[*a].pool, initial.nodes[*b].pool})
		}
		if err := updateTopology(c, []*resolver.Addr{b, d}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		clientView(c).nodes[*d].pool.createConn = func(context.Context) (memcachedConn, error) { return rawD, nil }
		finish()
		if <-done != nil {
			t.Fatalf("unexpected error: %v", <-done)
		}
		if !reflect.DeepEqual(rawA.writes, [][]byte{[]byte("flush_all\r\n")}) {
			t.Fatalf("got %#v, want %#v", rawA.writes, [][]byte{[]byte("flush_all\r\n")})
		}
		if !reflect.DeepEqual(rawB.writes, rawA.writes) {
			t.Fatalf("got %#v, want %#v", rawB.writes, rawA.writes)
		}
		if !testIsEmpty(rawD.writes) {
			t.Fatalf("new members wait for the next broadcast: got non-empty %#v", rawD.writes)
		}
		requireNodeClosed(t, initial.nodes[*a])
		if err := c.FlushAll(t.Context()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(rawA.writes) != 1 {
			t.Fatalf("got len=%d, want %d", len(rawA.writes), 1)
		}
		if len(rawB.writes) != 2 {
			t.Fatalf("got len=%d, want %d", len(rawB.writes), 2)
		}
		if !reflect.DeepEqual(rawD.writes, rawA.writes) {
			t.Fatalf("got %#v, want %#v", rawD.writes, rawA.writes)
		}
	})
}

func TestClientBroadcastContinuesAfterFailure(t *testing.T) {
	for _, mode := range []struct {
		name             string
		tracing, metrics bool
	}{
		{name: "disabled"},
		{name: "tracing", tracing: true},
		{name: "metrics", metrics: true},
		{name: "both", tracing: true, metrics: true},
	} {
		for _, stage := range []string{"borrow", "call"} {
			t.Run(mode.name+"/"+stage, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a, b := resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211")
					span := &requestTraceSpan{Span: trace.SpanFromContext(t.Context())}
					provider := &requestTraceProvider{
						TracerProvider: noop.NewTracerProvider(),
						tracer:         &requestTracer{Tracer: noop.NewTracerProvider().Tracer("test"), span: span},
					}
					meter := &testutil.CaptureMeter{}
					cfg := telemetry.NewConfig(telemetry.WithTracerProvider(provider), telemetry.WithMeterProvider(meter.Provider()))
					c := newTestClient(t, []*resolver.Addr{a, b})
					if mode.tracing {
						c.tracer = cfg.Tracer()
					}
					if mode.metrics {
						c.metrics = cfg.Metrics()
					}
					view := clientView(c)
					first, second := view.nodes[*a], view.nodes[*b]
					failure := errors.New("node failed")
					first.pool.createConn = func(context.Context) (memcachedConn, error) {
						time.Sleep(100 * time.Millisecond)
						if stage == "borrow" {
							return nil, failure
						}
						return newTestConn(), nil
					}
					second.pool.createConn = func(context.Context) (memcachedConn, error) {
						time.Sleep(100 * time.Millisecond)
						return newTestConn(), nil
					}
					called := make(chan *connPool, 2)
					err := c.broadcastRequest(t.Context(), func(_ context.Context, cn memcachedConn) error {
						time.Sleep(200 * time.Millisecond)
						if cn.getConnPool() == first.pool {
							return failure
						}
						called <- cn.getConnPool()
						return nil
					}, "test")
					if !errors.Is(err, failure) {
						t.Fatalf("got error %v, want %v", err, failure)
					}
					if mode.tracing {
						if !errors.Is(span.err, failure) {
							t.Fatalf("got error %v, want %v", span.err, failure)
						}
						if !reflect.DeepEqual(span.status, codes.Error) {
							t.Fatalf("got %#v, want %#v", span.status, codes.Error)
						}
						if !reflect.DeepEqual(span.ends, 1) {
							t.Fatalf("got %#v, want %#v", span.ends, 1)
						}
						if !reflect.DeepEqual(span.duration, 300*time.Millisecond) {
							t.Fatalf("got %#v, want %#v", span.duration, 300*time.Millisecond)
						}
						if !reflect.DeepEqual(span.attributes["db.operation"].AsString(), "broadcast:test") {
							t.Fatalf("got %#v, want %#v", span.attributes["db.operation"].AsString(), "broadcast:test")
						}
					} else {
						if !testIsZero(span.ends) {
							t.Fatalf("got non-zero %#v", span.ends)
						}
					}
					if mode.metrics {
						if !reflect.DeepEqual(meter.Values("memcached.operation.calls"), []float64{1}) {
							t.Fatalf("got %#v, want %#v", meter.Values("memcached.operation.calls"), []float64{1})
						}
						if !reflect.DeepEqual(meter.Values("memcached.operation.errors"), []float64{1}) {
							t.Fatalf("got %#v, want %#v", meter.Values("memcached.operation.errors"), []float64{1})
						}
						if !reflect.DeepEqual(meter.Values("memcached.operation.duration"), []float64{0.3}) {
							t.Fatalf("got %#v, want %#v", meter.Values("memcached.operation.duration"), []float64{0.3})
						}
						for _, measurement := range meter.Measurements() {
							operation, exists := measurement.Attributes.Value("db.operation")
							if !exists {
								t.Fatalf("got false, want true")
							}
							if !reflect.DeepEqual(operation.AsString(), "test") {
								t.Fatalf("got %#v, want %#v", operation.AsString(), "test")
							}
							server, exists := measurement.Attributes.Value("net.peer.name")
							if !exists {
								t.Fatalf("got false, want true")
							}
							if !testIsEmpty(server.AsString()) {
								t.Fatalf("got non-empty %#v", server.AsString())
							}
						}
					} else {
						if !testIsEmpty(meter.Measurements()) {
							t.Fatalf("got non-empty %#v", meter.Measurements())
						}
					}
					if len(called) != 1 {
						t.Fatalf("the healthy target must run even when another target fails: got len=%d, want %d", len(called), 1)
					}
					if <-called != second.pool {
						t.Fatalf("got %p, want %p", <-called, second.pool)
					}
					if !reflect.DeepEqual(second.pool.stats().IdleConns, 1) {
						t.Fatalf("got %#v, want %#v", second.pool.stats().IdleConns, 1)
					}
					if err := c.Close(); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					requirePoolClosed(t, first.pool)
					requirePoolClosed(t, second.pool)
				})
			})
		}
	}
}

func startClientDiscoveryEndpoint(t *testing.T, respond func(net.Conn) error) string {
	t.Helper()
	return startTCPTestServer(t, func(conn net.Conn) {
		reader := bufio.NewReader(conn)
		for {
			command, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			if command != "config get cluster\r\n" {
				t.Errorf("unexpected discovery command %q", command)
				return
			}
			if err := respond(conn); err != nil {
				t.Errorf("discovery response: %v", err)
				return
			}
		}
	})
}

func clientConfigResponse(version string, nodes ...*discoveryNode) string {
	entries := make([]string, len(nodes))
	for i, node := range nodes {
		host, port, err := net.SplitHostPort(node.address)
		if err != nil {
			panic(err)
		}
		entries[i] = "|" + host + "|" + port
	}
	payload := version + "\n" + strings.Join(entries, " ") + "\n"
	return fmt.Sprintf("CONFIG cluster 0 %d\r\n%s\r\nEND\r\n", len(payload), payload)
}

func TestClientAutoDiscoveryAppliesTopologyChanges(t *testing.T) {
	a := startDiscoveryNode(t, "node-a")
	b := startDiscoveryNode(t, "node-b")
	responses := make(chan string, 4)
	requests := make(chan struct{}, 8)
	responses <- clientConfigResponse("1", a)
	target := startClientDiscoveryEndpoint(t, func(conn net.Conn) error {
		requests <- struct{}{}
		select {
		case response := <-responses:
			_, err := io.WriteString(conn, response)
			return err
		case <-t.Context().Done():
			return nil
		}
	})
	cc, err := New(target, WithResolver(resolver.NewAutoDiscovery(10*time.Millisecond)))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	c := cc.(*client)
	defer func() {
		if err := c.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}()
	waitRequest := func() {
		t.Helper()
		select {
		case <-requests:
		case <-time.After(2 * time.Second):
			t.Fatal("discovery request did not arrive")
		}
	}
	waitRequest()
	initial := clientView(c)
	if len(initial.addrs) != 1 {
		t.Fatalf("initial discovery must publish its data node: got len=%d, want %d", len(initial.addrs), 1)
	}
	version, err := c.Version(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(version, "node-a") {
		t.Fatalf("got %#v, want %#v", version, "node-a")
	}

	responses <- "SERVER_ERROR discovery unavailable\r\n"
	waitRequest()
	waitRequest() // The next retry proves the failed result has been consumed.
	if !reflect.DeepEqual(clientView(c), initial) {
		t.Fatalf("got %#v, want %#v", clientView(c), initial)
	}
	responses <- clientConfigResponse("2", b, a)
	if !testWaitUntil(2*time.Second, time.Millisecond, func() bool { return clientView(c).generation == 2 }) {
		t.Fatalf("condition not met in time")
	}
	expanded := clientView(c)
	if len(expanded.addrs) != 2 {
		t.Fatalf("got len=%d, want %d", len(expanded.addrs), 2)
	}
	if expanded.nodes[resolver.Addr{Network: "tcp", Address: a.address}] != initial.nodes[resolver.Addr{Network: "tcp", Address: a.address}] {
		t.Fatalf("got %p, want %p", expanded.nodes[resolver.Addr{Network: "tcp", Address: a.address}], initial.nodes[resolver.Addr{Network: "tcp", Address: a.address}])
	}
	if err := c.FlushAll(context.Background()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !testEqualValues(a.flushes.Load(), 1) {
		t.Fatalf("got %#v, want %#v", a.flushes.Load(), 1)
	}
	if !testEqualValues(b.flushes.Load(), 1) {
		t.Fatalf("got %#v, want %#v", b.flushes.Load(), 1)
	}

	waitRequest()
	responses <- clientConfigResponse("3", b)
	if !testWaitUntil(2*time.Second, time.Millisecond, func() bool { return clientView(c).generation == 3 }) {
		t.Fatalf("condition not met in time")
	}
	if len(clientView(c).addrs) != 1 {
		t.Fatalf("got len=%d, want %d", len(clientView(c).addrs), 1)
	}
	version, err = c.Version(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(version, "node-b") {
		t.Fatalf("got %#v, want %#v", version, "node-b")
	}
}

func TestClientCloseCancelsAutoDiscoveryRead(t *testing.T) {
	node := startDiscoveryNode(t, "node-a")
	entered := make(chan struct{})
	disconnected := make(chan struct{})
	var calls atomic.Int32
	target := startClientDiscoveryEndpoint(t, func(conn net.Conn) error {
		if calls.Add(1) == 1 {
			_, err := io.WriteString(conn, clientConfigResponse("1", node))
			return err
		}
		close(entered)
		_, err := io.Copy(io.Discard, conn)
		close(disconnected)
		return err
	})
	c, err := New(target, WithResolver(resolver.NewAutoDiscovery(10*time.Millisecond)), WithResolveTimeout(time.Minute))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer func() {
		if err := c.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("background discovery did not start")
	}
	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not cancel discovery")
	}
	select {
	case <-disconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("Close left a discovery connection open")
	}
}

type discoveryNode struct {
	address string
	flushes atomic.Int32
}

func startDiscoveryNode(t *testing.T, version string) *discoveryNode {
	t.Helper()
	n := &discoveryNode{}
	n.address = startTCPTestServer(t, func(cn net.Conn) {
		r := bufio.NewReader(cn)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			switch line {
			case "version\r\n":
				_, _ = fmt.Fprintf(cn, "VERSION %s\r\n", version)
			case "flush_all\r\n":
				n.flushes.Add(1)
				_, _ = io.WriteString(cn, "OK\r\n")
			default:
				return
			}
		}
	})
	return n
}

func TestClientDiscoveryConcurrentRequestsBroadcastAndClose(t *testing.T) {
	a, b := startDiscoveryNode(t, "a"), startDiscoveryNode(t, "b")
	var calls atomic.Int32
	refreshed := make(chan struct{})
	refreshGate := make(chan struct{})
	allowRefresh := sync.OnceFunc(func() { close(refreshGate) })
	defer allowRefresh()
	r := resolverFunc(func(ctx context.Context, _ string) (resolver.ResolveResult, *time.Time, error) {
		if err := ctx.Err(); err != nil {
			return resolver.ResolveResult{}, nil, err
		}
		n := calls.Add(1)
		if n > 1 {
			select {
			case <-refreshGate:
			case <-ctx.Done():
				return resolver.ResolveResult{}, nil, ctx.Err()
			}
		}
		if n == 10 {
			close(refreshed)
		}
		addrs := []*resolver.Addr{resolver.NewAddr("tcp", a.address)}
		if n%2 != 0 {
			addrs = append(addrs, resolver.NewAddr("tcp", b.address))
		}
		next := time.Now().Add(time.Millisecond)
		return resolver.ResolveResult{Generation: uint64(n), Addrs: addrs}, &next, nil
	})
	cc, err := New("directory", WithResolver(r), WithPicker(picker.NewRendezvousHashPicker(42)), WithMaxConns(4), WithMaxIdleConns(2))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	c := cc.(*client)
	defer func() {
		if err := c.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}()
	initial := clientView(c)
	if len(initial.addrs) != 2 {
		t.Fatalf("concurrent requests require the initial topology to be published: got len=%d, want %d", len(initial.addrs), 2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var completed atomic.Int32
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	ready := make(chan struct{}, 8)
	for i := range 8 {
		wg.Go(func() {
			ready <- struct{}{}
			for {
				var err error
				if i%2 == 0 {
					var version string
					version, err = c.Version(ctx)
					if err == nil && version != "a" && version != "b" {
						err = fmt.Errorf("unexpected node response %q", version)
					}
				} else {
					err = c.FlushAll(ctx)
				}
				if errors.Is(err, ErrClientClosed) {
					return
				}
				if errors.Is(err, ErrInstanceAbnormal) || err != nil && strings.Contains(err.Error(), "connection pool is closed") {
					continue
				}
				if err != nil {
					errCh <- err
					return
				}
				completed.Add(1)
			}
		})
	}
	for range cap(ready) {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal("request workers did not start")
		}
	}
	// Workers can lose the race to the first Version/FlushAll on a busy scheduler.
	// Require successful traffic on the initial topology before discovery churn starts,
	// otherwise Close can finish with completed == 0 even though the client is healthy.
	if !testWaitUntil(time.Second, time.Millisecond, func() bool { return completed.Load() > 0 }) {
		t.Fatalf("workers must complete requests on the initial topology before refresh")
	}
	baseline := completed.Load()
	allowRefresh()
	select {
	case <-refreshed:
	case <-ctx.Done():
		t.Fatal("discovery did not refresh while requests were running")
	}
	if !testWaitUntil(time.Second, time.Millisecond, func() bool { return clientView(c).generation >= 10 }) {
		t.Fatalf("discovery must publish changed topologies while requests run")
	}
	if !testWaitUntil(time.Second, time.Millisecond, func() bool { return completed.Load() > baseline }) {
		t.Fatalf("workers must keep completing requests while discovery refreshes")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if completed.Load() <= 0 {
		t.Fatalf("got %v, want positive", completed.Load())
	}
	_, closedErr := c.topology.allNodes()
	if !errors.Is(closedErr, ErrClientClosed) {
		t.Fatalf("got error %v, want %v", closedErr, ErrClientClosed)
	}
	for _, p := range initial.nodes {
		requirePoolClosed(t, p.pool)
	}
}

func TestClientRequestCancellationCancelsSASLHandshake(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer func() { _ = l.Close() }()
	started := make(chan struct{})
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		cn, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { _ = cn.Close() }()
		request := make([]byte, 24)
		if _, err := io.ReadFull(cn, request); err != nil {
			return
		}
		close(started)
		_, _ = io.Copy(io.Discard, cn) // Stall authentication until the request is canceled.
	}()
	cc, err := New(l.Addr().String(), WithSASL("user", "password"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	c := cc.(*client)
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := c.Version(ctx); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("SASL handshake did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got error %v, want %v", err, context.Canceled)
		}
	case <-time.After(time.Second):
		t.Fatal("request cancellation did not cancel authentication")
	}
	<-serverDone
}

func TestClientStorageCommands(t *testing.T) {
	for _, test := range []struct {
		name string
		call func(*client) error
		wire string
	}{
		{"set", func(c *client) error { return c.Set(t.Context(), "key", []byte("value"), 7, time.Minute) }, "set key 7 60 5\r\nvalue\r\n"},
		{"add", func(c *client) error { return c.Add(t.Context(), "key", []byte("value"), 7, time.Minute) }, "add key 7 60 5\r\nvalue\r\n"},
		{"replace", func(c *client) error { return c.Replace(t.Context(), "key", []byte("value"), 7, time.Minute) }, "replace key 7 60 5\r\nvalue\r\n"},
		{"append", func(c *client) error { return c.Append(t.Context(), "key", []byte("value"), 7, time.Minute) }, "append key 7 60 5\r\nvalue\r\n"},
		{"prepend", func(c *client) error { return c.Prepend(t.Context(), "key", []byte("value"), 7, time.Minute) }, "prepend key 7 60 5\r\nvalue\r\n"},
		{"cas", func(c *client) error { return c.Cas(t.Context(), "key", []byte("value"), 7, time.Minute, 42) }, "cas key 7 60 5 42\r\nvalue\r\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := newTestConn([]byte("STORED\r\n"))
			if err := test.call(clientWithConn(t, raw)); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(raw.writes, [][]byte{[]byte(test.wire)}) {
				t.Fatalf("got %#v, want %#v", raw.writes, [][]byte{[]byte(test.wire)})
			}
		})
	}
}

func TestClientStatusCommands(t *testing.T) {
	for _, test := range []struct {
		name           string
		call           func(*client) error
		wire, response string
	}{
		{"delete", func(c *client) error { return c.Delete(t.Context(), "key") }, "delete key\r\n", "DELETED\r\n"},
		{"touch", func(c *client) error { return c.Touch(t.Context(), "key", time.Minute) }, "touch key 60\r\n", "TOUCHED\r\n"},
		{"flush", func(c *client) error { return c.FlushAll(t.Context()) }, "flush_all\r\n", "OK\r\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := newTestConn([]byte(test.response))
			if err := test.call(clientWithConn(t, raw)); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(raw.writes, [][]byte{[]byte(test.wire)}) {
				t.Fatalf("got %#v, want %#v", raw.writes, [][]byte{[]byte(test.wire)})
			}
		})
	}
}

func TestClientArithmeticCommands(t *testing.T) {
	for _, test := range []struct {
		name string
		call func(*client) (uint64, error)
	}{
		{"incr", func(c *client) (uint64, error) { return c.Incr(t.Context(), "key", 3) }},
		{"decr", func(c *client) (uint64, error) { return c.Decr(t.Context(), "key", 3) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := newTestConn([]byte("12\r\n"))
			value, err := test.call(clientWithConn(t, raw))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(value, uint64(12)) {
				t.Fatalf("got %#v, want %#v", value, uint64(12))
			}
			if !reflect.DeepEqual(raw.writes, [][]byte{[]byte(test.name + " key 3\r\n")}) {
				t.Fatalf("got %#v, want %#v", raw.writes, [][]byte{[]byte(test.name + " key 3\r\n")})
			}
		})
	}
}

func TestClientRetrievalRoutesByFirstKey(t *testing.T) {
	for _, test := range []struct {
		cmd, wire, response string
		call                func(*client) ([]*Item, error)
	}{
		{"get", "get first\r\n", "VALUE first 7 5\r\nvalue\r\nEND\r\n", func(c *client) ([]*Item, error) { item, err := c.Get(t.Context(), "first"); return []*Item{item}, err }},
		{"gets", "gets first second\r\n", "VALUE first 7 5 42\r\nvalue\r\nVALUE second 7 5 43\r\nvalue\r\nEND\r\n", func(c *client) ([]*Item, error) { return c.Gets(t.Context(), "first", "second") }},
		{"gat", "gat 60 first\r\n", "VALUE first 7 5\r\nvalue\r\nEND\r\n", func(c *client) ([]*Item, error) {
			item, err := c.GetAndTouch(t.Context(), time.Minute, "first")
			return []*Item{item}, err
		}},
		{"gats", "gats 60 first second\r\n", "VALUE first 7 5 42\r\nvalue\r\nVALUE second 7 5 43\r\nvalue\r\nEND\r\n", func(c *client) ([]*Item, error) { return c.GetAndTouches(t.Context(), time.Minute, "first", "second") }},
	} {
		t.Run(test.cmd, func(t *testing.T) {
			var cmd, key []byte
			p := testPickerFunc(func(addrs []*resolver.Addr, pickedCmd, pickedKey []byte) (*resolver.Addr, error) {
				cmd, key = append([]byte(nil), pickedCmd...), append([]byte(nil), pickedKey...)
				return addrs[len(addrs)-1], nil
			})
			a, b := resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211")
			c := newTestClient(t, []*resolver.Addr{a, b}, WithPicker(p))
			raw := newTestConn([]byte(test.response))
			clientView(c).nodes[*a].pool.createConn = func(context.Context) (memcachedConn, error) { return nil, fmt.Errorf("routed to wrong node") }
			clientView(c).nodes[*b].pool.createConn = func(context.Context) (memcachedConn, error) { return raw, nil }
			items, err := test.call(c)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			wantCount := 1
			if test.cmd == "gets" || test.cmd == "gats" {
				wantCount = 2
			}
			if len(items) != wantCount {
				t.Fatalf("got len=%d, want %d", len(items), wantCount)
			}
			for i, item := range items {
				if item == nil {
					t.Fatalf("got nil, want non-nil")
				}
				if !reflect.DeepEqual(item.Value, []byte("value")) {
					t.Fatalf("got %#v, want %#v", item.Value, []byte("value"))
				}
				if !reflect.DeepEqual(item.Flags, uint32(7)) {
					t.Fatalf("got %#v, want %#v", item.Flags, uint32(7))
				}
				if wantCount == 2 {
					if !reflect.DeepEqual(item.CAS, uint64(42+i)) {
						t.Fatalf("got %#v, want %#v", item.CAS, uint64(42+i))
					}
				}
			}
			if !reflect.DeepEqual(string(cmd), test.cmd) {
				t.Fatalf("got %#v, want %#v", string(cmd), test.cmd)
			}
			if !reflect.DeepEqual(string(key), "first") {
				t.Fatalf("got %#v, want %#v", string(key), "first")
			}
			if !reflect.DeepEqual(raw.writes, [][]byte{[]byte(test.wire)}) {
				t.Fatalf("got %#v, want %#v", raw.writes, [][]byte{[]byte(test.wire)})
			}
		})
	}
}

func TestClientRetrievalMissingAndEmptyKeys(t *testing.T) {
	raw := newTestConn([]byte("END\r\n"))
	c := clientWithConn(t, raw)
	item, err := c.Get(t.Context(), "missing")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("got error %v, want %v", err, ErrNotFound)
	}
	if item != nil {
		t.Fatalf("got %#v, want nil", item)
	}
	items, err := c.Gets(t.Context())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !testIsEmpty(items) {
		t.Fatalf("got non-empty %#v", items)
	}
	items, err = c.GetAndTouches(t.Context(), time.Minute)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !testIsEmpty(items) {
		t.Fatalf("got non-empty %#v", items)
	}
	if len(raw.writes) != 1 {
		t.Fatalf("empty key lists do not send a request: got len=%d, want %d", len(raw.writes), 1)
	}
}

func TestClientMetaCommands(t *testing.T) {
	for _, test := range []struct {
		name, wire, response string
		call                 func(*client) (*MetaItem, error)
		want                 MetaItem
	}{
		{"set", "ms key 5 c F7 T60\r\nvalue\r\n", "HD c42\r\n", func(c *client) (*MetaItem, error) {
			return c.MetaSet(t.Context(), []byte("key"), []byte("value"), MetaSetFlagClientFlags(7), MetaSetFlagTTL(60), MetaSetFlagReturnCAS())
		}, MetaItem{Key: []byte("key"), TTL: 60, Flags: 7, CAS: 42}},
		{"get", "mg key c f t v\r\n", "VA 5 c42 f7 t60\r\nvalue\r\n", func(c *client) (*MetaItem, error) {
			return c.MetaGet(t.Context(), []byte("key"), MetaGetFlagReturnValue(), MetaGetFlagReturnTTL(), MetaGetFlagReturnCAS())
		}, MetaItem{Key: []byte("key"), Value: []byte("value"), TTL: 60, Flags: 7, CAS: 42, Size: 5}},
		{"delete", "md key\r\n", "HD\r\n", func(c *client) (*MetaItem, error) { return c.MetaDelete(t.Context(), []byte("key")) }, MetaItem{Key: []byte("key")}},
		{"arithmetic", "ma key D3 c v\r\n", "VA 2 c42\r\n12\r\n", func(c *client) (*MetaItem, error) {
			return c.MetaArithmetic(t.Context(), []byte("key"), 3, MetaArithmeticFlagReturnValue(), MetaArithmeticFlagReturnCAS())
		}, MetaItem{Key: []byte("key"), Value: []byte("12"), CAS: 42, Size: 2}},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := newTestConn([]byte(test.response))
			item, err := test.call(clientWithConn(t, raw))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(item, &test.want) {
				t.Fatalf("got %#v, want %#v", item, &test.want)
			}
			if !reflect.DeepEqual(raw.writes, [][]byte{[]byte(test.wire)}) {
				t.Fatalf("got %#v, want %#v", raw.writes, [][]byte{[]byte(test.wire)})
			}
		})
	}
}

func TestClientDebugAndStats(t *testing.T) {
	t.Run("debug", func(t *testing.T) {
		raw := newTestConn([]byte("ME key exp=-1 la=2 cas=42 fetch=yes cls=1 size=65\r\n"))
		item, err := clientWithConn(t, raw).MetaDebug(t.Context(), []byte("key"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(item, &MetaItemDebug{Key: []byte("key"), TTL: -1, LastAssessTime: 2, CAS: 42, HitBefore: true, SlabClassID: 1, Size: 65}) {
			t.Fatalf("got %#v, want %#v", item, &MetaItemDebug{Key: []byte("key"), TTL: -1, LastAssessTime: 2, CAS: 42, HitBefore: true, SlabClassID: 1, Size: 65})
		}
		if !reflect.DeepEqual(raw.writes, [][]byte{[]byte("me key\r\n")}) {
			t.Fatalf("got %#v, want %#v", raw.writes, [][]byte{[]byte("me key\r\n")})
		}
	})
	t.Run("stats", func(t *testing.T) {
		raw := newTestConn([]byte("STAT pid 42\r\nSTAT version 1.6.37\r\nEND\r\n"))
		stats, err := clientWithConn(t, raw).Stats(t.Context())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(stats.PID, int64(42)) {
			t.Fatalf("got %#v, want %#v", stats.PID, int64(42))
		}
		if !reflect.DeepEqual(stats.Version, "1.6.37") {
			t.Fatalf("got %#v, want %#v", stats.Version, "1.6.37")
		}
		if !reflect.DeepEqual(raw.writes, [][]byte{[]byte("stats\r\n")}) {
			t.Fatalf("got %#v, want %#v", raw.writes, [][]byte{[]byte("stats\r\n")})
		}
	})
}

func TestClientCommandResponseErrors(t *testing.T) {
	for _, test := range []struct {
		name, response string
		call           func(*client) error
		wantErr        error
	}{
		{"storage status", "NOT_STORED\r\n", func(c *client) error { return c.Add(t.Context(), "key", []byte("value"), 0, 0) }, ErrNotStored},
		{"arithmetic value", "invalid\r\n", func(c *client) error { _, err := c.Incr(t.Context(), "key", 1); return err }, ErrMalformedResponse},
		{"meta miss", "EN\r\n", func(c *client) error { _, err := c.MetaGet(t.Context(), []byte("key")); return err }, ErrNotFound},
		{"debug miss", "EN\r\n", func(c *client) error { _, err := c.MetaDebug(t.Context(), []byte("key")); return err }, ErrNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			if !errors.Is(test.call(clientWithConn(t, newTestConn([]byte(test.response)))), test.wantErr) {
				t.Fatalf("got error %v, want %v", test.call(clientWithConn(t, newTestConn([]byte(test.response)))), test.wantErr)
			}
		})
	}
}

func TestClientCodecTransformsValuesAndFlags(t *testing.T) {
	newCodec := func(t *testing.T) Codec {
		return testCodec{
			Codec: memcodec.Noop,
			encode: func(key, value []byte, flags uint32) ([]byte, uint32, error) {
				if !reflect.DeepEqual(key, []byte("key")) {
					t.Fatalf("got %#v, want %#v", key, []byte("key"))
				}
				if !reflect.DeepEqual(value, []byte("value")) {
					t.Fatalf("got %#v, want %#v", value, []byte("value"))
				}
				if !reflect.DeepEqual(flags, uint32(7)) {
					t.Fatalf("got %#v, want %#v", flags, uint32(7))
				}
				return []byte("wire"), 99, nil
			},
			decode: func(key, value []byte, flags uint32) ([]byte, uint32, error) {
				if !reflect.DeepEqual(key, []byte("key")) {
					t.Fatalf("got %#v, want %#v", key, []byte("key"))
				}
				if !reflect.DeepEqual(value, []byte("wire")) {
					t.Fatalf("got %#v, want %#v", value, []byte("wire"))
				}
				if !reflect.DeepEqual(flags, uint32(99)) {
					t.Fatalf("got %#v, want %#v", flags, uint32(99))
				}
				return []byte("value"), 7, nil
			},
		}
	}
	t.Run("classic", func(t *testing.T) {
		raw := newTestConn()
		raw.respond = func(request []byte) ([]byte, error) {
			if bytes.HasPrefix(request, []byte("set ")) {
				return []byte("STORED\r\n"), nil
			}
			return []byte("VALUE key 99 4\r\nwire\r\nEND\r\n"), nil
		}
		c := clientWithConn(t, raw, WithCodec(newCodec(t)))
		if err := c.Set(t.Context(), "key", []byte("value"), 7, 0); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		item, err := c.Get(t.Context(), "key")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(item, &Item{Key: "key", Value: []byte("value"), Flags: 7}) {
			t.Fatalf("got %#v, want %#v", item, &Item{Key: "key", Value: []byte("value"), Flags: 7})
		}
		if !reflect.DeepEqual(raw.writes, [][]byte{[]byte("set key 99 0 4\r\nwire\r\n"), []byte("get key\r\n")}) {
			t.Fatalf("got %#v, want %#v", raw.writes, [][]byte{[]byte("set key 99 0 4\r\nwire\r\n"), []byte("get key\r\n")})
		}
	})
	t.Run("meta", func(t *testing.T) {
		raw := newTestConn()
		raw.respond = func(request []byte) ([]byte, error) {
			if bytes.HasPrefix(request, []byte("ms ")) {
				return []byte("HD\r\n"), nil
			}
			return []byte("VA 4 f99\r\nwire\r\n"), nil
		}
		c := clientWithConn(t, raw, WithCodec(newCodec(t)))
		stored, err := c.MetaSet(t.Context(), []byte("key"), []byte("value"), MetaSetFlagClientFlags(7))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(stored.Flags, uint32(7)) {
			t.Fatalf("got %#v, want %#v", stored.Flags, uint32(7))
		}
		item, err := c.MetaGet(t.Context(), []byte("key"), MetaGetFlagReturnValue())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(item.Value, []byte("value")) {
			t.Fatalf("got %#v, want %#v", item.Value, []byte("value"))
		}
		if !reflect.DeepEqual(item.Flags, uint32(7)) {
			t.Fatalf("got %#v, want %#v", item.Flags, uint32(7))
		}
		if !reflect.DeepEqual(raw.writes, [][]byte{[]byte("ms key 4 F99\r\nwire\r\n"), []byte("mg key f v\r\n")}) {
			t.Fatalf("got %#v, want %#v", raw.writes, [][]byte{[]byte("ms key 4 F99\r\nwire\r\n"), []byte("mg key f v\r\n")})
		}
	})
}

type testCodec struct {
	Codec
	encode func([]byte, []byte, uint32) ([]byte, uint32, error)
	decode func([]byte, []byte, uint32) ([]byte, uint32, error)
}

func (c testCodec) Encode(key, value []byte, flags uint32) ([]byte, uint32, error) {
	return c.encode(key, value, flags)
}

func (c testCodec) Decode(key, value []byte, flags uint32) ([]byte, uint32, error) {
	return c.decode(key, value, flags)
}

func TestClientEmitsMetricsForFailedInitialization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failure := errors.New("initial discovery unavailable")
		meter := &testutil.CaptureMeter{}
		r := resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
			time.Sleep(100 * time.Millisecond)
			return resolver.ResolveResult{}, nil, failure
		})
		c, err := NewWithContext(t.Context(), "http://directory.example/nodes",
			WithResolver(r), WithTelemetry(telemetry.WithMeterProvider(meter.Provider())))
		if !errors.Is(err, failure) {
			t.Fatalf("got error %v, want %v", err, failure)
		}
		if c != nil {
			t.Fatalf("got %#v, want nil", c)
		}
		if !reflect.DeepEqual(meter.Values("memcached.discovery.resolve.calls"), []float64{1}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.discovery.resolve.calls"), []float64{1})
		}
		if !reflect.DeepEqual(meter.Values("memcached.discovery.resolve.errors"), []float64{1}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.discovery.resolve.errors"), []float64{1})
		}
		if !reflect.DeepEqual(meter.Values("memcached.discovery.resolve.duration"), []float64{0.1}) {
			t.Fatalf("got %#v, want %#v", meter.Values("memcached.discovery.resolve.duration"), []float64{0.1})
		}
		for _, name := range []string{
			"memcached.discovery.resolve.last_success",
			"memcached.topology.nodes",
			"memcached.topology.generation",
		} {
			if !testIsEmpty(meter.Values(name)) {
				t.Fatalf("failed initialization must not emit %s", name)
			}
		}
	})
}

// TestMemcachedIntegration checks compatibility with a real daemon. Set
// MEMCACHED_TEST_ADDR and select it with -run '^TestMemcachedIntegration$'.
func TestMemcachedIntegration(t *testing.T) {
	addr := os.Getenv("MEMCACHED_TEST_ADDR")
	if addr == "" {
		t.Skip("set MEMCACHED_TEST_ADDR to run against a dedicated Memcached endpoint (host:port)")
	}
	_, _, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("MEMCACHED_TEST_ADDR must contain a single host:port: %v", err)
	}

	c := newIntegrationClient(t, addr)
	prefix := "memcached-integration-" + rand.Text()
	key := func(t *testing.T, name string) string {
		t.Helper()
		k := prefix + "-" + name
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := c.Delete(ctx, k); err != nil && !errors.Is(err, ErrNotFound) {
				t.Errorf("delete integration key %q: %v", k, err)
			}
		})
		return k
	}

	t.Run("classic", func(t *testing.T) {
		ctx := t.Context()
		first, second := key(t, "classic-first"), key(t, "classic-second")
		const flags = uint32(0x12345678)
		_, err := c.Get(ctx, first)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("got error %v, want %v", err, ErrNotFound)
		}
		if err := c.Set(ctx, first, []byte("middle"), flags, 10*time.Minute); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !errors.Is(c.Add(ctx, first, []byte("wrong"), flags, 0), ErrNotStored) {
			t.Fatalf("got error %v, want %v", c.Add(ctx, first, []byte("wrong"), flags, 0), ErrNotStored)
		}
		if err := c.Replace(ctx, first, []byte("value"), flags, 10*time.Minute); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := c.Prepend(ctx, first, []byte("before-"), flags, 0); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := c.Append(ctx, first, []byte("-after"), flags, 0); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := c.Add(ctx, second, []byte("second"), flags, 10*time.Minute); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		values := map[string][]byte{first: []byte("before-value-after"), second: []byte("second")}
		assertItems := func(items []*Item, withCAS bool) {
			t.Helper()
			if len(items) != len(values) {
				t.Fatalf("got len=%d, want %d", len(items), len(values))
			}
			seen := make(map[string]bool)
			for _, item := range items {
				if item == nil {
					t.Fatalf("got nil, want non-nil")
				}
				if _, ok := values[item.Key]; !ok {
					t.Fatalf("%v does not contain %v", values, item.Key)
				}
				if seen[item.Key] {
					t.Fatalf("duplicate result key")
				}
				seen[item.Key] = true
				if !reflect.DeepEqual(item.Value, values[item.Key]) {
					t.Fatalf("got %#v, want %#v", item.Value, values[item.Key])
				}
				if !reflect.DeepEqual(item.Flags, flags) {
					t.Fatalf("got %#v, want %#v", item.Flags, flags)
				}
				if withCAS {
					if item.CAS == 0 {
						t.Fatalf("got zero CAS")
					}
				}
			}
		}
		item, err := c.Get(ctx, first)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(item.Value, values[first]) {
			t.Fatalf("got %#v, want %#v", item.Value, values[first])
		}
		if !reflect.DeepEqual(item.Flags, flags) {
			t.Fatalf("got %#v, want %#v", item.Flags, flags)
		}
		items, err := c.Gets(ctx, first, second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertItems(items, true)

		item, err = c.GetAndTouch(ctx, 5*time.Minute, first)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(item.Value, values[first]) {
			t.Fatalf("got %#v, want %#v", item.Value, values[first])
		}
		if !reflect.DeepEqual(item.Flags, flags) {
			t.Fatalf("got %#v, want %#v", item.Flags, flags)
		}
		meta, err := c.MetaGet(ctx, []byte(first), MetaGetFlagReturnTTL())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if math.Abs(float64(meta.TTL)-float64(300)) > float64(10) {
			t.Fatalf("gat must update the server expiration: got %v, want %v ± %v", meta.TTL, 300, 10)
		}
		items, err = c.GetAndTouches(ctx, 4*time.Minute, first, second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertItems(items, true)
		for _, k := range []string{first, second} {
			meta, err = c.MetaGet(ctx, []byte(k), MetaGetFlagReturnTTL())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if math.Abs(float64(meta.TTL)-float64(240)) > float64(10) {
				t.Fatalf("gats must update each server expiration: got %v, want %v ± %v", meta.TTL, 240, 10)
			}
		}

		cas := items[0].CAS
		if err := c.Cas(ctx, items[0].Key, []byte("updated"), flags, time.Minute, cas); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !errors.Is(c.Cas(ctx, items[0].Key, []byte("stale"), flags, time.Minute, cas), ErrExists) {
			t.Fatalf("got error %v, want %v", c.Cas(ctx, items[0].Key, []byte("stale"), flags, time.Minute, cas), ErrExists)
		}
		item, err = c.Get(ctx, items[0].Key)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(item.Value, []byte("updated")) {
			t.Fatalf("got %#v, want %#v", item.Value, []byte("updated"))
		}

		counter := key(t, "classic-counter")
		if err := c.Set(ctx, counter, []byte("10"), 0, time.Minute); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		n, err := c.Incr(ctx, counter, 7)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(n, 17) {
			t.Fatalf("got %#v, want %#v", n, 17)
		}
		n, err = c.Decr(ctx, counter, 20)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !testIsZero(n) {
			t.Fatalf("decrement must saturate at zero: got non-zero %#v", n)
		}
		if err := c.Delete(ctx, first); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		_, err = c.Get(ctx, first)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("got error %v, want %v", err, ErrNotFound)
		}
		if !errors.Is(c.Delete(ctx, first), ErrNotFound) {
			t.Fatalf("got error %v, want %v", c.Delete(ctx, first), ErrNotFound)
		}
	})

	t.Run("meta", func(t *testing.T) {
		ctx := t.Context()
		k := []byte(key(t, "meta"))
		value := []byte("meta value")
		const flags = uint32(0x23456789)
		stored, err := c.MetaSet(ctx, k, value, MetaSetFlagClientFlags(flags), MetaSetFlagReturnKey(), MetaSetFlagReturnCAS())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(stored.Key, k) {
			t.Fatalf("got %#v, want %#v", stored.Key, k)
		}
		if !reflect.DeepEqual(stored.Flags, flags) {
			t.Fatalf("got %#v, want %#v", stored.Flags, flags)
		}
		if stored.CAS == 0 {
			t.Fatalf("got zero CAS")
		}
		item, err := c.MetaGet(ctx, k, MetaGetFlagReturnValue(), MetaGetFlagReturnClientFlags(),
			MetaGetFlagReturnCAS(), MetaGetFlagReturnKey(), MetaGetFlagReturnSize(), MetaGetFlagReturnTTL(), MetaGetFlagOpaque(42))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(item.Key, k) {
			t.Fatalf("got %#v, want %#v", item.Key, k)
		}
		if !reflect.DeepEqual(item.Value, value) {
			t.Fatalf("got %#v, want %#v", item.Value, value)
		}
		if !reflect.DeepEqual(item.Flags, flags) {
			t.Fatalf("got %#v, want %#v", item.Flags, flags)
		}
		if !reflect.DeepEqual(item.CAS, stored.CAS) {
			t.Fatalf("got %#v, want %#v", item.CAS, stored.CAS)
		}
		if !reflect.DeepEqual(item.Size, len(value)) {
			t.Fatalf("got %#v, want %#v", item.Size, len(value))
		}
		if !reflect.DeepEqual(item.TTL, -1) {
			t.Fatalf("got %#v, want %#v", item.TTL, -1)
		}
		if !reflect.DeepEqual(item.Opaque, 42) {
			t.Fatalf("got %#v, want %#v", item.Opaque, 42)
		}
		_, err = c.MetaDelete(ctx, k)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		_, err = c.MetaGet(ctx, k, MetaGetFlagReturnValue())
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("got error %v, want %v", err, ErrNotFound)
		}
	})

	t.Run("meta modes", func(t *testing.T) {
		for _, tt := range []struct {
			name    string
			mode    metaSetMode
			initial string
			want    string
		}{
			{name: "add", mode: MetaSetModeAdd, want: "bar"},
			{name: "replace", mode: MetaSetModeReplace, initial: "foo", want: "bar"},
			{name: "append", mode: MetaSetModeAppend, initial: "foo", want: "foobar"},
			{name: "prepend", mode: MetaSetModePrepend, initial: "foo", want: "barfoo"},
			{name: "set", mode: MetaSetModeSet, initial: "foo", want: "bar"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				ctx := t.Context()
				k := key(t, "meta-mode-"+tt.name)
				if tt.initial != "" {
					if err := c.Set(ctx, k, []byte(tt.initial), 0, time.Minute); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
				}
				_, err := c.MetaSet(ctx, []byte(k), []byte("bar"), MetaSetFlagModeSwitch(tt.mode))
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				item, err := c.Get(ctx, k)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !reflect.DeepEqual(item.Value, []byte(tt.want)) {
					t.Fatalf("got %#v, want %#v", item.Value, []byte(tt.want))
				}
			})
		}
	})

	t.Run("compression", func(t *testing.T) {
		ctx := t.Context()
		codec, err := memcodec.NewCompressCodec(memcodec.CompressionAlgorithmSnappy, 1, 0)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		compressed := newIntegrationClient(t, addr, WithCodec(codec))
		first, second := key(t, "compressed-first"), key(t, "compressed-second")
		value := bytes.Repeat([]byte("hello compression "), 64)
		const flags = uint32(0x1234)
		for _, k := range []string{first, second} {
			if err := compressed.Set(ctx, k, value, flags, time.Minute); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		}
		raw, err := c.Get(ctx, first)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !memcodec.IsCompressed(raw.Flags) {
			t.Fatalf("got false, want true")
		}
		if !reflect.DeepEqual(memcodec.AppFlags(raw.Flags), flags) {
			t.Fatalf("got %#v, want %#v", memcodec.AppFlags(raw.Flags), flags)
		}
		if !(len(raw.Value) < len(value)) {
			t.Fatalf("the daemon must store compressed bytes: got %v >= %v", len(raw.Value), len(value))
		}
		assertItem := func(item *Item) {
			t.Helper()
			if item == nil {
				t.Fatalf("got nil, want non-nil")
			}
			if !reflect.DeepEqual(item.Value, value) {
				t.Fatalf("got %#v, want %#v", item.Value, value)
			}
			if !reflect.DeepEqual(item.Flags, flags) {
				t.Fatalf("got %#v, want %#v", item.Flags, flags)
			}
		}
		item, err := compressed.Get(ctx, first)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertItem(item)
		items, err := compressed.Gets(ctx, first, second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(items) != 2 {
			t.Fatalf("got len=%d, want %d", len(items), 2)
		}
		for _, item := range items {
			assertItem(item)
			if item.CAS == 0 {
				t.Fatalf("got zero CAS")
			}
		}
		item, err = compressed.GetAndTouch(ctx, time.Minute, first)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertItem(item)
		items, err = compressed.GetAndTouches(ctx, time.Minute, first, second)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(items) != 2 {
			t.Fatalf("got len=%d, want %d", len(items), 2)
		}
		for _, item := range items {
			assertItem(item)
			if item.CAS == 0 {
				t.Fatalf("got zero CAS")
			}
		}

		metaKey := []byte(key(t, "compressed-meta"))
		stored, err := compressed.MetaSet(ctx, metaKey, value, MetaSetFlagClientFlags(flags))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(stored.Flags, flags) {
			t.Fatalf("got %#v, want %#v", stored.Flags, flags)
		}
		rawMeta, err := c.MetaGet(ctx, metaKey, MetaGetFlagReturnValue(), MetaGetFlagReturnClientFlags())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !memcodec.IsCompressed(rawMeta.Flags) {
			t.Fatalf("got false, want true")
		}
		if !reflect.DeepEqual(memcodec.AppFlags(rawMeta.Flags), flags) {
			t.Fatalf("got %#v, want %#v", memcodec.AppFlags(rawMeta.Flags), flags)
		}
		if !(len(rawMeta.Value) < len(value)) {
			t.Fatalf("got %v >= %v", len(rawMeta.Value), len(value))
		}
		meta, err := compressed.MetaGet(ctx, metaKey, MetaGetFlagReturnValue())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(meta.Value, value) {
			t.Fatalf("got %#v, want %#v", meta.Value, value)
		}
		if !reflect.DeepEqual(meta.Flags, flags) {
			t.Fatalf("codec flags must be fetched even when callers do not request them: got %#v, want %#v", meta.Flags, flags)
		}
	})

	t.Run("concurrent classic reads", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		jobs := make([]func() error, 8)
		for i := range jobs {
			k := key(t, fmt.Sprintf("concurrent-read-%d", i))
			if err := c.Set(ctx, k, []byte(k), 0, time.Minute); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			jobs[i] = func() error {
				for range 25 {
					item, err := c.Get(ctx, k)
					if err != nil {
						return fmt.Errorf("get %q: %w", k, err)
					}
					if item == nil || string(item.Value) != k {
						return fmt.Errorf("get %q: unexpected item %+v", k, item)
					}
				}
				return nil
			}
		}
		runIntegrationWorkers(t, jobs...)
	})

	// Regression for https://github.com/yeqown/memcached/issues/18: sharing a
	// client across MetaSet, Get and Touch must preserve pooled response state.
	t.Run("concurrent meta set get touch", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		k := key(t, "concurrent-meta")
		value := []byte("concurrent meta value")
		const flags = uint32(0x1234)
		options := []MetaSetOption{MetaSetFlagClientFlags(flags), MetaSetFlagTTL(60), MetaSetFlagReturnKey(), MetaSetFlagReturnCAS()}
		initial, err := c.MetaSet(ctx, []byte(k), value, options...)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		runIntegrationWorkers(t,
			func() error {
				for range 32 {
					item, err := c.MetaSet(ctx, []byte(k), value, append(options, MetaSetFlagNewCAS(initial.CAS))...)
					if err != nil {
						return fmt.Errorf("meta set: %w", err)
					}
					if item == nil || string(item.Key) != k || item.Flags != flags || item.CAS == 0 {
						return fmt.Errorf("meta set: unexpected item %+v", item)
					}
				}
				return nil
			},
			func() error {
				for range 64 {
					item, err := c.Get(ctx, k)
					if err != nil {
						return fmt.Errorf("get: %w", err)
					}
					if item == nil || !bytes.Equal(value, item.Value) || item.Flags != flags {
						return fmt.Errorf("get: unexpected item %+v", item)
					}
				}
				return nil
			},
			func() error {
				for range 32 {
					if err := c.Touch(ctx, k, time.Minute); err != nil {
						return fmt.Errorf("touch: %w", err)
					}
				}
				return nil
			},
		)
		item, err := c.Get(ctx, k)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(item.Value, value) {
			t.Fatalf("got %#v, want %#v", item.Value, value)
		}
		if !reflect.DeepEqual(item.Flags, flags) {
			t.Fatalf("got %#v, want %#v", item.Flags, flags)
		}
	})
}

func newIntegrationClient(t *testing.T, addr string, options ...ClientOption) Client {
	t.Helper()
	c, err := New(addr, options...)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("close integration client: %v", err)
		}
	})
	return c
}

func runIntegrationWorkers(t *testing.T, jobs ...func() error) {
	t.Helper()
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, len(jobs))
	for _, job := range jobs {
		wg.Go(func() {
			<-start
			if err := job(); err != nil {
				errs <- err
			}
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func newTestClient(t *testing.T, addrs []*resolver.Addr, opts ...ClientOption) *client {
	t.Helper()
	r := WithResolver(resolverFunc(func(context.Context, string) (resolver.ResolveResult, *time.Time, error) {
		return resolver.ResolveResult{Addrs: addrs, Generation: 1}, nil, nil
	}))
	cc, err := New("directory", append([]ClientOption{r}, opts...)...)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	c := cc.(*client)
	for _, n := range c.topology.nodes {
		n.pool.createConn = createTestConn
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	return c
}

func clientWithConn(t *testing.T, cn *testConn, opts ...ClientOption) *client {
	t.Helper()
	addr := resolver.NewAddr("tcp", "cache:11211")
	c := newTestClient(t, []*resolver.Addr{addr}, opts...)
	c.topology.nodes[*addr].pool.createConn = func(context.Context) (memcachedConn, error) { return cn, nil }
	return c
}

func clientView(c *client) topologySnapshot { return topologyView(c.topology) }

func mustCompressCodec(t *testing.T, algorithm memcodec.Compression, threshold, level int) memcodec.CompressCodec {
	t.Helper()
	codec, err := memcodec.NewCompressCodec(algorithm, threshold, level)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return codec
}

func TestClientWiresTopologyMetrics(t *testing.T) {
	meter := &testutil.CaptureMeter{}
	c := newTestClient(t, []*resolver.Addr{resolver.NewAddr("tcp", "cache:11211")}, WithTelemetry(telemetry.WithMeterProvider(meter.Provider())))
	if c.metrics == nil {
		t.Fatalf("got nil, want non-nil")
	}
	if c.topology.metrics == nil {
		t.Fatalf("got nil, want non-nil")
	}
	if !reflect.DeepEqual(meter.Values("memcached.discovery.resolve.calls"), []float64{1}) {
		t.Fatalf("got %#v, want %#v", meter.Values("memcached.discovery.resolve.calls"), []float64{1})
	}
	if !reflect.DeepEqual(meter.Values("memcached.topology.nodes"), []float64{1}) {
		t.Fatalf("got %#v, want %#v", meter.Values("memcached.topology.nodes"), []float64{1})
	}
}

func TestClientReusesInitializedMetricsForRequests(t *testing.T) {
	meter := &singleInitializationMeter{CaptureMeter: &testutil.CaptureMeter{}}
	provider := singleInitializationMeterProvider{meter: meter}
	c := clientWithConn(t, newTestConn([]byte("VERSION test\r\n")), WithTelemetry(telemetry.WithMeterProvider(provider)))

	version, err := c.Version(t.Context())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(version, "test") {
		t.Fatalf("got %#v, want %#v", version, "test")
	}
	if !reflect.DeepEqual(meter.Values("memcached.discovery.resolve.calls"), []float64{1}) {
		t.Fatalf("got %#v, want %#v", meter.Values("memcached.discovery.resolve.calls"), []float64{1})
	}
	if !reflect.DeepEqual(meter.Values("memcached.topology.nodes"), []float64{1}) {
		t.Fatalf("got %#v, want %#v", meter.Values("memcached.topology.nodes"), []float64{1})
	}
	if !reflect.DeepEqual(meter.Values("memcached.operation.calls"), []float64{1}) {
		t.Fatalf("requests must retain successfully initialized metrics: got %#v, want %#v", meter.Values("memcached.operation.calls"), []float64{1})
	}
	if !reflect.DeepEqual(meter.operationRegistrations, 1) {
		t.Fatalf("got %#v, want %#v", meter.operationRegistrations, 1)
	}
}

// singleInitializationMeter rejects a second metrics construction, so a client
// that initializes request metrics again loses its operation measurements.
type singleInitializationMeter struct {
	*testutil.CaptureMeter
	operationRegistrations int
}

func (m *singleInitializationMeter) Float64Histogram(name string, options ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	if name == "memcached.operation.duration" {
		m.operationRegistrations++
		if m.operationRegistrations > 1 {
			return nil, errors.New("metrics already initialized")
		}
	}
	return m.CaptureMeter.Float64Histogram(name, options...)
}

type singleInitializationMeterProvider struct {
	metricnoop.MeterProvider
	meter *singleInitializationMeter
}

func (p singleInitializationMeterProvider) Meter(string, ...metric.MeterOption) metric.Meter {
	return p.meter
}
