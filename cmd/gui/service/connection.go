package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	mc "github.com/yeqown/memcached"
	"github.com/yeqown/memcached/codec"
	"github.com/yeqown/memcached/picker"
	"github.com/yeqown/memcached/resolver"
)

type Session struct {
	Profile Profile
	cluster mc.Client
	pick    picker.Picker
	mu      sync.Mutex
	closed  bool
	nodes   map[string]mc.Client
}

func (p Profile) transportOptions() ([]mc.ClientOption, error) {
	var opts []mc.ClientOption
	if p.Auth != "" && p.Auth != "None" {
		if p.Auth != "Text" && p.Auth != "SASL" {
			return nil, errors.New("unknown authentication method")
		}
		if p.User == "" || p.Password == "" || strings.ContainsAny(p.User+p.Password, "\r\n\x00") {
			return nil, errors.New("username and password required")
		}
		if p.Auth == "Text" && strings.ContainsAny(p.User+p.Password, " \t") {
			return nil, errors.New("text authentication cannot contain spaces")
		}
		if p.Auth == "SASL" {
			opts = append(opts, mc.WithSASL(p.User, p.Password))
		}
	}
	if p.TLS || p.Auth == "Text" || p.Auth == "SASL" {
		if p.UDP || p.Discovery {
			return nil, errors.New("TLS and authentication require static stream endpoints")
		}
		opts = append(opts, mc.WithDialContext(p.dial))
	}
	return opts, nil
}

func (p Profile) options() ([]mc.ClientOption, error) {
	opts, err := p.transportOptions()
	if err != nil {
		return nil, err
	}
	for _, v := range []int{p.Read, p.Dial, p.Write, p.Probe, p.Lifetime, p.Idle, p.Refresh, p.Failures, p.MaxConns, p.MaxIdle, p.Threshold} {
		if v < 0 || v > 1<<31-1 {
			return nil, errors.New("invalid connection limit or timeout")
		}
	}
	if p.MaxConns > 0 && p.MaxIdle > p.MaxConns {
		return nil, errors.New("max idle exceeds pool limit")
	}
	for _, v := range []struct {
		seconds int
		opt     func(time.Duration) mc.ClientOption
	}{
		{p.Read, mc.WithReadTimeout}, {p.Dial, mc.WithDialTimeout}, {p.Write, mc.WithWriteTimeout}, {p.Dial, mc.WithResolveTimeout},
		{p.Lifetime, mc.WithMaxLifetime}, {p.Idle, mc.WithMaxIdleTimeout},
	} {
		if v.seconds > 0 {
			opts = append(opts, v.opt(time.Duration(v.seconds)*time.Second))
		}
	}
	if p.MaxConns > 0 {
		opts = append(opts, mc.WithMaxConns(p.MaxConns))
	}
	if p.MaxIdle > 0 {
		opts = append(opts, mc.WithMaxIdleConns(p.MaxIdle))
	}
	if p.UDP {
		opts = append(opts, mc.WithUDPEnabled())
	}
	if p.Compression != "" && p.Compression != "none" {
		algo, ok := map[string]codec.Compression{"Zstd": codec.CompressionAlgorithmZstd, "Deflate": codec.CompressionAlgorithmDeflate, "Snappy": codec.CompressionAlgorithmSnappy, "LZ4": codec.CompressionAlgorithmLZ4}[p.Compression]
		if !ok {
			return nil, errors.New("unknown codec")
		}
		c, err := codec.NewCompressCodec(algo, p.Threshold, p.Level)
		if err != nil {
			return nil, err
		}
		opts = append(opts, mc.WithCodec(c))
	}
	return opts, nil
}

func Open(ctx context.Context, p Profile) (*Session, error) {
	if strings.TrimSpace(p.Name) == "" || strings.TrimSpace(p.Target) == "" {
		return nil, errors.New("connection name and address required")
	}
	for _, t := range strings.Split(p.Target, ",") {
		network, _, _ := strings.Cut(strings.TrimSpace(t), "://")
		if (network == "udp" || network == "udp4" || network == "udp6") != p.UDP {
			return nil, errors.New("UDP requires a separate udp:// profile")
		}
	}
	if p.UDP && p.Discovery {
		return nil, errors.New("discovery requires TCP")
	}
	opts, err := p.options()
	if err != nil {
		return nil, err
	}
	var pick picker.Picker
	switch p.Hash {
	case "Rendezvous":
		pick = picker.NewRendezvousHashPicker(p.Seed)
	case "Murmur3":
		pick = picker.NewMurmur3HashPicker(p.Seed)
	case "CRC32", "":
		pick = picker.NewCRC32HashPicker()
	default:
		return nil, errors.New("unknown routing policy")
	}
	opts = append(opts, mc.WithPicker(pick))
	if p.Discovery {
		opts = append(opts, mc.WithResolver(resolver.NewAutoDiscovery(time.Duration(p.Refresh)*time.Second)))
	}
	if p.Probe > 0 {
		opts = append(opts, mc.WithHealthProbe(time.Duration(p.Probe)*time.Second, max(1, p.Failures)))
	}
	c, err := mc.NewWithContext(ctx, p.Target, opts...)
	if err != nil {
		return nil, err
	}
	s := &Session{Profile: p, cluster: c, pick: pick, nodes: make(map[string]mc.Client)}
	// One reachable member is enough to inspect a degraded deployment.
	for _, node := range s.Members() {
		var client mc.Client
		if client, err = s.node(ctx, node.Address); err == nil {
			if _, err = client.Version(ctx); err == nil {
				return s, nil
			}
		}
		if ctx.Err() != nil {
			break
		}
	}
	s.Close()
	if err == nil {
		err = mc.ErrNoEligibleNodes
	}
	return nil, err
}

func (s *Session) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	for _, c := range s.nodes {
		_ = c.Close()
	}
	_ = s.cluster.Close()
}

type Member struct {
	Address  string
	Excluded bool
}

func address(a resolver.Addr) string { return a.Network + "://" + a.Address }
func (s *Session) Members() []Member {
	status := s.cluster.(mc.ClusterStatus)
	var members []Member
	for _, a := range status.LiveServers() {
		members = append(members, Member{address(a), false})
	}
	for _, a := range status.DeadServers() {
		m := Member{address(a), true}
		if !slices.Contains(members, Member{m.Address, false}) {
			members = append(members, m)
		}
	}
	return members
}

func (s *Session) Route(key string) (string, error) {
	live := s.cluster.(mc.ClusterStatus).LiveServers()
	if len(live) == 0 {
		return "", mc.ErrNoEligibleNodes
	}
	addrs := make([]*resolver.Addr, 0, len(live))
	for i := range live {
		addrs = append(addrs, &live[i])
	}
	a, err := s.pick.Pick(addrs, []byte("get"), []byte(key))
	if err != nil {
		return "", err
	}
	return address(*a), nil
}

// One client per selected endpoint keeps reads, statistics and CAS pinned
// to the same address. Discovery and health are owned by the cluster.
func (s *Session) node(ctx context.Context, target string) (mc.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, mc.ErrClientClosed
	}
	members := s.Members()
	present := func(addr string) bool {
		return slices.ContainsFunc(members, func(m Member) bool { return m.Address == addr })
	}
	for addr, c := range s.nodes {
		if !present(addr) {
			delete(s.nodes, addr)
			_ = c.Close()
		}
	}
	if !present(target) {
		return nil, fmt.Errorf("node left cluster: %s", target)
	}
	if c := s.nodes[target]; c != nil {
		return c, nil
	}
	opts, err := s.Profile.options()
	if err != nil {
		return nil, err
	}
	c, err := mc.NewWithContext(ctx, target, opts...)
	if err != nil {
		return nil, err
	}
	s.nodes[target] = c
	return c, nil
}

type Sample struct {
	Member
	At       time.Time
	Duration time.Duration
	Stats    *mc.Statistic
	Err      error
}

func (s *Session) Sample(ctx context.Context) []Sample {
	members := s.Members()
	out := make([]Sample, len(members))
	parallel(ctx, len(out), func(i int) {
		m := members[i]
		start := time.Now()
		c, err := s.node(ctx, m.Address)
		var st *mc.Statistic
		if err == nil {
			st, err = c.Stats(ctx)
		}
		out[i] = Sample{m, time.Now(), time.Since(start), st, err}
	})
	return out
}

func parallel(ctx context.Context, n int, run func(int)) {
	var wg sync.WaitGroup
	jobs := make(chan int)
	for range min(8, n) {
		wg.Go(func() {
			for i := range jobs {
				run(i)
			}
		})
	}
loop:
	for i := range n {
		select {
		case jobs <- i:
		case <-ctx.Done():
			break loop
		}
	}
	close(jobs)
	wg.Wait()
}
