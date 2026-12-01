package picker

import (
	"errors"
	"testing"

	"github.com/yeqown/memcached/resolver"
)

func TestBuiltInPickersEmptyAndSingleNode(t *testing.T) {
	for name, p := range map[string]Picker{
		"crc32":      NewCRC32HashPicker(),
		"murmur3":    NewMurmur3HashPicker(42),
		"rendezvous": NewRendezvousHashPicker(42),
	} {
		t.Run(name, func(t *testing.T) {
			addr, err := p.Pick(nil, []byte("get"), []byte("key"))
			if !errors.Is(err, resolver.ErrInvalidAddress) {
				t.Fatalf("got error %v, want %v", err, resolver.ErrInvalidAddress)
			}
			if addr != nil {
				t.Fatalf("got addr %v, want nil", addr)
			}
			only := resolver.NewAddr("tcp", "cache.example:11211")
			addr, err = p.Pick([]*resolver.Addr{only}, []byte("get"), []byte("key"))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if addr != only {
				t.Fatalf("got addr %p, want %p", addr, only)
			}
		})
	}
}
