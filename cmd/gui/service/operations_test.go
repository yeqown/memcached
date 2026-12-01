package service

import (
	"context"
	"testing"

	memcached "github.com/yeqown/memcached"
)

// Unimplemented methods fail through the nil embedded Client.
type fakeMemcachedClient struct {
	memcached.Client
	metaGetCalled bool
	metaGetKey    string
}

func (f *fakeMemcachedClient) MetaGet(ctx context.Context, key []byte, options ...memcached.MetaGetOption) (*memcached.MetaItem, error) {
	f.metaGetCalled = true
	f.metaGetKey = string(key)
	return &memcached.MetaItem{
		Key:   key,
		Value: []byte(`{"name":"meta-value"}`),
	}, nil
}

var _ memcached.Client = (*fakeMemcachedClient)(nil)

func TestOperationServiceNormalizeMemcachedKey(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		expected  string
		expectErr string
	}{
		{name: "trim spaces", input: "  sample-key  ", expected: "sample-key"},
		{name: "empty", input: "   ", expectErr: "key cannot be empty"},
		{name: "contains spaces", input: "l: conf:game:101", expectErr: "key cannot contain whitespace"},
		{name: "contains tab", input: "foo\tbar", expectErr: "key cannot contain whitespace"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeMemcachedKey(tt.input)
			if tt.expectErr != "" {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if err.Error() != tt.expectErr {
					t.Fatalf("got error %q, want %q", err.Error(), tt.expectErr)
				}
				if got != "" {
					t.Fatalf("got %q, want empty", got)
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.expected {
				t.Fatalf("got %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestOperationServiceGetTrimsKeyBeforeMetaGet(t *testing.T) {
	fakeClient := &fakeMemcachedClient{}
	conn := &ConnectionService{client: fakeClient}
	svc := NewOperationService(conn)

	result := svc.Get("  sample-key  ")
	if !result.Success {
		t.Fatalf("got success=%v, want true", result.Success)
	}
	if fakeClient.metaGetKey != "sample-key" {
		t.Fatalf("got key %q, want %q", fakeClient.metaGetKey, "sample-key")
	}
}

func TestOperationServiceGetRejectsWhitespaceKey(t *testing.T) {
	fakeClient := &fakeMemcachedClient{}
	conn := &ConnectionService{client: fakeClient}
	svc := NewOperationService(conn)

	result := svc.Get("l: conf:game:101")
	if result.Success {
		t.Fatalf("got success=%v, want false", result.Success)
	}
	if result.Error != "key cannot contain whitespace" {
		t.Fatalf("got error %q, want %q", result.Error, "key cannot contain whitespace")
	}
	if fakeClient.metaGetCalled {
		t.Fatal("MetaGet should not have been called")
	}
}
