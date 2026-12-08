package memcached

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yeqown/memcached/picker"
	"github.com/yeqown/memcached/resolver"
)

func TestTopologyProbeExcludesAfterThreshold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		good := resolver.NewAddr("tcp", "good:11211")
		bad := resolver.NewAddr("tcp", "bad:11211")
		c := newTestClient(t, []*resolver.Addr{good, bad},
			WithHealthProbe(20*time.Millisecond, 1),
			WithPicker(&stickyPicker{prefer: bad}),
		)
		setPoolDials(c, map[resolver.Addr]func(context.Context) (memcachedConn, error){
			*good: func(context.Context) (memcachedConn, error) {
				return newTestConn([]byte("VERSION good\r\n")), nil
			},
			*bad: func(context.Context) (memcachedConn, error) {
				return nil, io.ErrClosedPipe
			},
		})

		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if len(c.DeadServers()) > 0 && len(c.LiveServers()) == 1 {
				require.Equal(t, good.Address, c.LiveServers()[0].Address)
				version, err := c.Version(t.Context())
				require.NoError(t, err)
				require.Equal(t, "good", version)
				return
			}
			time.Sleep(20 * time.Millisecond)
			synctest.Wait()
		}
		t.Fatalf("dead=%v live=%v", c.DeadServers(), c.LiveServers())
	})
}

func TestClientCloseClearsClusterStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		good := resolver.NewAddr("tcp", "good:11211")
		bad := resolver.NewAddr("tcp", "bad:11211")
		const interval = 20 * time.Millisecond
		c := newTestClient(t, []*resolver.Addr{good, bad}, WithHealthProbe(interval, 1))
		setPoolDials(c, map[resolver.Addr]func(context.Context) (memcachedConn, error){
			*good: func(context.Context) (memcachedConn, error) {
				return newTestConn([]byte("VERSION good\r\n")), nil
			},
			*bad: func(context.Context) (memcachedConn, error) {
				return nil, io.ErrClosedPipe
			},
		})

		synctest.Wait()
		time.Sleep(interval)
		synctest.Wait()
		require.Equal(t, []resolver.Addr{*good}, c.LiveServers())
		require.Equal(t, []resolver.Addr{*bad}, c.DeadServers())

		require.NoError(t, c.Close())
		require.Empty(t, c.LiveServers())
		require.Empty(t, c.DeadServers())
	})
}

func TestTopologyProbeRestoresAfterSuccess(t *testing.T) {
	addr := resolver.NewAddr("tcp", "a:11211")
	top := newTestTopology(t, []*resolver.Addr{addr})
	top.probeInterval = time.Second
	top.probeFailureThreshold = 2

	n := top.nodes[*addr]
	require.NotNil(t, n)
	top.recordProbeResult(n, io.ErrUnexpectedEOF)
	require.True(t, n.eligible)
	require.Empty(t, top.deadServers())

	top.recordProbeResult(n, io.ErrUnexpectedEOF)
	require.False(t, n.eligible)
	require.Equal(t, []resolver.Addr{*addr}, top.deadServers())
	require.Empty(t, top.liveServers())

	_, err := top.pickNode(picker.NewCRC32HashPicker(), nil, nil)
	require.ErrorIs(t, err, ErrNoEligibleNodes)

	top.recordProbeResult(n, nil)
	require.True(t, n.eligible)
	require.Equal(t, []resolver.Addr{*addr}, top.liveServers())
	require.Empty(t, top.deadServers())
}

func TestTopologyProbeAllDeadReturnsErrNoEligibleNodes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := resolver.NewAddr("tcp", "a:11211")
		b := resolver.NewAddr("tcp", "b:11211")
		c := newTestClient(t, []*resolver.Addr{a, b},
			WithHealthProbe(20*time.Millisecond, 1),
		)
		setPoolDials(c, map[resolver.Addr]func(context.Context) (memcachedConn, error){
			*a: func(context.Context) (memcachedConn, error) {
				return nil, io.ErrClosedPipe
			},
			*b: func(context.Context) (memcachedConn, error) {
				return nil, io.ErrClosedPipe
			},
		})

		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if len(c.DeadServers()) == 2 {
				_, err := c.Version(t.Context())
				require.ErrorIs(t, err, ErrNoEligibleNodes)
				require.Empty(t, c.LiveServers())
				// Probe loop keeps membership; allNodes still sees both.
				nodes, err := c.topology.allNodes()
				require.NoError(t, err)
				require.Len(t, nodes, 2)
				return
			}
			time.Sleep(20 * time.Millisecond)
			synctest.Wait()
		}
		t.Fatalf("dead=%v live=%v", c.DeadServers(), c.LiveServers())
	})
}

func TestTopologyProbeClearsHealthOnRemoval(t *testing.T) {
	a := resolver.NewAddr("tcp", "a:11211")
	b := resolver.NewAddr("tcp", "b:11211")
	top := newTestTopology(t, []*resolver.Addr{a, b})
	top.probeInterval = time.Second
	top.probeFailureThreshold = 1

	n := top.nodes[*a]
	top.recordProbeResult(n, io.ErrUnexpectedEOF)
	require.Equal(t, []resolver.Addr{*a}, top.deadServers())

	require.NoError(t, applyTopology(top, []*resolver.Addr{b}))
	require.Empty(t, top.deadServers())
	require.Equal(t, []resolver.Addr{*b}, top.liveServers())
	require.NotContains(t, topologyView(top).nodes, *a)
}

func TestTopologyWithoutProbeUsesFullMembership(t *testing.T) {
	a := resolver.NewAddr("tcp", "a:11211")
	b := resolver.NewAddr("tcp", "b:11211")
	top := newTestTopology(t, []*resolver.Addr{a, b})
	require.False(t, top.probingEnabled())
	require.Equal(t, []resolver.Addr{*a, *b}, top.liveServers())
	require.Empty(t, top.deadServers())

	n := top.nodes[*a]
	top.recordProbeResult(n, io.ErrUnexpectedEOF)
	// recordProbeResult still marks the node, but pickNode ignores eligibility
	// when probing is disabled.
	n.eligible = false
	n.probeFailures = 99
	top.rebuildEligibleLocked()
	picked, err := top.pickNode(picker.NewCRC32HashPicker(), nil, []byte("key"))
	require.NoError(t, err)
	require.NotNil(t, picked)
	require.Equal(t, []resolver.Addr{*a, *b}, top.liveServers())
}

func TestWithProductionDefaults(t *testing.T) {
	opts := newClientOptions()
	WithProductionDefaults()(opts)
	require.Equal(t, productionMaxLifetime, opts.maxLifetime)
	require.Equal(t, productionMaxIdleTimeout, opts.maxIdleTimeout)
	require.Equal(t, productionHealthProbeInterval, opts.healthProbeInterval)
	require.Equal(t, productionHealthProbeFailures, opts.healthProbeFailures)
}

func TestWithHealthProbeDisablesOnNonPositiveInterval(t *testing.T) {
	opts := newClientOptions()
	WithHealthProbe(time.Second, 3)(opts)
	require.Equal(t, time.Second, opts.healthProbeInterval)
	require.Equal(t, 3, opts.healthProbeFailures)
	WithHealthProbe(0, 3)(opts)
	require.Equal(t, time.Duration(0), opts.healthProbeInterval)
	require.Equal(t, 0, opts.healthProbeFailures)
}

// stickyPicker always prefers one address when present in the candidate list.
type stickyPicker struct {
	prefer *resolver.Addr
}

func (p *stickyPicker) Pick(addrs []*resolver.Addr, _, _ []byte) (*resolver.Addr, error) {
	for _, a := range addrs {
		if a != nil && *a == *p.prefer {
			return a, nil
		}
	}
	if len(addrs) == 0 {
		return nil, ErrInvalidAddress
	}
	return addrs[0], nil
}
