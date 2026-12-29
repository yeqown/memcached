package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	mc "github.com/yeqown/memcached"
)

func TestKeyAndExpiry(t *testing.T) {
	for _, s := range []string{"", " leading", "tail ", "a b", "a\tb", "a\rb", "a\x00", strings.Repeat("中", 84)} {
		require.Error(t, CheckKey(s))
	}
	require.NoError(t, CheckKey(strings.Repeat("A", 250)))
	now := time.Unix(1770000000, 0)
	for in, want := range map[string]int64{"0": 0, "2h30m": 9000, "2592000": 2592000, "2592001": now.Unix() + 2592001, now.Add(time.Hour).Format(time.RFC3339): now.Unix() + 3600} {
		got, err := Expiry(in, now)
		require.NoError(t, err)
		require.Equal(t, time.Duration(want)*time.Second, got)
	}
	for _, in := range []string{"-1", "123ms", "2.5", "not a time", now.Format(time.RFC3339)} {
		_, err := Expiry(in, now)
		require.Error(t, err)
	}
}
func TestV2Migration(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "contexts.json")
	b := []byte(`[{"id":"a","name":"legacy","servers":[{"host":"::1","port":11211},{"host":"/cache","port":11212}]}]`)
	require.NoError(t, os.WriteFile(old, b, 0600))
	c, err := Load(dir)
	require.NoError(t, err)
	require.Equal(t, "[::1]:11211,cache:11212", c.Profiles[0].Target)
	require.Equal(t, "a", c.Profiles[0].ID)
	require.NoError(t, c.Save(dir))
	again, err := Load(dir)
	require.NoError(t, err)
	require.Equal(t, c, again)
	actual, err := os.ReadFile(old)
	require.NoError(t, err)
	require.Equal(t, b, actual)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "desktop.json"), []byte("{"), 0600))
	_, err = Load(dir)
	require.Error(t, err)
}

func TestWriteGuard(t *testing.T) {
	s := &Session{Profile: Profile{ReadOnly: true}}
	for _, op := range []string{"add", "cas", "touch", "append", "prepend", "replace", "set", "incr", "decr", "delete", "gat", "gats", "ms", "md", "ma", "mg"} {
		require.ErrorIs(t, s.Execute(t.Context(), Request{Op: op, Key: "key", Meta: "t T1"}).Err, ErrReadOnly)
	}
	require.ErrorIs(t, s.Admin(t.Context(), nil, true, "flush_all", "", nil), ErrReadOnly)
	for _, x := range []string{"1\r\nflush_all", "-1", "1 extra"} {
		_, err := CommandFor("verbosity", x)
		require.Error(t, err)
	}
	_, err := CommandFor("watch", "fetchers mutations")
	require.NoError(t, err)
}

func TestDesktopIntegration(t *testing.T) {
	addr := os.Getenv("MEMCACHED_TEST_ADDR")
	if addr == "" {
		t.Skip("set MEMCACHED_TEST_ADDR to a dedicated instance")
	}
	p := DefaultProfile()
	p.Target = addr
	p.Name = "integration"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	s, err := Open(ctx, p)
	require.NoError(t, err)
	defer s.Close()
	login := p
	login.User, login.Password, login.Auth = "example", "test-only", "Text"
	_, err = Open(ctx, login)
	require.ErrorContains(t, err, "did not request text authentication")
	k := "desktop-" + uuid.NewString()
	run := func(q Request) Result {
		q.Key = k
		r := s.Execute(ctx, q)
		require.NoError(t, r.Err, q.Op)
		return r
	}
	defer s.Execute(ctx, Request{Op: "delete", Key: k})
	data := []byte("a\r\nEND\r\n\x00\xff\n")
	run(Request{Op: "add", TTL: "60", Flags: 42, Value: data})
	r := run(Request{Op: "inspect"})
	require.Equal(t, data, r.Item.Value)
	require.Equal(t, uint32(42), r.Item.Flags)
	require.NotZero(t, r.Item.CAS)
	run(Request{Op: "mn"})
	require.Equal(t, data, run(Request{Op: "gets"}).Item.Value)
	require.ErrorIs(t, s.Execute(ctx, Request{Key: k, Op: "cas", OriginalNode: "other", CAS: r.Item.CAS, TTL: "90"}).Err, ErrRouteChanged)
	cas := Request{Key: k, Op: "cas", OriginalNode: r.Node, CAS: r.Item.CAS, TTL: r.Expiration(), Value: []byte("2")}
	run(cas)
	require.ErrorIs(t, s.Execute(ctx, cas).Err, mc.ErrExists)
	run(Request{Op: "touch", TTL: "180"})
	run(Request{Op: "gat", TTL: "90"})
	run(Request{Op: "gats", TTL: "90"})
	require.Equal(t, "3", run(Request{Op: "incr", Delta: 1}).Message)
	require.Equal(t, "1", run(Request{Op: "decr", Delta: 2}).Message)
	run(Request{Op: "append", Value: []byte("2")})
	run(Request{Op: "prepend", Value: []byte("0")})
	require.Equal(t, "012", string(run(Request{Op: "get"}).Item.Value))
	run(Request{Op: "replace", Value: []byte("4")})
	run(Request{Op: "set", Value: []byte{}})
	require.Empty(t, run(Request{Op: "inspect"}).Item.Value)
	run(Request{Op: "ms", Value: []byte("5"), Meta: "c T60"})
	run(Request{Op: "mg", Meta: "c f t v h l s"})
	run(Request{Op: "ma", Meta: "MI D3 v"})
	run(Request{Op: "me"})
	require.Equal(t, "8", string(run(Request{Op: "get"}).Item.Value))
	run(Request{Op: "md", Meta: "I T60"})
	stale := run(Request{Op: "mg", Meta: "c v"})
	require.True(t, stale.Item.Stale)
	require.True(t, stale.Item.Won)
	require.True(t, run(Request{Op: "mg", Meta: "c v"}).Item.AlreadyWon)
	run(Request{Op: "md"})
	require.ErrorIs(t, s.Execute(ctx, Request{Key: k, Op: "inspect"}).Err, mc.ErrNotFound)
	run(Request{Op: "version"})
	for _, sample := range s.Sample(ctx) {
		require.NoError(t, sample.Err)
		require.NotEmpty(t, sample.Stats.Version)
	}
	var raw []string
	require.NoError(t, s.Admin(ctx, s.Members()[:1], false, "stats settings", "", func(v string) { raw = append(raw, v) }))
	require.NotEmpty(t, raw)
	var keys []string
	routed := map[string]bool{}
	defer func() {
		for _, key := range keys {
			_ = s.Execute(ctx, Request{Op: "delete", Key: key})
		}
	}()
	for i := 0; i < 32; i++ {
		key := fmt.Sprintf("%s-%d", k, i)
		saved := s.Execute(ctx, Request{Op: "set", Key: key, TTL: "60", Value: []byte(key)})
		require.NoError(t, saved.Err)
		routed[saved.Node] = true
		keys = append(keys, key)
	}
	if strings.Contains(addr, ",") {
		require.Greater(t, len(routed), 1)
	}
	plan, err := s.PlanBatch([]string{keys[0], keys[0], keys[1]}, "gats", "30")
	require.NoError(t, err)
	require.Len(t, plan, 2)
	require.NotEmpty(t, plan[0].OriginalNode)
	for _, v := range s.Batch(ctx, plan) {
		require.NoError(t, v.Err)
	}
	plan, err = s.PlanBatch(append(keys, k), "gets", "")
	require.NoError(t, err)
	for i, v := range s.Batch(ctx, plan) {
		if i == len(keys) {
			require.True(t, errors.Is(v.Err, mc.ErrNotFound))
			continue
		}
		require.NoError(t, v.Err)
		require.Equal(t, keys[i], string(v.Item.Value))
	}
}
