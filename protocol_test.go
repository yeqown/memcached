package memcached

import (
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	memcodec "github.com/yeqown/memcached/codec"
)

func Test_parseValueItems(t *testing.T) {
	tests := []struct {
		name           string
		lines          [][]byte
		withoutEndLine bool
		withCAS        bool
		want           []*Item
		wantErr        error
	}{
		{
			name: "multiple values",
			lines: [][]byte{
				[]byte("VALUE key 0 5\r\n"), []byte("value\r\n"),
				[]byte("VALUE key2 0 6\r\n"), []byte("value2\r\n"),
				[]byte("END\r\n"),
			},
			want: []*Item{
				{Key: "key", Value: []byte("value")},
				{Key: "key2", Value: []byte("value2")},
			},
		},
		{
			name: "flags and CAS",
			lines: [][]byte{
				[]byte("VALUE key 123 5 1\r\n"), []byte("value\r\n"),
				[]byte("VALUE key2 123 6 2\r\n"), []byte("value2\r\n"),
				[]byte("END\r\n"),
			},
			withCAS: true,
			want: []*Item{
				{Key: "key", Value: []byte("value"), Flags: 123, CAS: 1},
				{Key: "key2", Value: []byte("value2"), Flags: 123, CAS: 2},
			},
		},
		{
			name: "without end line",
			lines: [][]byte{
				[]byte("VALUE key 123 5 1\r\n"), []byte("value\r\n"),
				[]byte("VALUE key2 123 6 2\r\n"), []byte("value2\r\n"),
			},
			withoutEndLine: true,
			withCAS:        true,
			want: []*Item{
				{Key: "key", Value: []byte("value"), Flags: 123, CAS: 1},
				{Key: "key2", Value: []byte("value2"), Flags: 123, CAS: 2},
			},
		},
		{
			name:  "no values",
			lines: [][]byte{[]byte("END\r\n")},
			want:  []*Item{},
		},
		{
			name: "negative flags",
			lines: [][]byte{
				[]byte("VALUE key -1 5\r\n"), []byte("value\r\n"), []byte("END\r\n"),
			},
			wantErr: ErrMalformedResponse,
		},
		{
			name:           "missing data block",
			lines:          [][]byte{[]byte("VALUE key 0 5\r\n")},
			withoutEndLine: true,
			wantErr:        ErrMalformedResponse,
		},
		{
			name: "data length mismatch",
			lines: [][]byte{
				[]byte("VALUE key 0 4\r\n"), []byte("value\r\n"), []byte("END\r\n"),
			},
			wantErr: ErrMalformedResponse,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseValueItems(tt.lines, tt.withoutEndLine, tt.withCAS, memcodec.Noop)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("got error %v, want %v", err, tt.wantErr)
				}
				if got != nil {
					t.Errorf("got %#v, want nil", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

func Test_parseValueItemsCodec(t *testing.T) {
	src := []byte("hello hello hello hello hello hello")
	codec := mustCompressCodec(t, memcodec.CompressionAlgorithmDeflate, 1, 6)
	compressed, flags, err := codec.Encode([]byte("key"), src, 0x12)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	lines := [][]byte{
		fmt.Appendf(nil, "VALUE key %d %d\r\n", flags, len(compressed)),
		append(append([]byte(nil), compressed...), '\r', '\n'),
		[]byte("END\r\n"),
	}

	for _, tt := range []struct {
		name  string
		codec Codec
		value []byte
		flags uint32
	}{
		{name: "noop preserves wire value and flags", codec: memcodec.Noop, value: compressed, flags: flags},
		{name: "compression decodes value and application flags", codec: codec, value: src, flags: 0x12},
	} {
		t.Run(tt.name, func(t *testing.T) {
			items, err := parseValueItems(lines, false, false, tt.codec)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(items) != 1 {
				t.Fatalf("got len=%d, want %d", len(items), 1)
			}
			if !reflect.DeepEqual(items[0], &Item{Key: "key", Value: tt.value, Flags: tt.flags}) {
				t.Errorf("got %#v, want %#v", items[0], &Item{Key: "key", Value: tt.value, Flags: tt.flags})
			}
		})
	}
}

func Test_buildRetrievalCommands(t *testing.T) {
	for _, tt := range []struct {
		command string
		expiry  time.Duration
		wantRaw string
	}{
		{command: "get", wantRaw: "get key1 key2\r\n"},
		{command: "gets", wantRaw: "gets key1 key2\r\n"},
		{command: "gat", expiry: time.Second, wantRaw: "gat 1 key1 key2\r\n"},
		{command: "gats", expiry: time.Second, wantRaw: "gats 1 key1 key2\r\n"},
	} {
		t.Run(tt.command, func(t *testing.T) {
			var req *request
			var resp *response
			if tt.expiry > 0 {
				req, resp = buildGetAndTouchesCommand(tt.command, tt.expiry, "key1", "key2")
			} else {
				req, resp = buildGetsCommand(tt.command, "key1", "key2")
			}
			defer releaseReqAndResp(req, resp)

			if !reflect.DeepEqual(string(req.raw), tt.wantRaw) {
				t.Errorf("got %#v, want %#v", string(req.raw), tt.wantRaw)
			}
			if !reflect.DeepEqual(string(req.cmd), tt.command) {
				t.Errorf("got %#v, want %#v", string(req.cmd), tt.command)
			}
			if !reflect.DeepEqual(req.key, []byte("key1")) {
				t.Errorf("got %#v, want %#v", req.key, []byte("key1"))
			}
			if !reflect.DeepEqual(resp.endIndicator, endIndicatorSpecificEndLine) {
				t.Errorf("got %#v, want %#v", resp.endIndicator, endIndicatorSpecificEndLine)
			}
			if !reflect.DeepEqual(resp.specEndLine, []byte("END\r\n")) {
				t.Errorf("got %#v, want %#v", resp.specEndLine, []byte("END\r\n"))
			}
			if !testIsEmpty(resp.rawLines) {
				t.Errorf("got non-empty %#v", resp.rawLines)
			}
		})
	}
}

func Test_parseUintFromBytes(t *testing.T) {
	for _, tt := range []struct {
		raw     string
		want    uint64
		wantErr error
	}{
		{raw: "123", want: 123},
		{raw: "1234567890", want: 1234567890},
		{raw: ""},
		{raw: "abc", wantErr: ErrMalformedResponse},
		{raw: "1234567890abc", wantErr: ErrMalformedResponse},
		{raw: " ", wantErr: ErrMalformedResponse},
		{raw: "-123", wantErr: ErrMalformedResponse},
		{raw: "18446744073709551615", want: ^uint64(0)}, // MaxUint64
		{raw: "18446744073709551616", want: ^uint64(0)}, // MaxUint64+1 clamps
	} {
		t.Run(fmt.Sprintf("%q", tt.raw), func(t *testing.T) {
			got, err := parseUintFromBytes([]byte(tt.raw))
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("got error %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

func Test_parseUintFromBytesWidth32(t *testing.T) {
	for _, tt := range []struct {
		raw  string
		want uint64
	}{
		{raw: "4294967295", want: 4294967295}, // MaxUint32
		{raw: "4294967296", want: 4294967295}, // MaxUint32+1 clamps
		{raw: "123", want: 123},
	} {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := parseUintFromBytesWidth([]byte(tt.raw), 32)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

func Test_parseIntFromBytes(t *testing.T) {
	for _, tt := range []struct {
		raw     string
		want    int64
		wantErr error
	}{
		{raw: "7", want: 7},
		{raw: "+7", want: 7},
		{raw: "-1", want: -1},
		{raw: ""},
		{raw: "-", wantErr: ErrMalformedResponse},
		{raw: "+", wantErr: ErrMalformedResponse},
		{raw: "abc", wantErr: ErrMalformedResponse},
		{raw: "9223372036854775807", want: 1<<63 - 1}, // MaxInt64
		{raw: "9223372036854775808", want: 1<<63 - 1}, // MaxInt64+1 clamps
		{raw: "-9223372036854775808", want: -1 << 63}, // MinInt64
		{raw: "-9223372036854775809", want: -1 << 63}, // MinInt64-1 clamps
	} {
		t.Run(fmt.Sprintf("%q", tt.raw), func(t *testing.T) {
			got, err := parseIntFromBytes([]byte(tt.raw))
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("got error %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

func Test_parseValueLine(t *testing.T) {
	for _, tt := range []struct {
		name       string
		line       string
		withCAS    bool
		wantItem   Item
		wantLen    uint64
		wantErr    error
		errContext string
	}{
		{name: "without CAS", line: "VALUE mykey 123 456", wantItem: Item{Key: "mykey", Flags: 123}, wantLen: 456},
		{name: "with CAS", line: "VALUE mykey 123 456 789", withCAS: true, wantItem: Item{Key: "mykey", Flags: 123, CAS: 789}, wantLen: 456},
		{name: "invalid flags", line: "VALUE mykey abc 456", wantErr: ErrMalformedResponse, errContext: "invalid flags"},
		{name: "invalid data length", line: "VALUE mykey 123 abc ", wantErr: ErrMalformedResponse, errContext: "invalid data length"},
		{name: "invalid CAS", line: "VALUE mykey 123 456 abc", withCAS: true, wantErr: ErrMalformedResponse, errContext: "invalid CAS"},
		{name: "extra fields without CAS", line: "VALUE mykey 123 456 789 extra ", wantErr: ErrMalformedResponse, errContext: "invalid VALUE line"},
		{name: "extra fields with CAS", line: "VALUE mykey 123 456 789 extra more", withCAS: true, wantErr: ErrMalformedResponse, errContext: "invalid VALUE line"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			item := &Item{}
			gotLen, err := parseValueLine([]byte(tt.line), item, tt.withCAS)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("got error %v, want %v", err, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.errContext) {
					t.Errorf("%v does not contain %v", err.Error(), tt.errContext)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(gotLen, tt.wantLen) {
				t.Errorf("got %#v, want %#v", gotLen, tt.wantLen)
			}
			if !reflect.DeepEqual(*item, tt.wantItem) {
				t.Errorf("got %#v, want %#v", *item, tt.wantItem)
			}
		})
	}
}

func Test_parseStats(t *testing.T) {
	lines := [][]byte{
		[]byte("STAT version 1.5.12\r\n"),
		[]byte("STAT pid 12345\r\n"),
		[]byte("STAT uptime 123456\r\n"),
		[]byte("STAT time 1234567890\r\n"),
		[]byte("STAT pointer_size 64\r\n"),
		[]byte("STAT rusage_user 30440.595477\r\n"),
		[]byte("STAT rusage_system 41317.488860\r\n"),
		[]byte("STAT curr_connections 123\r\n"),
		[]byte("STAT total_connections 123456\r\n"),
		[]byte("STAT connection_structures 1234567890\r\n"),
		[]byte("STAT reserved_fds 1234567890\r\n"),
		[]byte("STAT accepting_conns 1\r\n"),
		[]byte("STAT hash_is_expanding 1\r\n"),
		[]byte("END\r\n"),
	}
	want := &Statistic{
		Version: "1.5.12", PID: 12345, Uptime: 123456, Time: 1234567890,
		PointerSize: 64, RusageUser: 30440.595477, RusageSystem: 41317.488860,
		CurrConnections: 123, TotalConnections: 123456, ConnectionStructures: 1234567890,
		ReservedFDs: 1234567890, AcceptingConns: true, HashIsExpanding: true,
	}
	got, err := parseStats(lines)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}

	_, err = parseStats(nil)
	if !errors.Is(err, ErrMalformedResponse) {
		t.Errorf("got error %v, want %v", err, ErrMalformedResponse)
	}
}

func Test_buildSimpleCommands(t *testing.T) {
	for _, tt := range []struct {
		name      string
		build     func() (*request, *response)
		wantRaw   string
		wantKey   string
		indicator responseEndIndicator
		endLine   string
	}{
		{
			name: "version", build: buildVersionCommand, wantRaw: "version\r\n",
			indicator: endIndicatorLimitedLines,
		},
		{
			name: "flush", build: func() (*request, *response) { return buildFlushAllCommand(false) },
			wantRaw: "flush_all\r\n", indicator: endIndicatorLimitedLines,
		},
		{
			name: "delete", build: func() (*request, *response) { return buildDeleteCommand("key", false) },
			wantRaw: "delete key\r\n", wantKey: "key", indicator: endIndicatorLimitedLines,
		},
		{
			name: "quiet delete", build: func() (*request, *response) { return buildDeleteCommand("key", true) },
			wantRaw: "delete key noreply\r\n", wantKey: "key", indicator: endIndicatorNoReply,
		},
		{
			name: "touch", build: func() (*request, *response) { return buildTouchCommand("key", 3*time.Second, false) },
			wantRaw: "touch key 3\r\n", wantKey: "key", indicator: endIndicatorLimitedLines,
		},
		{
			name: "quiet touch", build: func() (*request, *response) { return buildTouchCommand("key", 3*time.Second, true) },
			wantRaw: "touch key 3 noreply\r\n", wantKey: "key", indicator: endIndicatorNoReply,
		},
		{
			name: "increment", build: func() (*request, *response) { return buildArithmeticCommand("incr", "key", 42, false) },
			wantRaw: "incr key 42\r\n", wantKey: "key", indicator: endIndicatorLimitedLines,
		},
		{
			name: "quiet decrement", build: func() (*request, *response) { return buildArithmeticCommand("decr", "key", 42, true) },
			wantRaw: "decr key 42 noreply\r\n", wantKey: "key", indicator: endIndicatorNoReply,
		},
		{
			name: "stats", build: func() (*request, *response) { return buildStatsCommand("") },
			wantRaw: "stats\r\n", indicator: endIndicatorSpecificEndLine, endLine: "END\r\n",
		},
		{
			name: "stats subcommand", build: func() (*request, *response) { return buildStatsCommand("items") },
			wantRaw: "stats items\r\n", indicator: endIndicatorSpecificEndLine, endLine: "END\r\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req, resp := tt.build()
			defer releaseReqAndResp(req, resp)

			if !reflect.DeepEqual(string(req.raw), tt.wantRaw) {
				t.Errorf("got %#v, want %#v", string(req.raw), tt.wantRaw)
			}
			if !reflect.DeepEqual(string(req.key), tt.wantKey) {
				t.Errorf("got %#v, want %#v", string(req.key), tt.wantKey)
			}
			if !reflect.DeepEqual(string(req.cmd), strings.Fields(tt.wantRaw)[0]) {
				t.Errorf("got %#v, want %#v", string(req.cmd), strings.Fields(tt.wantRaw)[0])
			}
			if !reflect.DeepEqual(resp.endIndicator, tt.indicator) {
				t.Errorf("got %#v, want %#v", resp.endIndicator, tt.indicator)
			}
			switch tt.indicator {
			case endIndicatorLimitedLines:
				if !reflect.DeepEqual(resp.limitedLines, uint8(1)) {
					t.Errorf("got %#v, want %#v", resp.limitedLines, uint8(1))
				}
			case endIndicatorSpecificEndLine:
				if !reflect.DeepEqual(string(resp.specEndLine), tt.endLine) {
					t.Errorf("got %#v, want %#v", string(resp.specEndLine), tt.endLine)
				}
			}
		})
	}
}

func Test_parseArithmetic(t *testing.T) {
	for _, tt := range []struct {
		name    string
		line    string
		want    uint64
		wantErr error
	}{
		{name: "quiet response"},
		{name: "value", line: "42\r\n", want: 42},
		{name: "maximum value", line: "18446744073709551615\r\n", want: ^uint64(0)},
		{name: "negative value", line: "-1\r\n", wantErr: strconv.ErrSyntax},
		{name: "overflow", line: "18446744073709551616\r\n", wantErr: strconv.ErrRange},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseArithmetic([]byte(tt.line))
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("got error %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

type prependOnlyRestrictedCodec struct{}

func (prependOnlyRestrictedCodec) Encode(_, value []byte, flags uint32) ([]byte, uint32, error) {
	return value, flags, nil
}

func (prependOnlyRestrictedCodec) Decode(_, value []byte, flags uint32) ([]byte, uint32, error) {
	return value, flags, nil
}

func (prependOnlyRestrictedCodec) SupportsOperation(operation string) error {
	if operation == "prepend" || operation == "cas" {
		return ErrNotSupported
	}
	return nil
}

func TestCodecCapabilitiesApplyPerStorageOperation(t *testing.T) {
	codec := prependOnlyRestrictedCodec{}
	for _, operation := range []string{"append", "prepend", "cas", "meta append", "meta prepend"} {
		t.Run(operation, func(t *testing.T) {
			var req *request
			var resp *response
			var err error
			switch operation {
			case "append", "prepend":
				req, resp, err = buildStorageCommand(operation, "foo", []byte("bar"), 0, 0, false, codec)
			case "cas":
				req, resp, err = buildCasCommand("foo", []byte("bar"), 0, 0, 1, false, codec)
			default:
				mode := MetaSetModeAppend
				if operation == "meta prepend" {
					mode = MetaSetModePrepend
				}
				req, resp, err = buildMetaSetCommand([]byte("foo"), []byte("bar"), &metaSetFlags{M: mode}, codec)
			}
			if operation == "append" || operation == "meta append" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if req == nil {
					t.Fatalf("got nil, want non-nil")
				}
				if resp == nil {
					t.Fatalf("got nil, want non-nil")
				}
				releaseReqAndResp(req, resp)
			} else {
				if !errors.Is(err, ErrNotSupported) {
					t.Fatalf("got error %v, want %v", err, ErrNotSupported)
				}
				if req != nil {
					t.Fatalf("got %#v, want nil", req)
				}
				if resp != nil {
					t.Fatalf("got %#v, want nil", resp)
				}
			}
		})
	}
}
