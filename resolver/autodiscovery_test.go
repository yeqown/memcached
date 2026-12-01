package resolver

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

// configServer accepts repeated requests; a handler error closes the connection.
func configServer(t *testing.T, respond func(net.Conn, int32) error) (string, *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var accepted, requests atomic.Int32
	var connections sync.Map
	var handlers sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			connections.Store(conn, struct{}{})
			handlers.Add(1)
			go func() {
				defer handlers.Done()
				defer connections.Delete(conn)
				defer func() { _ = conn.Close() }()
				reader := bufio.NewReader(conn)
				for {
					command, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					if command != "config get cluster\r\n" {
						t.Errorf("unexpected command %q", command)
						return
					}
					if err := respond(conn, requests.Add(1)); err != nil {
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
		connections.Range(func(key, _ any) bool { _ = key.(net.Conn).Close(); return true })
		handlers.Wait()
	})
	return listener.Addr().String(), &accepted
}

func waitConfigSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatal("discovery did not complete the expected operation")
	}
}

func configResponse(version, nodes string) string {
	payload := version + "\n" + nodes + "\n"
	return fmt.Sprintf("CONFIG cluster 0 %d\r\n%s\r\nEND\r\n", len(payload), payload)
}

// discoveryConn supplies one fixed exchange without opening a socket.
type discoveryConn struct {
	reader   io.Reader
	writes   bytes.Buffer
	writeErr error
	deadline time.Time
	closes   int
}

func (c *discoveryConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func (c *discoveryConn) Write(p []byte) (int, error) {
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	return c.writes.Write(p)
}

func (c *discoveryConn) Close() error { c.closes++; return nil }

func (*discoveryConn) LocalAddr() net.Addr { return &net.TCPAddr{} }

func (*discoveryConn) RemoteAddr() net.Addr { return &net.TCPAddr{} }

func (c *discoveryConn) SetDeadline(d time.Time) error {
	c.deadline = d
	return nil
}

func (c *discoveryConn) SetReadDeadline(d time.Time) error {
	return c.SetDeadline(d)
}

func (c *discoveryConn) SetWriteDeadline(d time.Time) error {
	return c.SetDeadline(d)
}

func TestAutoDiscoveryResolve(t *testing.T) {
	for _, test := range []struct {
		name     string
		interval time.Duration
		wantWait time.Duration
	}{
		{"custom interval", 25 * time.Millisecond, 25 * time.Millisecond},
		{"default interval", 0, time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn := &discoveryConn{reader: strings.NewReader(configResponse("13", "cache.example|10.0.0.1|11211 |2001:db8::1|11212"))}
			r := NewAutoDiscovery(test.interval)
			r.conn = conn
			t.Cleanup(func() {
				if err := r.Close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()

			start := time.Now()
			result, next, err := r.Resolve(ctx, "directory:11211")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(result, ResolveResult{Generation: 13, Addrs: []*Addr{
				NewAddr("tcp", "10.0.0.1:11211"), NewAddr("tcp", "[2001:db8::1]:11212"),
			}}) {
				t.Fatalf("got %#v, want %#v", result, ResolveResult{Generation: 13, Addrs: []*Addr{
					NewAddr("tcp", "10.0.0.1:11211"), NewAddr("tcp", "[2001:db8::1]:11212"),
				}})
			}
			if next == nil {
				t.Fatalf("got nil, want non-nil")
			}
			if next.Before(start.Add(test.wantWait)) {
				t.Fatalf("got true, want false")
			}
			if next.After(time.Now().Add(test.wantWait)) {
				t.Fatalf("got true, want false")
			}
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Fatalf("got false, want true")
			}
			if !reflect.DeepEqual(conn.deadline, deadline) {
				t.Fatalf("got %#v, want %#v", conn.deadline, deadline)
			}
			if !reflect.DeepEqual(conn.writes.String(), "config get cluster\r\n") {
				t.Fatalf("got %#v, want %#v", conn.writes.String(), "config get cluster\r\n")
			}
		})
	}
}

func TestAutoDiscoveryConnectionLifecycle(t *testing.T) {
	target, accepted := configServer(t, func(conn net.Conn, request int32) error {
		if request == 3 {
			return io.EOF
		}
		_, err := io.WriteString(conn, configResponse(fmt.Sprint(request), "cache.example|10.0.0.1|11211"))
		return err
	})
	r := NewAutoDiscovery(time.Minute)
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	for _, generation := range []uint64{1, 2} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		result, _, err := r.Resolve(ctx, "tcp://"+target)
		cancel() // A completed request's cancellation must not poison reuse.
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !reflect.DeepEqual(result.Generation, generation) {
			t.Fatalf("got %#v, want %#v", result.Generation, generation)
		}
	}
	if !testEqualValues(accepted.Load(), 1) {
		t.Fatalf("got %#v, want %#v", accepted.Load(), 1)
	}
	_, _, err := r.Resolve(t.Context(), target)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got error %v, want %v", err, io.ErrUnexpectedEOF)
	}
	if !testEqualValues(accepted.Load(), 1) {
		t.Fatalf("a failed exchange must not retry immediately: got %#v, want %#v", accepted.Load(), 1)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	result, _, err := r.Resolve(ctx, target)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(result.Generation, uint64(4)) {
		t.Fatalf("got %#v, want %#v", result.Generation, uint64(4))
	}
	if !testEqualValues(accepted.Load(), 2) {
		t.Fatalf("the next attempt must reconnect: got %#v, want %#v", accepted.Load(), 2)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	_, _, err = r.Resolve(t.Context(), target)
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("got error %v, want %v", err, net.ErrClosed)
	}
}

func TestAutoDiscoveryInvalidTarget(t *testing.T) {
	for _, test := range []struct {
		target  string
		wantErr error
	}{
		{"", ErrInvalidAddress},
		{"udp://127.0.0.1:11211", ErrInvalidNetworkProtocol},
	} {
		t.Run(test.target, func(t *testing.T) {
			r := NewAutoDiscovery(time.Second)
			t.Cleanup(func() {
				if err := r.Close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})
			result, next, err := r.Resolve(t.Context(), test.target)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("got error %v, want %v", err, test.wantErr)
			}
			if !testIsEmpty(result) {
				t.Fatalf("got non-empty %#v", result)
			}
			if next == nil {
				t.Fatalf("got nil, want non-nil")
			}
		})
	}
}

func TestAutoDiscoveryCloseAlreadyClosedConnection(t *testing.T) {
	target, _ := configServer(t, func(net.Conn, int32) error { return nil })
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", target)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	r := NewAutoDiscovery(time.Minute)
	r.conn = conn
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	// A cancellation callback can close the socket before Close detaches it.
	if err := conn.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	_, _, err = r.Resolve(t.Context(), target)
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("got error %v, want %v", err, net.ErrClosed)
	}
}

func TestAutoDiscoveryFailure(t *testing.T) {
	readErr, writeErr := errors.New("read failed"), errors.New("write failed")
	for _, test := range []struct {
		name       string
		reader     io.Reader
		writeErr   error
		wantErr    error
		wantCached bool
	}{
		{"timeout uses cache", iotest.ErrReader(context.DeadlineExceeded), nil, nil, true},
		{"EOF", strings.NewReader(""), nil, io.ErrUnexpectedEOF, false},
		{"read failure", iotest.ErrReader(readErr), nil, readErr, false},
		{"write failure", strings.NewReader(""), writeErr, writeErr, false},
		{"server error", strings.NewReader("SERVER_ERROR unavailable\r\n"), nil, ErrMalformedResponse, false},
		{"no config", strings.NewReader("END\r\n"), nil, ErrNoClusterConfig, false},
		{"invalid config", strings.NewReader(configResponse("invalid", "cache.example|10.0.0.1|11211")), nil, ErrMalformedResponse, false},
		{"duplicate config at cached generation", strings.NewReader(configResponse("12", "a.example|10.0.0.1|11211 b.example|10.0.0.1|11211")), nil, ErrMalformedResponse, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cached := ResolveResult{Generation: 12, Addrs: []*Addr{NewAddr("tcp", "10.0.0.1:11211")}}
			conn := &discoveryConn{reader: test.reader, writeErr: test.writeErr}
			r := NewAutoDiscovery(time.Minute)
			r.conn, r.cached = conn, cached
			t.Cleanup(func() {
				if err := r.Close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})

			result, next, err := r.Resolve(t.Context(), "directory:11211")
			if next == nil {
				t.Fatalf("failed attempts must schedule another resolve")
			}
			if test.wantCached {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !reflect.DeepEqual(result, cached) {
					t.Fatalf("got %#v, want %#v", result, cached)
				}
			} else {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("got error %v, want %v", err, test.wantErr)
				}
				if !testIsEmpty(result) {
					t.Fatalf("got non-empty %#v", result)
				}
			}
			if !reflect.DeepEqual(r.cached, cached) {
				t.Fatalf("failed exchanges must preserve the last complete config: got %#v, want %#v", r.cached, cached)
			}
			if r.conn != nil {
				t.Fatalf("a failed exchange must discard its connection: got %#v, want nil", r.conn)
			}
			if !reflect.DeepEqual(conn.closes, 1) {
				t.Fatalf("got %#v, want %#v", conn.closes, 1)
			}
			if test.writeErr == nil {
				if !reflect.DeepEqual(conn.writes.String(), "config get cluster\r\n") {
					t.Fatalf("got %#v, want %#v", conn.writes.String(), "config get cluster\r\n")
				}
			}
		})
	}
}

func TestAutoDiscoveryDuplicateConfigPreservesCache(t *testing.T) {
	r := NewAutoDiscovery(time.Minute)
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	conn := &discoveryConn{reader: strings.NewReader(configResponse("12", "a.example|10.0.0.1|11211"))}
	r.conn = conn
	wantCached := ResolveResult{Generation: 12, Addrs: []*Addr{NewAddr("tcp", "10.0.0.1:11211")}}

	result, _, err := r.Resolve(t.Context(), "directory:11211")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(result, wantCached) {
		t.Fatalf("got %#v, want %#v", result, wantCached)
	}

	conn.reader = strings.NewReader(configResponse("13", "a.example|10.0.0.2|11211 b.example|10.0.0.2|11211"))
	result, next, err := r.Resolve(t.Context(), "directory:11211")
	if !errors.Is(err, ErrMalformedResponse) {
		t.Fatalf("got error %v, want %v", err, ErrMalformedResponse)
	}
	if !testIsEmpty(result) {
		t.Fatalf("got non-empty %#v", result)
	}
	if next == nil {
		t.Fatalf("invalid membership must leave discovery scheduled to retry")
	}

	r.conn = &discoveryConn{reader: iotest.ErrReader(context.DeadlineExceeded)}
	result, next, err = r.Resolve(t.Context(), "directory:11211")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(result, wantCached) {
		t.Fatalf("a timeout must return the last valid membership: got %#v, want %#v", result, wantCached)
	}
	if next == nil {
		t.Fatalf("got nil, want non-nil")
	}

	r.conn = &discoveryConn{reader: strings.NewReader(configResponse("13", "a.example|10.0.0.2|11211"))}
	result, next, err = r.Resolve(t.Context(), "directory:11211")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(result, ResolveResult{Generation: 13, Addrs: []*Addr{NewAddr("tcp", "10.0.0.2:11211")}}) {
		t.Fatalf("a corrected response at the rejected generation must recover discovery: got %#v, want %#v", result, ResolveResult{Generation: 13, Addrs: []*Addr{NewAddr("tcp", "10.0.0.2:11211")}})
	}
	if next == nil {
		t.Fatalf("got nil, want non-nil")
	}
}

func TestAutoDiscoveryGeneration(t *testing.T) {
	cached := ResolveResult{Generation: 12, Addrs: []*Addr{NewAddr("tcp", "10.0.0.1:11211")}}
	updated := ResolveResult{Generation: 13, Addrs: []*Addr{NewAddr("tcp", "10.0.0.2:11211")}}
	for _, test := range []struct {
		name       string
		generation uint64
		want       ResolveResult
		wantErr    error
	}{
		{"stale", 11, cached, ErrStaleConfig},
		{"equal", 12, cached, nil},
		{"newer", 13, updated, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			wire := configResponse(fmt.Sprint(test.generation), "cache.example|10.0.0.2|11211")
			conn := &discoveryConn{reader: strings.NewReader(wire)}
			r := NewAutoDiscovery(time.Minute)
			r.conn, r.cached = conn, cached
			t.Cleanup(func() {
				if err := r.Close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})

			result, next, err := r.Resolve(t.Context(), "directory:11211")
			if next == nil {
				t.Fatalf("got nil, want non-nil")
			}
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("got error %v, want %v", err, test.wantErr)
				}
				if !testIsEmpty(result) {
					t.Fatalf("got non-empty %#v", result)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !reflect.DeepEqual(result, test.want) {
					t.Fatalf("got %#v, want %#v", result, test.want)
				}
			}
			if !reflect.DeepEqual(r.cached, test.want) {
				t.Fatalf("got %#v, want %#v", r.cached, test.want)
			}
			if r.conn != conn {
				t.Fatalf("complete replies leave the connection reusable: got %p, want %p", r.conn, conn)
			}
			if !testIsZero(conn.closes) {
				t.Fatalf("got non-zero %#v", conn.closes)
			}
		})
	}
}

func TestAutoDiscoveryCacheOwnership(t *testing.T) {
	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("cached=%t", cached), func(t *testing.T) {
			want := NewAddr("tcp", "10.0.0.1:11211")
			r := NewAutoDiscovery(time.Minute)
			t.Cleanup(func() {
				if err := r.Close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})
			var reader io.Reader = strings.NewReader(configResponse("12", "cache.example|10.0.0.1|11211"))
			if cached {
				r.cached = ResolveResult{Generation: 12, Addrs: []*Addr{want.Clone()}}
				reader = iotest.ErrReader(context.DeadlineExceeded)
			}
			r.conn = &discoveryConn{reader: reader}

			result, _, err := r.Resolve(t.Context(), "directory:11211")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(result.Addrs) != 1 {
				t.Fatalf("got len=%d, want %d", len(result.Addrs), 1)
			}
			result.Addrs[0].Network, result.Addrs[0].Address = "udp", "caller.example:11211"
			result.Addrs[0] = NewAddr("tcp", "replacement.example:11211")
			if !reflect.DeepEqual(r.cached, ResolveResult{Generation: 12, Addrs: []*Addr{want}}) {
				t.Fatalf("got %#v, want %#v", r.cached, ResolveResult{Generation: 12, Addrs: []*Addr{want}})
			}
		})
	}
}

func TestAutoDiscoveryOrdersCachedAddresses(t *testing.T) {
	r := NewAutoDiscovery(time.Minute)
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	r.conn = &discoveryConn{reader: strings.NewReader(configResponse("12", "b.example|10.0.0.2|11211 a.example|10.0.0.1|11211"))}

	result, _, err := r.Resolve(t.Context(), "directory:11211")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []*Addr{NewAddr("tcp", "10.0.0.1:11211"), NewAddr("tcp", "10.0.0.2:11211")}
	if !reflect.DeepEqual(result.Addrs, want) {
		t.Fatalf("got %#v, want %#v", result.Addrs, want)
	}
	if !reflect.DeepEqual(r.cached.Addrs, want) {
		t.Fatalf("got %#v, want %#v", r.cached.Addrs, want)
	}
}

func TestAutoDiscoveryTimeoutWithoutCache(t *testing.T) {
	conn := &discoveryConn{reader: iotest.ErrReader(context.DeadlineExceeded)}
	r := NewAutoDiscovery(time.Minute)
	r.conn = conn
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	result, next, err := r.Resolve(t.Context(), "directory:11211")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got error %v, want %v", err, context.DeadlineExceeded)
	}
	if !testIsEmpty(result) {
		t.Fatalf("got non-empty %#v", result)
	}
	if next == nil {
		t.Fatalf("got nil, want non-nil")
	}
	if r.conn != nil {
		t.Fatalf("got %#v, want nil", r.conn)
	}
	if !reflect.DeepEqual(conn.closes, 1) {
		t.Fatalf("got %#v, want %#v", conn.closes, 1)
	}
}

func TestAutoDiscoveryClearsPreviousDeadline(t *testing.T) {
	conn := &discoveryConn{reader: strings.NewReader(configResponse("1", "cache.example|10.0.0.1|11211"))}
	r := NewAutoDiscovery(time.Minute)
	r.conn = conn
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, _, err := r.Resolve(ctx, "directory:11211")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if conn.deadline.IsZero() {
		t.Fatalf("got true, want false")
	}

	conn.reader = strings.NewReader(configResponse("2", "cache.example|10.0.0.2|11211"))
	_, _, err = r.Resolve(t.Context(), "directory:11211")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !conn.deadline.IsZero() {
		t.Fatalf("a reused connection must use the current request's deadline")
	}
}

func TestAutoDiscoveryInterruption(t *testing.T) {
	for _, operation := range []string{"cancel", "close"} {
		t.Run(operation, func(t *testing.T) {
			conn, peer := net.Pipe()
			t.Cleanup(func() {
				if err := peer.Close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})
			r := NewAutoDiscovery(time.Minute)
			r.conn = conn
			r.cached = ResolveResult{Generation: 1, Addrs: []*Addr{NewAddr("tcp", "10.0.0.1:11211")}}
			t.Cleanup(func() {
				if err := r.Close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var result ResolveResult
			var next *time.Time
			var err error
			finished := make(chan struct{})
			go func() {
				result, next, err = r.Resolve(ctx, "directory:11211")
				close(finished)
			}()
			if err := peer.SetDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			command, readErr := bufio.NewReader(peer).ReadString('\n')
			if readErr != nil {
				t.Fatalf("unexpected error: %v", readErr)
			}
			if !reflect.DeepEqual(command, "config get cluster\r\n") {
				t.Fatalf("got %#v, want %#v", command, "config get cluster\r\n")
			}

			wantErr := context.Canceled
			if operation == "close" {
				if err := r.Close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				wantErr = net.ErrClosed
			} else {
				cancel()
			}
			waitConfigSignal(t, finished)
			if !errors.Is(err, wantErr) {
				t.Fatalf("got error %v, want %v", err, wantErr)
			}
			if !testIsEmpty(result) {
				t.Fatalf("cancellation must not fall back to cached data: got non-empty %#v", result)
			}
			if next == nil {
				t.Fatalf("got nil, want non-nil")
			}
			_, readErr = peer.Read(make([]byte, 1))
			if !errors.Is(readErr, io.EOF) {
				t.Fatalf("the interrupted connection must be closed: got error %v, want %v", readErr, io.EOF)
			}
		})
	}
}

func TestReadConfigResponse(t *testing.T) {
	for _, test := range []struct {
		name, wire string
		generation uint64
		addresses  []string
	}{
		{
			"AWS",
			configResponse("12", "cache-1.example|10.0.0.1|11211 cache-2.example||11212"),
			12,
			[]string{"10.0.0.1:11211", "cache-2.example:11212"},
		},
		{
			"Google IPv6",
			configResponse("2", "10.0.0.1|10.0.0.1|11211 |2001:db8::1|11212"),
			2,
			[]string{"10.0.0.1:11211", "[2001:db8::1]:11212"},
		},
		{
			"preserves hostname and port",
			configResponse("1", "CACHE.EXAMPLE.||011211"),
			1,
			[]string{"CACHE.EXAMPLE.:011211"},
		},
		{
			"preserves IPv6 spelling",
			configResponse("1", "cache.example|2001:0DB8:0000:0000:0000:0000:0000:0001|011211"),
			1,
			[]string{"[2001:0DB8:0000:0000:0000:0000:0000:0001]:011211"},
		},
		{
			"preserves mapped IPv4",
			configResponse("1", "cache.example|::FFFF:127.0.0.1|011211"),
			1,
			[]string{"[::FFFF:127.0.0.1]:011211"},
		},
		{
			"distinct IP spellings",
			configResponse("1", "a.example|10.0.0.1|11211 b.example|::ffff:10.0.0.1|11211"),
			1,
			[]string{"10.0.0.1:11211", "[::ffff:10.0.0.1]:11211"},
		},
		{
			"distinct hostname spellings",
			configResponse("1", "CACHE.EXAMPLE||11211 cache.example||11211"),
			1,
			[]string{"CACHE.EXAMPLE:11211", "cache.example:11211"},
		},
		{
			"absolute and relative hostnames",
			configResponse("1", "cache.example.||11211 cache.example||11211"),
			1,
			[]string{"cache.example.:11211", "cache.example:11211"},
		},
		{
			"distinct port spellings",
			configResponse("1", "cache.example||011211 cache.example||11211"),
			1,
			[]string{"cache.example:011211", "cache.example:11211"},
		},
		{
			"CRLF framing",
			configResponse("1", "cache.example|127.0.0.1|11211"),
			1,
			[]string{"127.0.0.1:11211"},
		},
		{
			"LF",
			strings.ReplaceAll(configResponse("1", "cache.example|127.0.0.1|11211"), "\r\n", "\n"),
			1,
			[]string{"127.0.0.1:11211"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := bufio.NewReader(strings.NewReader(test.wire))
			result, err := readConfigResponse(t.Context(), reader)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(result.Generation, test.generation) {
				t.Fatalf("got %#v, want %#v", result.Generation, test.generation)
			}
			if len(result.Addrs) != len(test.addresses) {
				t.Fatalf("got len=%d, want %d", len(result.Addrs), len(test.addresses))
			}
			for i, address := range test.addresses {
				if !reflect.DeepEqual(result.Addrs[i], NewAddr("tcp", address)) {
					t.Fatalf("got %#v, want %#v", result.Addrs[i], NewAddr("tcp", address))
				}
			}
		})
	}
}

func TestReadConfigResponseInvalid(t *testing.T) {
	for _, test := range []struct {
		name, wire string
	}{
		{"empty stream", ""},
		{"server error", "SERVER_ERROR config unavailable\r\n"},
		{"unknown command", "ERROR\r\n"},
		{"wrong key", strings.Replace(configResponse("1", "cache.example|10.0.0.1|11211"), "CONFIG cluster", "CONFIG other", 1)},
		{"wrong flags", strings.Replace(configResponse("1", "cache.example|10.0.0.1|11211"), "cluster 0", "cluster 1", 1)},
		{"bad length", "CONFIG cluster 0 nope\r\n"},
		{"empty body", "CONFIG cluster 0 0\r\n\r\nEND\r\n"},
		{"truncated body", "CONFIG cluster 0 40\r\n1\ncache"},
		{"missing END", strings.TrimSuffix(configResponse("1", "cache.example|10.0.0.1|11211"), "END\r\n")},
		{"wrong terminator", strings.TrimSuffix(configResponse("1", "cache.example|10.0.0.1|11211"), "END\r\n") + "ENDinvalid\r\n"},
		{"bad generation", configResponse("v1", "cache.example||11211")},
		{"empty nodes", configResponse("1", "")},
		{"bad node fields", configResponse("1", "cache.example|11211")},
		{"extra node field", configResponse("1", "cache.example|10.0.0.1|11211|extra")},
		{"empty address", configResponse("1", "||11211")},
		{"bad port", configResponse("1", "cache.example|10.0.0.1|invalid")},
		{"duplicate node", configResponse("1", "cache.example|10.0.0.1|11211 cache.example|10.0.0.1|11211")},
		{"duplicate IP with different hostnames", configResponse("1", "a.example|10.0.0.1|11211 b.example|10.0.0.1|11211")},
		{"duplicate hostname", configResponse("1", "CACHE.EXAMPLE.||011211 CACHE.EXAMPLE.||011211")},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := readConfigResponse(t.Context(), bufio.NewReader(strings.NewReader(test.wire)))
			if !errors.Is(err, ErrMalformedResponse) {
				t.Fatalf("got error %v, want %v", err, ErrMalformedResponse)
			}
			if !testIsEmpty(result) {
				t.Fatalf("got non-empty %#v", result)
			}
		})
	}
}

func TestReadConfigResponseReadError(t *testing.T) {
	readErr := errors.New("read failed")
	for _, test := range []struct {
		name, prefix string
	}{
		{"header", ""},
		{"generation", "CONFIG cluster 0 31\r\n"},
		{"nodes", "CONFIG cluster 0 31\r\n1\n"},
		{"terminator", "CONFIG cluster 0 31\r\n1\ncache.example|10.0.0.1|11211\n\r\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := io.MultiReader(strings.NewReader(test.prefix), iotest.ErrReader(readErr))
			result, err := readConfigResponse(t.Context(), bufio.NewReader(reader))
			if !errors.Is(err, readErr) {
				t.Fatalf("got error %v, want %v", err, readErr)
			}
			if !testIsEmpty(result) {
				t.Fatalf("got non-empty %#v", result)
			}
		})
	}
}

func TestReadConfigResponseCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := readConfigResponse(ctx, bufio.NewReader(strings.NewReader("")))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got error %v, want %v", err, context.Canceled)
	}
	if !testIsEmpty(result) {
		t.Fatalf("got non-empty %#v", result)
	}
}

func TestReadConfigResponseStopsAtEND(t *testing.T) {
	input, output := io.Pipe()
	t.Cleanup(func() {
		if err := input.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := output.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	var result ResolveResult
	var err error
	finished := make(chan struct{})
	go func() {
		result, err = readConfigResponse(t.Context(), bufio.NewReader(input))
		close(finished)
	}()
	_, writeErr := io.WriteString(output, configResponse("1", "cache.example|127.0.0.1|11211"))
	if writeErr != nil {
		t.Fatalf("unexpected error: %v", writeErr)
	}
	waitConfigSignal(t, finished)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(result.Generation, uint64(1)) {
		t.Fatalf("got %#v, want %#v", result.Generation, uint64(1))
	}
	if len(result.Addrs) != 1 {
		t.Fatalf("got len=%d, want %d", len(result.Addrs), 1)
	}
	if !reflect.DeepEqual(result.Addrs[0], NewAddr("tcp", "127.0.0.1:11211")) {
		t.Fatalf("got %#v, want %#v", result.Addrs[0], NewAddr("tcp", "127.0.0.1:11211"))
	}
}
