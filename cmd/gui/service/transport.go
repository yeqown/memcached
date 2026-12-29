package service

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	mc "github.com/yeqown/memcached"
)

// dial is shared by node pools and the dedicated admin streams. Discovery
// has a separate transport, so reject profiles that would bypass TLS.
func (p Profile) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: time.Duration(p.Dial) * time.Second}
	dial := d.DialContext
	if p.TLS {
		if !strings.HasPrefix(network, "tcp") {
			return nil, errors.New("TLS requires TCP")
		}
		dial = (&tls.Dialer{NetDialer: d, Config: &tls.Config{MinVersion: tls.VersionTLS12}}).DialContext
	}
	c, err := dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	if p.Auth != "Text" {
		return c, nil
	}
	// A -Y login looks like a cache write on an ordinary server. Check
	// the same socket first so a mistaken profile cannot store credentials.
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer stop()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	reader := bufio.NewReader(c)
	if _, err = fmt.Fprint(c, "version\r\n"); err == nil {
		var challenge string
		challenge, err = reader.ReadString('\n')
		if err == nil && challenge != "CLIENT_ERROR unauthenticated\r\n" {
			err = errors.New("server did not request text authentication (-Y)")
		}
	}
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	token := p.User + " " + p.Password
	if _, err = fmt.Fprintf(c, "set auth 0 0 %d\r\n%s\r\n", len(token), token); err == nil {
		var reply string
		reply, err = reader.ReadString('\n')
		if err == nil && reply != "STORED\r\n" {
			err = mc.ErrAuthenticationFailed
		}
	}
	if err == nil {
		err = c.SetDeadline(time.Time{})
	}
	if err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}
