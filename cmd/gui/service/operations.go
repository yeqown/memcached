package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"

	mc "github.com/yeqown/memcached"
)

var (
	ErrReadOnly     = errors.New("read-only connection")
	ErrRouteChanged = errors.New("routing changed, reload the key before writing")
	ErrExpired      = errors.New("original expiry reached")
)

func CheckKey(key string) error {
	if len(key) == 0 || len(key) > 250 {
		return errors.New("key must be 1–250 bytes")
	}
	for _, r := range key {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return errors.New("invalid whitespace or control character in key")
		}
	}
	return nil
}

// Expiry accepts seconds, Go durations or an absolute timestamp.
func Expiry(input string, now time.Time) (time.Duration, error) {
	input = strings.TrimSpace(input)
	if input == "" || input == "0" {
		return 0, nil
	}
	var secs int64
	if stamp, err := time.Parse(time.RFC3339, input); err == nil {
		if !stamp.After(now) {
			return 0, ErrExpired
		}
		secs = stamp.Unix()
	} else {
		n, err := strconv.ParseUint(input, 10, 32)
		if err != nil {
			d, e := time.ParseDuration(input)
			if e != nil || d < time.Second || d%time.Second != 0 {
				return 0, errors.New("invalid TTL: seconds, 2h30m or RFC3339")
			}
			n = uint64(d / time.Second)
		}
		secs = int64(n)
		if secs > 30*86400 {
			secs += now.Unix()
		}
	}
	if secs > math.MaxUint32 {
		return 0, errors.New("expiry out of range")
	}
	return time.Duration(secs) * time.Second, nil
}

type Request struct {
	Op, Key, Node, OriginalNode string
	Value                       []byte
	Flags                       uint32
	CAS, Delta                  uint64
	TTL                         string
	Meta                        string
}

func (q Request) Writes() bool {
	switch q.Op {
	case "inspect", "get", "gets", "me", "mn", "version":
		return false
	case "mg":
		for _, f := range strings.Fields(q.Meta) {
			if strings.ContainsAny(f[:1], "ENRT") {
				return true
			}
		}
		return false
	}
	return true
}

type Result struct {
	Key, Node, Op                       string
	At                                  time.Time
	Elapsed                             time.Duration
	Item                                *mc.MetaItem
	HasTTL, HasCAS, HasValue, HasAccess bool
	Message                             string
	Err                                 error
}

func (r Result) Expiration() string {
	if !r.HasTTL || r.Item == nil {
		return ""
	}
	if r.Item.TTL < 0 {
		return "0"
	}
	return r.At.Add(time.Duration(r.Item.TTL) * time.Second).Format(time.RFC3339)
}
func (s *Session) Execute(ctx context.Context, q Request) (r Result) {
	r = Result{Key: q.Key, Op: q.Op, Node: q.Node, At: time.Now()}
	defer func() { r.Elapsed = time.Since(r.At) }()
	if r.Err = ctx.Err(); r.Err != nil {
		return
	}
	if s.Profile.ReadOnly && q.Writes() {
		r.Err = ErrReadOnly
		return
	}
	if q.Op != "mn" && q.Op != "version" {
		if r.Err = CheckKey(q.Key); r.Err != nil {
			return
		}
	}
	if r.Node == "" {
		r.Node, r.Err = s.Route(q.Key)
		if r.Err != nil {
			return
		}
	}
	if q.OriginalNode != "" && r.Node != q.OriginalNode {
		r.Err = ErrRouteChanged
		return
	}
	c, err := s.node(ctx, r.Node)
	if err != nil {
		r.Err = err
		return
	}
	r.run(ctx, c, q)
	return
}

func (r *Result) run(ctx context.Context, c mc.Client, q Request) {
	key := q.Key
	exp, err := Expiry(q.TTL, time.Now())
	if err != nil {
		r.Err = err
		return
	}
	var items []*mc.Item
	var it *mc.Item
	switch q.Op {
	case "inspect":
		r.Item, r.Err = c.MetaGet(ctx, []byte(key), mc.MetaGetFlagReturnValue(), mc.MetaGetFlagReturnCAS(), mc.MetaGetFlagReturnSize(), mc.MetaGetFlagReturnClientFlags(), mc.MetaGetFlagReturnTTL(), mc.MetaGetFlagReturnLastAccessedTime(), mc.MetaGetFlagReturnHitBefore())
		r.HasTTL, r.HasAccess, r.HasCAS, r.HasValue = true, true, true, true
		if !errors.Is(r.Err, mc.ErrNonexistentCommand) && !errors.Is(r.Err, mc.ErrNotSupported) {
			return
		}
		r.HasTTL, r.HasAccess = false, false
		r.Op = "gets"
		fallthrough
	case "gets":
		items, r.Err = c.Gets(ctx, key)
		r.HasCAS = true
	case "get":
		it, r.Err = c.Get(ctx, key)
	case "gat":
		it, r.Err = c.GetAndTouch(ctx, exp, key)
	case "gats":
		items, r.Err = c.GetAndTouches(ctx, exp, key)
		r.HasCAS = true
	case "add":
		r.Err = c.Add(ctx, key, q.Value, q.Flags, exp)
	case "set":
		r.Err = c.Set(ctx, key, q.Value, q.Flags, exp)
	case "replace":
		r.Err = c.Replace(ctx, key, q.Value, q.Flags, exp)
	case "append":
		r.Err = c.Append(ctx, key, q.Value, 0, 0)
	case "prepend":
		r.Err = c.Prepend(ctx, key, q.Value, 0, 0)
	case "cas":
		if q.CAS == 0 {
			r.Err = errors.New("missing CAS token")
			return
		}
		if q.TTL == "" {
			r.Err = errors.New("explicit TTL required")
			return
		}
		r.Err = c.Cas(ctx, key, q.Value, q.Flags, exp, q.CAS)
	case "touch":
		r.Err = c.Touch(ctx, key, exp)
	case "delete":
		r.Err = c.Delete(ctx, key)
	case "incr", "decr":
		count := c.Incr
		if q.Op == "decr" {
			count = c.Decr
		}
		var n uint64
		n, r.Err = count(ctx, key, q.Delta)
		if r.Err == nil {
			r.Message = strconv.FormatUint(n, 10)
		}
	case "version":
		r.Message, r.Err = c.Version(ctx)
	case "mg", "ms", "md", "ma", "me", "mn":
		r.Item, r.Message, r.Err = meta(ctx, c, q)
	default:
		r.Err = fmt.Errorf("unknown operation %q", q.Op)
	}
	if len(items) > 0 {
		it = items[0]
	}
	if it != nil {
		r.HasValue = true
		r.Item = &mc.MetaItem{Key: []byte(key), Value: it.Value, Flags: it.Flags, CAS: it.CAS, Size: uint64(len(it.Value))}
	}
}

// PlanBatch resolves every key separately. In particular, the client's
// multi-key methods would otherwise route all keys by the first key.
func (s *Session) PlanBatch(keys []string, op, ttl string) ([]Request, error) {
	if op != "gets" && op != "get" && op != "gats" {
		return nil, errors.New("invalid batch operation")
	}
	if len(keys) == 0 || len(keys) > 10000 {
		return nil, errors.New("1 – 10000 keys")
	}
	if op == "gats" {
		if s.Profile.ReadOnly {
			return nil, ErrReadOnly
		}
		if strings.TrimSpace(ttl) == "" {
			return nil, errors.New("TTL required")
		}
		if _, err := Expiry(ttl, time.Now()); err != nil {
			return nil, err
		}
	} else {
		ttl = ""
	}
	requests := make([]Request, 0, len(keys))
	seen := map[string]bool{}
	for i, key := range keys {
		if err := CheckKey(key); err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		if op == "gats" && seen[key] {
			continue
		}
		seen[key] = true
		req := Request{Key: key, Op: op, TTL: ttl}
		if op == "gats" {
			target, err := s.Route(key)
			if err != nil {
				return nil, err
			}
			req.OriginalNode = target
		}
		requests = append(requests, req)
	}
	return requests, nil
}

func (s *Session) Batch(ctx context.Context, requests []Request) []Result {
	out := make([]Result, len(requests))
	for i, q := range requests {
		out[i] = Result{Key: q.Key, Node: q.OriginalNode, Op: q.Op, Err: context.Canceled}
	}
	parallel(ctx, len(requests), func(i int) {
		r := s.Execute(ctx, requests[i])
		// Keep the list bounded even for 10,000 one-megabyte items.
		if r.Item != nil && len(r.Item.Value) > 1024 {
			r.Item.Value = append([]byte(nil), r.Item.Value[:1024]...)
			r.HasValue = false
		}
		out[i] = r
	})
	return out
}
