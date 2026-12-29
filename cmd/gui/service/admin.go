package service

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Command struct {
	Name, Default string
	pattern       string
	Writes        bool
}

// Management operations use an isolated socket: streaming replies have no
// place on a pooled request/response connection.
var Commands = []Command{
	{"stats", "", "", false},
	{"stats settings", "", "", false}, {"stats items", "", "", false}, {"stats slabs", "", "", false}, {"stats sizes", "", "", false}, {"stats conns", "", "", false},
	{"lru_crawler metadump", "all", "all|hash|[0-9]+(,[0-9]+)*", false},
	{"lru_crawler mgdump", "all", "all|hash|[0-9]+(,[0-9]+)*", false},
	{"watch", "evictions", "(fetchers|mutations|evictions|connevents|deletions|proxyreqs|proxyevents)( (fetchers|mutations|evictions|connevents|deletions|proxyreqs|proxyevents))*", false},
	{"slabs reassign", "", "-?[0-9]+ [0-9]+", true}, {"slabs automove", "", "[012]", true},
	{"lru tune", "", "[0-9]+ [0-9]+ [0-9.]+ [0-9.]+", true}, {"lru mode", "", "flat|segmented", true}, {"lru temp_ttl", "", "[0-9]+", true},
	{"lru_crawler", "", "enable|disable|sleep [0-9]+|tocrawl [0-9]+|crawl (all|[0-9]+(,[0-9]+)*)", true},
	{"cache_memlimit", "", "[0-9]+", true}, {"verbosity", "", "[0-9]+", true},
	{"flush_all", "", "[0-9]*", true}, {"shutdown", "", "(graceful)?", true},
}

func CommandFor(name, args string) (Command, error) {
	for _, cmd := range Commands {
		if cmd.Name == name {
			if ok, _ := regexp.MatchString("^("+cmd.pattern+")$", args); ok {
				if name == "flush_all" && args != "" {
					delay, err := strconv.ParseUint(args, 10, 32)
					if err != nil || delay > 30*86400 {
						return Command{}, errors.New("flush delay must be 0–2592000 seconds")
					}
				}
				return cmd, nil
			}
			return Command{}, fmt.Errorf("invalid arguments for %s", name)
		}
	}
	return Command{}, errors.New("unknown admin operation")
}

func (s *Session) Admin(ctx context.Context, targets []Member, all bool, name, args string, emit func(string)) error {
	cmd, err := CommandFor(name, args)
	if err != nil {
		return err
	}
	if cmd.Writes && s.Profile.ReadOnly {
		return ErrReadOnly
	}
	if len(targets) == 0 {
		return errors.New("select a target")
	}
	if all && name != "flush_all" || !all && len(targets) != 1 {
		return errors.New("only flush_all supports a cluster target")
	}
	var errs []error
	for i, m := range targets {
		err := ctx.Err()
		members := s.Members()
		if err == nil && (!slices.Contains(members, m) || all && !slices.Equal(targets, members)) {
			err = ErrRouteChanged
		}
		if err != nil {
			for _, left := range targets[i:] {
				emit(left.Address + "   NOT SENT")
			}
			return errors.Join(append(errs, err)...)
		}
		err = s.runAdminCommand(ctx, m.Address, cmd, args, emit)
		if err != nil {
			status := "ERROR"
			if cmd.Writes && Unconfirmed(err) {
				status = "UNKNOWN"
			}
			emit(m.Address + "   " + status + "   " + err.Error())
			errs = append(errs, err)
		} else if cmd.Writes {
			emit(m.Address + "   OK")
		}
	}
	return errors.Join(errs...)
}

func (s *Session) runAdminCommand(ctx context.Context, target string, cmd Command, args string, emit func(string)) error {
	if cmd.Name != "flush_all" || args != "" {
		return s.lines(ctx, target, cmd, args, emit)
	}
	c, err := s.node(ctx, target)
	if err != nil {
		return err
	}
	return c.FlushAll(ctx)
}

func (s *Session) lines(ctx context.Context, target string, cmd Command, args string, emit func(string)) error {
	network, addr, ok := strings.Cut(target, "://")
	if !ok || s.Profile.UDP {
		return errors.New("requires TCP or Unix socket")
	}
	if s.Profile.Auth == "SASL" {
		return errors.New("administrative streams require text protocol")
	}
	conn, err := s.Profile.dial(ctx, network, addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err = fmt.Fprint(conn, strings.TrimSpace(cmd.Name+" "+args)+"\r\n"); err != nil {
		return err
	}
	scan := bufio.NewScanner(conn)
	scan.Buffer(make([]byte, 4096), 1<<20)
	for n := 0; ; n++ {
		if n == 0 || cmd.Name != "watch" {
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		} else {
			_ = conn.SetReadDeadline(time.Time{})
		}
		if !scan.Scan() {
			break
		}
		line := scan.Text()
		if line == "END" || cmd.Name == "lru_crawler mgdump" && line == "EN" {
			return nil
		}
		if line == "ERROR" || strings.HasPrefix(line, "ERROR ") || strings.HasPrefix(line, "CLIENT_ERROR") || strings.HasPrefix(line, "SERVER_ERROR") || strings.HasPrefix(line, "BUSY") || strings.HasPrefix(line, "BADCLASS") {
			return errors.New(line)
		}
		if cmd.Writes {
			if line != "OK" && line != "STORED" {
				return errors.New(line)
			}
			return nil
		}
		emit(line)
		if n >= 9999 && cmd.Name != "watch" {
			return errors.New("limit reached (10,000 lines)")
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err = scan.Err(); err != nil {
		return err
	}
	return fmt.Errorf("connection closed without confirmation: %w", io.ErrUnexpectedEOF)
}

// Unconfirmed classifies transport failures conservatively. A lost reply
// must not trigger an automatic retry of a mutation.
func Unconfirmed(err error) bool {
	var networkError net.Error
	return errors.As(err, &networkError) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
