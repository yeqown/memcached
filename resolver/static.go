package resolver

import (
	"context"
	"fmt"
	"strings"
	"time"
)

var _ Resolver = (*Static)(nil)

// Static parses comma-separated addresses without scheduling refreshes.
// Addresses may use TCP, UDP or Unix sockets; TCP is the default transport.
type Static struct{}

// NewStatic returns a resolver for TCP, UDP and Unix socket address lists.
func NewStatic() *Static { return &Static{} }

// Resolve validates address syntax and preserves address spelling.
// It performs no DNS lookups.
// It always returns a nil next resolve time, including on error.
func (r Static) Resolve(ctx context.Context, target string) (ResolveResult, *time.Time, error) {
	if err := ctx.Err(); err != nil {
		return ResolveResult{}, nil, err
	}
	if target == "" {
		return ResolveResult{}, nil, fmt.Errorf("empty address: %w", ErrInvalidAddress)
	}

	addrs := strings.Split(target, ",")
	result := make([]*Addr, 0, len(addrs))
	seen := make(map[Addr]struct{}, len(addrs))

	for _, address := range addrs {
		address = strings.TrimSpace(address)
		if address == "" {
			continue
		}

		network, resolvedAddr, err := resolveAddr(address)
		if err != nil {
			return ResolveResult{}, nil, err
		}

		addr := NewAddr(network, resolvedAddr)
		if _, duplicate := seen[*addr]; duplicate {
			return ResolveResult{}, nil, fmt.Errorf("duplicate node address: %w", ErrInvalidAddress)
		}
		seen[*addr] = struct{}{}
		result = append(result, addr)
	}

	if len(result) == 0 {
		return ResolveResult{}, nil, fmt.Errorf("no available address: %w", ErrInvalidAddress)
	}

	return ResolveResult{Addrs: result}, nil, nil
}

// Close releases no resources for a static resolver.
func (Static) Close() error { return nil }
