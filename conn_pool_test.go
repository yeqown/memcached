package memcached

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestConnPoolClose(t *testing.T) {
	for _, state := range []string{"idle", "borrowed"} {
		t.Run(state, func(t *testing.T) {
			raw := newTestConn()
			dials := 0
			pool := newConnPool(1, 1, 0, 0, func(context.Context) (memcachedConn, error) {
				dials++
				return raw, nil
			})
			t.Cleanup(func() {
				if err := pool.close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})
			cn, err := pool.get(t.Context())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if state == "idle" {
				if err := pool.put(cn); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			if err := pool.close(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if err := pool.close(); err != nil {
				t.Fatalf("closing the pool is idempotent: %v", err)
			}
			requirePoolClosed(t, pool)
			if !reflect.DeepEqual(dials, 1) {
				t.Fatalf("closed pools must not dial: got %#v, want %#v", dials, 1)
			}
			if state == "borrowed" {
				if !testIsZero(raw.closes.Load()) {
					t.Fatalf("borrowed connections close when returned: got non-zero %#v", raw.closes.Load())
				}
				if !reflect.DeepEqual(pool.stats().TotalConns, 1) {
					t.Fatalf("got %#v, want %#v", pool.stats().TotalConns, 1)
				}
				if err := pool.put(cn); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			if !testEqualValues(raw.closes.Load(), 1) {
				t.Fatalf("got %#v, want %#v", raw.closes.Load(), 1)
			}
			if !testIsZero(pool.stats().TotalConns) {
				t.Fatalf("got non-zero %#v", pool.stats().TotalConns)
			}
			if !testIsZero(pool.stats().IdleConns) {
				t.Fatalf("got non-zero %#v", pool.stats().IdleConns)
			}
		})
	}
}

func TestConnPoolGetInterruptedByClose(t *testing.T) {
	for _, stage := range []string{"waiting for capacity", "dialing"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				raw := newTestConn()
				started, proceed := make(chan struct{}), make(chan struct{})
				pool := newConnPool(1, 1, 0, 0, func(context.Context) (memcachedConn, error) {
					if stage == "dialing" {
						close(started)
						<-proceed
					}
					return raw, nil
				})
				t.Cleanup(func() {
					if err := pool.close(); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
				})
				var borrowed memcachedConn
				if stage == "waiting for capacity" {
					var err error
					borrowed, err = pool.get(t.Context())
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
				}
				result := make(chan poolGetResult, 1)
				go func() {
					cn, err := pool.get(t.Context())
					result <- poolGetResult{cn: cn, err: err}
				}()
				if stage == "dialing" {
					<-started
				}
				synctest.Wait()
				if !testIsEmpty(result) {
					t.Fatalf("got non-empty %#v", result)
				}
				if err := pool.close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if stage == "dialing" {
					close(proceed)
				}
				got := awaitPoolGet(t, result)
				if got.cn != nil {
					t.Fatalf("got %#v, want nil", got.cn)
				}
				if got.err == nil || !strings.Contains(got.err.Error(), "connection pool is closed") {
					t.Fatalf("error %v does not contain %v", got.err, "connection pool is closed")
				}
				if borrowed != nil {
					if err := pool.put(borrowed); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
				}
				if !testEqualValues(raw.closes.Load(), 1) {
					t.Fatalf("got %#v, want %#v", raw.closes.Load(), 1)
				}
				if !testIsZero(pool.stats().TotalConns) {
					t.Fatalf("got non-zero %#v", pool.stats().TotalConns)
				}
			})
		})
	}
}

func TestConnPoolDialRetainsCapacityUntilCompletion(t *testing.T) {
	dialErr := errors.New("dial failed")
	for _, test := range []struct {
		name      string
		firstErr  error
		wantDials int32
	}{
		{name: "success", wantDials: 1},
		{name: "failure", firstErr: dialErr, wantDials: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				started, proceed := make(chan struct{}), make(chan struct{})
				finish := sync.OnceFunc(func() { close(proceed) })
				defer finish()
				pool := newConnPool(1, 1, 0, 0, func(context.Context) (memcachedConn, error) {
					if calls.Add(1) == 1 {
						close(started)
						<-proceed
						if test.firstErr != nil {
							return nil, test.firstErr
						}
					}
					return newTestConn(), nil
				})
				t.Cleanup(func() {
					if err := pool.close(); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
				})
				first, second := make(chan poolGetResult, 1), make(chan poolGetResult, 1)
				go func() {
					cn, err := pool.get(t.Context())
					first <- poolGetResult{cn: cn, err: err}
				}()
				<-started
				go func() {
					cn, err := pool.get(t.Context())
					second <- poolGetResult{cn: cn, err: err}
				}()
				synctest.Wait()
				if !testEqualValues(calls.Load(), 1) {
					t.Fatalf("a pending dial retains the only connection slot: got %#v, want %#v", calls.Load(), 1)
				}
				if !testIsEmpty(second) {
					t.Fatalf("got non-empty %#v", second)
				}
				finish()
				gotFirst := awaitPoolGet(t, first)
				if test.firstErr != nil {
					if !errors.Is(gotFirst.err, test.firstErr) {
						t.Fatalf("got error %v, want %v", gotFirst.err, test.firstErr)
					}
					if gotFirst.cn != nil {
						t.Fatalf("got %#v, want nil", gotFirst.cn)
					}
				} else {
					if gotFirst.err != nil {
						t.Fatalf("unexpected error: %v", gotFirst.err)
					}
					if err := pool.put(gotFirst.cn); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
				}
				gotSecond := awaitPoolGet(t, second)
				if gotSecond.err != nil {
					t.Fatalf("unexpected error: %v", gotSecond.err)
				}
				if gotSecond.cn == nil {
					t.Fatalf("got nil, want non-nil")
				}
				if err := pool.put(gotSecond.cn); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !testEqualValues(calls.Load(), test.wantDials) {
					t.Fatalf("got %#v, want %#v", calls.Load(), test.wantDials)
				}
				if !reflect.DeepEqual(pool.stats().TotalConns, 1) {
					t.Fatalf("got %#v, want %#v", pool.stats().TotalConns, 1)
				}
			})
		})
	}
}

func TestConnPoolPutReturnsCloseError(t *testing.T) {
	for _, reason := range []string{"pool closed", "idle limit"} {
		t.Run(reason, func(t *testing.T) {
			pool := newConnPool(1, 2, 0, 0, func(context.Context) (memcachedConn, error) {
				return newTestConn(), nil
			})
			t.Cleanup(func() {
				if err := pool.close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})
			idle, err := pool.get(t.Context())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			borrowed, err := pool.get(t.Context())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if err := pool.put(idle); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if reason == "pool closed" {
				if err := pool.close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			raw := borrowed.(*testConn)
			closeErr := errors.New("connection close failed")
			raw.closeErr = closeErr
			if err := pool.put(borrowed); !errors.Is(err, closeErr) {
				t.Fatalf("got error %v, want %v", err, closeErr)
			}
			if !testEqualValues(raw.closes.Load(), 1) {
				t.Fatalf("got %#v, want %#v", raw.closes.Load(), 1)
			}
		})
	}
}

func TestConnPoolReusesReturnedConnections(t *testing.T) {
	var calls int
	pool := newConnPool(3, 3, 0, 0, func(context.Context) (memcachedConn, error) {
		calls++
		return newTestConn(), nil
	})
	t.Cleanup(func() {
		if err := pool.close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	conns := make([]memcachedConn, 3)
	for i := range conns {
		cn, err := pool.get(t.Context())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cn.getConnPool() != pool {
			t.Fatalf("got %p, want %p", cn.getConnPool(), pool)
		}
		conns[i] = cn
	}
	if !reflect.DeepEqual(pool.stats().TotalConns, 3) {
		t.Fatalf("got %#v, want %#v", pool.stats().TotalConns, 3)
	}
	if !testIsZero(pool.stats().IdleConns) {
		t.Fatalf("got non-zero %#v", pool.stats().IdleConns)
	}
	for _, cn := range conns {
		if err := pool.put(cn); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	stats := pool.stats()
	if !reflect.DeepEqual(stats.TotalConns, 3) {
		t.Fatalf("got %#v, want %#v", stats.TotalConns, 3)
	}
	if !reflect.DeepEqual(stats.IdleConns, 3) {
		t.Fatalf("got %#v, want %#v", stats.IdleConns, 3)
	}
	if !reflect.DeepEqual(stats.MaxConns, 3) {
		t.Fatalf("got %#v, want %#v", stats.MaxConns, 3)
	}
	if !reflect.DeepEqual(stats.MaxIdle, 3) {
		t.Fatalf("got %#v, want %#v", stats.MaxIdle, 3)
	}
	for _, want := range conns {
		cn, err := pool.get(t.Context())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cn != want {
			t.Fatalf("got %p, want %p", cn, want)
		}
	}
	if !reflect.DeepEqual(calls, 3) {
		t.Fatalf("reuse must not dial new connections: got %#v, want %#v", calls, 3)
	}
	if err := pool.close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, cn := range conns {
		if err := pool.put(cn); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if !testIsZero(pool.stats().TotalConns) {
		t.Fatalf("got non-zero %#v", pool.stats().TotalConns)
	}
}

func TestConnPoolReuseDoesNotAllocate(t *testing.T) {
	pool := newConnPool(1, 1, 0, 0, createTestConn)
	t.Cleanup(func() {
		if err := pool.close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	ctx := context.Background()
	cn, err := pool.get(ctx)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := pool.put(cn); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	allocs := testing.AllocsPerRun(100, func() {
		cn, err := pool.get(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := pool.put(cn); err != nil {
			t.Fatal(err)
		}
	})
	if !testIsZero(allocs) {
		t.Fatalf("reusing an idle connection without waiters must not allocate: got non-zero %#v", allocs)
	}
}

func BenchmarkConnPoolReuse(b *testing.B) {
	for _, parallel := range []bool{false, true} {
		name := "serial"
		if parallel {
			name = "parallel"
		}
		b.Run(name, func(b *testing.B) {
			pool := newConnPool(100, 100, 0, 0, createTestConn)
			b.Cleanup(func() { _ = pool.close() })
			ctx := context.Background()
			once := func() {
				cn, err := pool.get(ctx)
				if err != nil {
					b.Error(err)
					return
				}
				if err := pool.put(cn); err != nil {
					b.Error(err)
				}
			}
			once()
			b.ReportAllocs()
			b.ResetTimer()
			if parallel {
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						once()
					}
				})
			} else {
				for b.Loop() {
					once()
				}
			}
		})
	}
}

func TestConnPoolPutEnforcesMaxIdle(t *testing.T) {
	for _, test := range []struct {
		name      string
		maxIdle   int
		wantIdle  int
		wantClose int64
	}{
		{name: "one idle", maxIdle: 1, wantIdle: 1, wantClose: 2},
		{name: "two idle", maxIdle: 2, wantIdle: 2, wantClose: 1},
		{name: "no idle limit", maxIdle: 0, wantIdle: 3, wantClose: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			pool := newConnPool(test.maxIdle, 3, 0, 0, func(context.Context) (memcachedConn, error) {
				return newTestConn(), nil
			})
			t.Cleanup(func() {
				if err := pool.close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})
			conns := make([]memcachedConn, 3)
			for i := range conns {
				cn, err := pool.get(t.Context())
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				conns[i] = cn
			}
			for _, cn := range conns {
				if err := pool.put(cn); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			stats := pool.stats()
			if !reflect.DeepEqual(stats.TotalConns, test.wantIdle) {
				t.Fatalf("got %#v, want %#v", stats.TotalConns, test.wantIdle)
			}
			if !reflect.DeepEqual(stats.IdleConns, test.wantIdle) {
				t.Fatalf("got %#v, want %#v", stats.IdleConns, test.wantIdle)
			}
			if !reflect.DeepEqual(stats.maxIdleClosed, test.wantClose) {
				t.Fatalf("got %#v, want %#v", stats.maxIdleClosed, test.wantClose)
			}
			for _, cn := range conns[test.wantIdle:] {
				if !testEqualValues(cn.(*testConn).closes.Load(), 1) {
					t.Fatalf("got %#v, want %#v", cn.(*testConn).closes.Load(), 1)
				}
			}
			for _, want := range conns[:test.wantIdle] {
				cn, err := pool.get(t.Context())
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if cn != want {
					t.Fatalf("got %p, want %p", cn, want)
				}
			}
			if err := pool.close(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, cn := range conns[:test.wantIdle] {
				if err := pool.put(cn); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			if !testIsZero(pool.stats().TotalConns) {
				t.Fatalf("got non-zero %#v", pool.stats().TotalConns)
			}
		})
	}
}

func TestConnPoolGetWait(t *testing.T) {
	for _, test := range []struct {
		name    string
		wantErr error
	}{
		{name: "returned connection"},
		{name: "canceled", wantErr: context.Canceled},
		{name: "deadline exceeded", wantErr: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pool := newConnPool(1, 1, 0, 0, createTestConn)
				t.Cleanup(func() {
					if err := pool.close(); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
				})
				cn, err := pool.get(t.Context())
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				var ctx context.Context
				var cancel context.CancelFunc
				if test.wantErr == context.DeadlineExceeded {
					ctx, cancel = context.WithTimeout(t.Context(), time.Second)
				} else {
					ctx, cancel = context.WithCancel(t.Context())
				}
				defer cancel()
				result := make(chan poolGetResult, 1)
				go func() {
					cn, err := pool.get(ctx)
					result <- poolGetResult{cn, err}
				}()
				synctest.Wait()
				if !testIsEmpty(result) {
					t.Fatalf("get must wait while the only connection is borrowed: got non-empty %#v", result)
				}
				switch test.wantErr {
				case nil:
					if err := pool.put(cn); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
				case context.DeadlineExceeded:
					time.Sleep(time.Second)
				case context.Canceled:
					cancel()
				}
				got := awaitPoolGet(t, result)
				if test.wantErr == nil {
					if got.err != nil {
						t.Fatalf("unexpected error: %v", got.err)
					}
					if got.cn != cn {
						t.Fatalf("got %p, want %p", got.cn, cn)
					}
				} else {
					if !errors.Is(got.err, test.wantErr) {
						t.Fatalf("got error %v, want %v", got.err, test.wantErr)
					}
					if got.cn != nil {
						t.Fatalf("got %#v, want nil", got.cn)
					}
					// An interrupted waiter must leave the borrowed connection reusable.
					if err := pool.put(cn); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					reused, err := pool.get(t.Context())
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					if reused != cn {
						t.Fatalf("got %p, want %p", reused, cn)
					}
				}
				if !reflect.DeepEqual(pool.stats().TotalConns, 1) {
					t.Fatalf("got %#v, want %#v", pool.stats().TotalConns, 1)
				}
				if !testIsZero(pool.stats().IdleConns) {
					t.Fatalf("got non-zero %#v", pool.stats().IdleConns)
				}
				if err := pool.close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if err := pool.put(cn); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})
		})
	}
}

func TestConnPoolWakesWaitersAfterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := newConnPool(1, 1, 0, 0, createTestConn)
		t.Cleanup(func() {
			if err := pool.close(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
		for range 2 {
			owner, err := pool.get(t.Context())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			canceled := make(chan poolGetResult, 1)
			go func() {
				cn, err := pool.get(ctx)
				canceled <- poolGetResult{cn, err}
			}()
			const waiters = 4
			results := make(chan poolGetResult, waiters)
			for range waiters {
				go func() {
					cn, err := pool.get(t.Context())
					results <- poolGetResult{cn, err}
				}()
			}
			synctest.Wait()
			if !testIsEmpty(results) {
				t.Fatalf("got non-empty %#v", results)
			}
			cancel()
			got := awaitPoolGet(t, canceled)
			if !errors.Is(got.err, context.Canceled) {
				t.Fatalf("got error %v, want %v", got.err, context.Canceled)
			}
			if got.cn != nil {
				t.Fatalf("got %#v, want nil", got.cn)
			}
			if err := pool.put(owner); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for range waiters {
				got := awaitPoolGet(t, results)
				if got.err != nil {
					t.Fatalf("unexpected error: %v", got.err)
				}
				if got.cn != owner {
					t.Fatalf("got %p, want %p", got.cn, owner)
				}
				if err := pool.put(got.cn); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			if !reflect.DeepEqual(pool.stats().TotalConns, 1) {
				t.Fatalf("got %#v, want %#v", pool.stats().TotalConns, 1)
			}
			if !reflect.DeepEqual(pool.stats().IdleConns, 1) {
				t.Fatalf("got %#v, want %#v", pool.stats().IdleConns, 1)
			}
		}
	})
}

func TestConnPoolGetDialTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := newConnPool(1, 1, 0, 0, func(ctx context.Context) (memcachedConn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		t.Cleanup(func() {
			if err := pool.close(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		cn, err := pool.get(ctx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got error %v, want %v", err, context.DeadlineExceeded)
		}
		if cn != nil {
			t.Fatalf("got %#v, want nil", cn)
		}
		if !testIsZero(pool.stats().TotalConns) {
			t.Fatalf("failed dials must not consume connection capacity: got non-zero %#v", pool.stats().TotalConns)
		}
	})
}

func TestConnPoolCleanerExpiresOnlyIdleConnections(t *testing.T) {
	for _, test := range []struct {
		name                   string
		lifetime, idleTimeout  time.Duration
		wantIdle, wantLifetime int64
	}{
		{name: "idle timeout", idleTimeout: time.Second, wantIdle: 1},
		{name: "maximum lifetime", lifetime: time.Second, wantLifetime: 1},
		{name: "both limits", lifetime: time.Second, idleTimeout: time.Second, wantIdle: 1, wantLifetime: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pool := newConnPool(4, 4, test.lifetime, test.idleTimeout, func(context.Context) (memcachedConn, error) {
					return newTestConn(), nil
				})
				t.Cleanup(func() {
					if err := pool.close(); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
				})
				retained, err := pool.get(t.Context())
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				borrowed, err := pool.get(t.Context())
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				borrowed.(*testConn).createdAt = time.Now().Add(-time.Hour)
				borrowed.(*testConn).returnedAt = time.Now().Add(-time.Hour)
				var expired []memcachedConn
				if test.idleTimeout > 0 {
					cn, err := pool.get(t.Context())
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					cn.(*testConn).returnedAt = time.Now().Add(-time.Hour)
					expired = append(expired, cn)
				}
				if test.lifetime > 0 {
					cn, err := pool.get(t.Context())
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					cn.(*testConn).createdAt = time.Now().Add(-time.Hour)
					expired = append(expired, cn)
				}
				for _, cn := range expired {
					if err := pool.put(cn); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
				}
				if err := pool.put(retained); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				time.Sleep(time.Second)
				synctest.Wait()
				stats := pool.stats()
				if !reflect.DeepEqual(stats.TotalConns, 2) {
					t.Fatalf("got %#v, want %#v", stats.TotalConns, 2)
				}
				if !reflect.DeepEqual(stats.IdleConns, 1) {
					t.Fatalf("got %#v, want %#v", stats.IdleConns, 1)
				}
				if !reflect.DeepEqual(stats.maxIdleTimeClosed, test.wantIdle) {
					t.Fatalf("got %#v, want %#v", stats.maxIdleTimeClosed, test.wantIdle)
				}
				if !reflect.DeepEqual(stats.maxLifeTimeClosed, test.wantLifetime) {
					t.Fatalf("got %#v, want %#v", stats.maxLifeTimeClosed, test.wantLifetime)
				}
				if !testIsZero(stats.maxIdleClosed) {
					t.Fatalf("got non-zero %#v", stats.maxIdleClosed)
				}
				for _, cn := range expired {
					if !testEqualValues(cn.(*testConn).closes.Load(), 1) {
						t.Fatalf("got %#v, want %#v", cn.(*testConn).closes.Load(), 1)
					}
				}
				if !testIsZero(borrowed.(*testConn).closes.Load()) {
					t.Fatalf("got non-zero %#v", borrowed.(*testConn).closes.Load())
				}
				reused, err := pool.get(t.Context())
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if reused != retained {
					t.Fatalf("got %p, want %p", reused, retained)
				}
				if err := pool.close(); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				synctest.Wait()
				if err := pool.put(reused); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if err := pool.put(borrowed); err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !testIsZero(pool.stats().TotalConns) {
					t.Fatalf("got non-zero %#v", pool.stats().TotalConns)
				}
			})
		})
	}
}

type poolGetResult struct {
	cn  memcachedConn
	err error
}

func requirePoolClosed(t *testing.T, pool *connPool) {
	t.Helper()
	cn, err := pool.get(t.Context())
	if err == nil || !strings.Contains(err.Error(), "connection pool is closed") {
		t.Fatalf("error %v does not contain %v", err, "connection pool is closed")
	}
	if cn != nil {
		t.Fatalf("got %#v, want nil", cn)
	}
}

func awaitPoolGet(t *testing.T, result <-chan poolGetResult) poolGetResult {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-time.After(time.Second):
		t.Fatal("pool get did not finish")
		return poolGetResult{}
	}
}
