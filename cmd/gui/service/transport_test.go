package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mc "github.com/yeqown/memcached"
)

func TestProfileTransport(t *testing.T) {
	p := DefaultProfile()
	p.TLS = true
	p.User, p.Password, p.Auth = "desktop", "session-only-example", "Text"
	_, err := p.options()
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, (Config{Profiles: []Profile{p}}).Save(dir))
	b, err := os.ReadFile(filepath.Join(dir, "desktop.json"))
	require.NoError(t, err)
	require.NotContains(t, string(b), p.Password)
	require.NotContains(t, string(b), "Password")
	p.Discovery = true
	_, err = p.options()
	require.Error(t, err)
	p.Discovery = false
	p.UDP = true
	_, err = p.options()
	require.Error(t, err)
	p.UDP = false
	_, err = p.dial(t.Context(), "unix", "unused")
	require.ErrorContains(t, err, "TLS requires TCP")
	p.Password = ""
	_, err = p.options()
	require.Error(t, err)
}

// Destructive checks only ever target a daemon started by this test on a
// private Unix socket. Never use MEMCACHED_TEST_ADDR for them.
func TestDisposableServer(t *testing.T) {
	path := os.Getenv("MEMCACHED_TEST_BINARY")
	if path == "" {
		t.Skip("set MEMCACHED_TEST_BINARY to a local Memcached executable")
	}
	dir := t.TempDir()
	socket := filepath.Join(dir, "m")
	login := filepath.Join(dir, "auth")
	require.NoError(t, os.WriteFile(login, []byte("desktop:test-only\n"), 0600))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "-s", socket, "-Y", login, "-B", "ascii")
	cmd.Stderr = os.Stderr
	require.NoError(t, cmd.Start())
	defer func() { cancel(); _ = cmd.Wait() }()
	require.Eventually(t, func() bool { _, err := os.Stat(socket); return err == nil }, 3*time.Second, 10*time.Millisecond)
	p := DefaultProfile()
	p.Name, p.Target = "private", "unix://"+socket
	p.User, p.Password, p.Auth = "desktop", "test-only", "Text"
	s, err := Open(ctx, p)
	require.NoError(t, err)
	defer s.Close()
	var messages []string
	emit := func(line string) { messages = append(messages, line) }
	require.NoError(t, s.Admin(ctx, s.Members(), false, "stats settings", "", emit))
	require.NotEmpty(t, messages)
	r := s.Execute(ctx, Request{Key: "temporary", Op: "set", Value: []byte("test")})
	require.NoError(t, r.Err)
	messages = nil
	require.NoError(t, s.Admin(ctx, s.Members(), false, "lru_crawler mgdump", "all", emit))
	require.Equal(t, []string{"mg temporary"}, messages)
	wrong := []Member{{Address: "unix://missing"}}
	require.ErrorIs(t, s.Admin(ctx, wrong, true, "flush_all", "", emit), ErrRouteChanged)
	require.NoError(t, s.Execute(ctx, Request{Key: "temporary", Op: "get"}).Err)
	require.NoError(t, s.Admin(ctx, s.Members(), true, "flush_all", "", emit))
	require.ErrorIs(t, s.Execute(ctx, Request{Key: "temporary", Op: "get"}).Err, mc.ErrNotFound)
}
