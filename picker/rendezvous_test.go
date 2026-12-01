package picker

import (
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/yeqown/memcached/resolver"
)

func TestRendezvousPreservesKeyPlacement(t *testing.T) {
	addrs := []*resolver.Addr{
		resolver.NewAddr("tcp", "a:11211"),
		resolver.NewAddr("tcp", "b:11211"),
		resolver.NewAddr("tcp6", "[::1]:11211"),
	}
	for _, test := range []struct {
		seed uint64
		key  string
		want int
	}{
		{seed: 0, key: "", want: 2},
		{seed: 0, key: "key", want: 2},
		{seed: 0, key: "user:42", want: 2},
		{seed: 0, key: "中文", want: 1},
		{seed: 0, key: strings.Repeat("k", 300), want: 2},
		{seed: 0, key: strings.Repeat("k", 600), want: 1},
		{seed: 42, key: "", want: 0},
		{seed: 42, key: "key", want: 1},
		{seed: 42, key: "user:42", want: 1},
		{seed: 42, key: "中文", want: 2},
		{seed: 42, key: strings.Repeat("k", 300), want: 0},
		{seed: 42, key: strings.Repeat("k", 600), want: 0},
	} {
		t.Run(fmt.Sprintf("seed=%d/key=%s", test.seed, test.key), func(t *testing.T) {
			addr, err := NewRendezvousHashPicker(test.seed).Pick(addrs, nil, []byte(test.key))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if addr != addrs[test.want] {
				t.Fatalf("got addr %p, want %p", addr, addrs[test.want])
			}
		})
	}
}

func TestRendezvousCommonKeysDoNotAllocate(t *testing.T) {
	p := NewRendezvousHashPicker(42)
	addrs := []*resolver.Addr{resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp6", "[::1]:11211")}
	key := []byte("user:42")
	allocs := testing.AllocsPerRun(100, func() {
		if _, err := p.Pick(addrs, nil, key); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("routing common keys with the built-in hash must not allocate: got %v", allocs)
	}
}

func TestRendezvousCustomHashInput(t *testing.T) {
	var inputs [][]byte
	p := NewRendezvousHashPickerWithHash(func(input []byte) uint64 {
		inputs = append(inputs, input)
		return 0
	})
	addrs := []*resolver.Addr{resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp6", "[::1]:11211")}
	_, err := p.Pick(addrs, nil, []byte("key"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := [][]byte{[]byte("\x03tcp\x07a:11211key"), []byte("\x04tcp6\x0b[::1]:11211key")}
	if !reflect.DeepEqual(inputs, want) {
		t.Fatalf("got inputs %q, want %q", inputs, want)
	}
}

func TestRendezvousMembershipAndOrdering(t *testing.T) {
	p := NewRendezvousHashPicker(42)
	before := []*resolver.Addr{resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211"), resolver.NewAddr("tcp", "c:11211")}
	expanded := []*resolver.Addr{resolver.NewAddr("tcp", "d:11211"), resolver.NewAddr("tcp", "c:11211"), resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211")}
	removed := []*resolver.Addr{resolver.NewAddr("tcp", "c:11211"), resolver.NewAddr("tcp", "a:11211")}
	selected := make(map[resolver.Addr]struct{})
	for i := range 2000 {
		key := []byte(strconv.Itoa(i))
		a, err := p.Pick(before, nil, key)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		selected[*a] = struct{}{}
		b, err := p.Pick(expanded, nil, key)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if b.Address != "d:11211" && b.Address != a.Address {
			t.Fatalf("expansion moved unrelated key %d", i)
		}
		c, err := p.Pick(removed, nil, key)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if a.Address != "b:11211" {
			if a.Address != c.Address {
				t.Fatalf("removal moved unrelated key %d: got %q, want %q", i, c.Address, a.Address)
			}
		}
		shuffled, err := p.Pick([]*resolver.Addr{before[2], before[0], before[1]}, nil, key)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if shuffled.Address != a.Address {
			t.Fatalf("got address %q, want %q", shuffled.Address, a.Address)
		}
	}
	if len(selected) != len(before) {
		t.Fatalf("sampled keys must reach every node: got %d, want %d", len(selected), len(before))
	}
}

func TestRendezvousTieByIdentity(t *testing.T) {
	p := NewRendezvousHashPickerWithHash(func([]byte) uint64 { return 0 })
	a, b := resolver.NewAddr("tcp", "a:11211"), resolver.NewAddr("tcp", "b:11211")
	c := resolver.NewAddr("tcp4", "a:11211")
	for _, test := range []struct {
		name  string
		nodes []*resolver.Addr
		want  *resolver.Addr
	}{
		{name: "address", nodes: []*resolver.Addr{b, a}, want: a},
		{name: "reversed addresses", nodes: []*resolver.Addr{a, b}, want: a},
		{name: "network before address", nodes: []*resolver.Addr{c, b}, want: b},
		{name: "reversed networks", nodes: []*resolver.Addr{b, c}, want: b},
	} {
		t.Run(test.name, func(t *testing.T) {
			addr, err := p.Pick(test.nodes, nil, []byte("key"))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if addr != test.want {
				t.Fatalf("got addr %p, want %p", addr, test.want)
			}
		})
	}
}

func TestRendezvousRejectsNilNode(t *testing.T) {
	p := NewRendezvousHashPicker(42)
	valid := resolver.NewAddr("tcp", "a:11211")
	for _, test := range []struct {
		name  string
		nodes []*resolver.Addr
	}{
		{name: "only node", nodes: []*resolver.Addr{nil}},
		{name: "after valid node", nodes: []*resolver.Addr{valid, nil}},
	} {
		t.Run(test.name, func(t *testing.T) {
			addr, err := p.Pick(test.nodes, nil, []byte("key"))
			if !errors.Is(err, resolver.ErrInvalidAddress) {
				t.Fatalf("got error %v, want %v", err, resolver.ErrInvalidAddress)
			}
			if addr != nil {
				t.Fatalf("got addr %v, want nil", addr)
			}
		})
	}
}

func BenchmarkRendezvousHashPicker(b *testing.B) {
	for _, size := range []int{3, 10, 50} {
		b.Run(fmt.Sprintf("nodes=%d", size), func(b *testing.B) {
			addrs := make([]*resolver.Addr, size)
			for i := range addrs {
				addrs[i] = resolver.NewAddr("tcp", fmt.Sprintf("10.0.0.%d:11211", i+1))
			}
			p := NewRendezvousHashPicker(1)
			key := []byte("review-key-0123456789")
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := p.Pick(addrs, nil, key); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
