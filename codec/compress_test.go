package codec

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"errors"
	"reflect"
	"testing"
)

func TestCompressCodecRoundTrip(t *testing.T) {
	src := bytes.Repeat([]byte("hello hello hello hello hello hello random-ish padding "), 8)

	tests := []struct {
		name       string
		algorithm  Compression
		level      int
		compressed bool
	}{
		{name: "none", algorithm: CompressionAlgorithmNone, level: 0},
		{name: "deflate huffman only", algorithm: CompressionAlgorithmDeflate, level: flate.HuffmanOnly, compressed: true},
		{name: "deflate default", algorithm: CompressionAlgorithmDeflate, level: flate.DefaultCompression, compressed: true},
		{name: "deflate no compression", algorithm: CompressionAlgorithmDeflate, level: flate.NoCompression},
		{name: "deflate best speed", algorithm: CompressionAlgorithmDeflate, level: flate.BestSpeed, compressed: true},
		{name: "deflate best compression", algorithm: CompressionAlgorithmDeflate, level: flate.BestCompression, compressed: true},
		{name: "lz4 fast", algorithm: CompressionAlgorithmLZ4, level: 0, compressed: true},
		{name: "lz4 level9", algorithm: CompressionAlgorithmLZ4, level: 9, compressed: true},
		{name: "snappy", algorithm: CompressionAlgorithmSnappy, level: 0, compressed: true},
		{name: "zstd level1", algorithm: CompressionAlgorithmZstd, level: 1, compressed: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			codec, err := NewCompressCodec(tt.algorithm, 1, tt.level)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			encoded, flags, err := codec.Encode([]byte("key"), src, 0x1234)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			wantFlags := uint32(0xA0123400)
			if tt.compressed {
				wantFlags |= uint32(tt.algorithm) << 24
				if !(len(encoded) < len(src)) {
					t.Errorf("got %v >= %v", len(encoded), len(src))
				}
			} else {
				if !reflect.DeepEqual(encoded, src) {
					t.Errorf("got %#v, want %#v", encoded, src)
				}
			}
			if !reflect.DeepEqual(flags, wantFlags) {
				t.Errorf("got %#v, want %#v", flags, wantFlags)
			}

			decoded, decodedFlags, err := codec.Decode([]byte("key"), encoded, flags)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(decoded, src) {
				t.Errorf("got %#v, want %#v", decoded, src)
			}
			if !reflect.DeepEqual(decodedFlags, uint32(0x1234)) {
				t.Errorf("got %#v, want %#v", decodedFlags, uint32(0x1234))
			}
		})
	}
}

func TestCompressionDeflateUsesZlibFormat(t *testing.T) {
	src := []byte("hello hello hello hello hello hello")
	compressed, err := compress(src, CompressionAlgorithmDeflate, 6)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	reader, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	t.Cleanup(func() {
		if err := reader.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	decoded := bytes.Buffer{}
	_, err = decoded.ReadFrom(reader)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(decoded.Bytes(), src) {
		t.Errorf("got %#v, want %#v", decoded.Bytes(), src)
	}
}

func TestCompressionDeflateDecodesPythonZlibFixture(t *testing.T) {
	src := []byte("hello hello hello hello hello hello")
	pythonZlib := []byte{120, 156, 203, 72, 205, 201, 201, 87, 200, 192, 71, 2, 0, 235, 85, 13, 25}

	decoded, err := decompress(pythonZlib, CompressionAlgorithmDeflate)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(decoded, src) {
		t.Errorf("got %#v, want %#v", decoded, src)
	}
}

func TestCompressionDeflateRejectsRawDeflate(t *testing.T) {
	src := []byte("hello hello hello hello hello hello")
	var buf bytes.Buffer
	writer, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	t.Cleanup(func() {
		if err := writer.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	_, err = writer.Write(src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	decoded, err := decompress(buf.Bytes(), CompressionAlgorithmDeflate)
	if decoded != nil {
		t.Errorf("got %#v, want nil", decoded)
	}
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
}

func TestDecompressedValueSizeLimit(t *testing.T) {
	if !reflect.DeepEqual(decompressedValueSizeLimit(1), int64(100)) {
		t.Errorf("got %#v, want %#v", decompressedValueSizeLimit(1), int64(100))
	}
	if !reflect.DeepEqual(decompressedValueSizeLimit(maxDecompressedValueSize), int64(maxDecompressedValueSize)) {
		t.Errorf("got %#v, want %#v", decompressedValueSizeLimit(maxDecompressedValueSize), int64(maxDecompressedValueSize))
	}
}

func TestDecompressRejectsOversizedPayload(t *testing.T) {
	src := bytes.Repeat([]byte("a"), 4096)
	var buf bytes.Buffer
	writer := zlib.NewWriter(&buf)
	t.Cleanup(func() {
		if err := writer.Close(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	_, err := writer.Write(src)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !(len(src) > len(buf.Bytes())*maxCompressionExpansionRatio) {
		t.Fatalf("got %v <= %v", len(src), len(buf.Bytes())*maxCompressionExpansionRatio)
	}

	decoded, err := decompress(buf.Bytes(), CompressionAlgorithmDeflate)
	if decoded != nil {
		t.Errorf("got %#v, want nil", decoded)
	}
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !errors.Is(err, errInvalidValue) {
		t.Errorf("got error %v, want %v", err, errInvalidValue)
	}
}

func TestEncodeFallbackForSmallPayload(t *testing.T) {
	codec, err := NewCompressCodec(CompressionAlgorithmDeflate, defaultCompressionThreshold, 6)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	small := []byte("small payload")
	encodedValue, encodedFlags, err := codec.Encode([]byte("key"), small, 0x12)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !reflect.DeepEqual(encodedValue, small) {
		t.Errorf("got %#v, want %#v", encodedValue, small)
	}
	if IsUnconventional(encodedFlags) {
		t.Errorf("got true, want false")
	}
	if !reflect.DeepEqual(AppFlags(encodedFlags), uint32(0x12)) {
		t.Errorf("got %#v, want %#v", AppFlags(encodedFlags), uint32(0x12))
	}
	if IsCompressed(encodedFlags) {
		t.Errorf("got true, want false")
	}
}

func TestEncodeRejectsAppFlagsOutsideMCCompressRange(t *testing.T) {
	codec, err := NewCompressCodec(CompressionAlgorithmNone, 0, 6)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	encoded, flags, err := codec.Encode([]byte("key"), []byte("value"), 0x10000)
	if !errors.Is(err, errInvalidFlags) {
		t.Fatalf("got error %v, want %v", err, errInvalidFlags)
	}
	if encoded != nil {
		t.Errorf("got %#v, want nil", encoded)
	}
	if flags != 0 {
		t.Errorf("got non-zero %#v", flags)
	}
}

func TestNewCompressCodecRejectsInvalidCompressionLevel(t *testing.T) {
	tests := []struct {
		name      string
		algorithm Compression
		level     int
	}{
		{name: "deflate below huffman only", algorithm: CompressionAlgorithmDeflate, level: flate.HuffmanOnly - 1},
		{name: "deflate above best compression", algorithm: CompressionAlgorithmDeflate, level: flate.BestCompression + 1},
		{name: "lz4 below fast", algorithm: CompressionAlgorithmLZ4, level: -1},
		{name: "lz4 above level9", algorithm: CompressionAlgorithmLZ4, level: 10},
		{name: "snappy rejects explicit level", algorithm: CompressionAlgorithmSnappy, level: 1},
		{name: "zstd below level1", algorithm: CompressionAlgorithmZstd, level: 0},
		{name: "zstd above level22", algorithm: CompressionAlgorithmZstd, level: 23},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			codec, err := NewCompressCodec(tt.algorithm, 1, tt.level)
			if codec != nil {
				t.Errorf("got %#v, want nil", codec)
			}
			if !errors.Is(err, errInvalidLevel) {
				t.Fatalf("got error %v, want %v", err, errInvalidLevel)
			}
		})
	}
}

func TestNewCompressCodecAcceptsMaximumZstdLevel(t *testing.T) {
	// Check the upper boundary without allocating a maximum-level encoder.
	codec, err := NewCompressCodec(CompressionAlgorithmZstd, 1, 22)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if codec == nil {
		t.Fatalf("got nil, want non-nil")
	}
}

func TestDecodeRetrievedValueInvalidCompressionReturnsMiss(t *testing.T) {
	codec, err := NewCompressCodec(CompressionAlgorithmDeflate, 1, 6)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, tt := range []struct {
		name  string
		flags uint32
	}{
		{name: "unknown algorithm", flags: 0xAF000000},
		{name: "invalid deflate payload", flags: 0xA1004400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			decoded, decodedFlags, err := codec.Decode([]byte("key"), []byte("invalid payload"), tt.flags)
			if !errors.Is(err, errNotFound) {
				t.Fatalf("got error %v, want %v", err, errNotFound)
			}
			if decoded != nil {
				t.Errorf("got %#v, want nil", decoded)
			}
			if decodedFlags != 0 {
				t.Errorf("got non-zero %#v", decodedFlags)
			}
		})
	}
}

func TestDecodeRetrievedValueUncompressed(t *testing.T) {
	codec, err := NewCompressCodec(CompressionAlgorithmDeflate, 1, 6)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	value := []byte("plain")

	for _, tt := range []struct {
		name      string
		flags     uint32
		wantFlags uint32
	}{
		{name: "legacy flags", flags: 0x12345678, wantFlags: 0x12345678},
		{name: "MC-COMPRESS flags", flags: 0xA0004400, wantFlags: 0x44},
	} {
		t.Run(tt.name, func(t *testing.T) {
			decoded, decodedFlags, err := codec.Decode([]byte("key"), value, tt.flags)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(decoded, value) {
				t.Errorf("got %#v, want %#v", decoded, value)
			}
			if !reflect.DeepEqual(decodedFlags, tt.wantFlags) {
				t.Errorf("got %#v, want %#v", decodedFlags, tt.wantFlags)
			}
		})
	}
}

func TestMCFlagsHelpers(t *testing.T) {
	tests := []struct {
		name               string
		flags              uint32
		wantUnconventional bool
		wantCompressed     bool
		wantAppFlags       uint32
	}{
		{name: "legacy flags", flags: 0x12345678, wantUnconventional: true, wantCompressed: false, wantAppFlags: 0x12345678},
		{name: "valid uncompressed", flags: 0xA0123400, wantUnconventional: false, wantCompressed: false, wantAppFlags: 0x1234},
		{name: "valid deflate", flags: 0xA100FF00, wantUnconventional: false, wantCompressed: true, wantAppFlags: 0x00FF},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !reflect.DeepEqual(IsUnconventional(tt.flags), tt.wantUnconventional) {
				t.Errorf("got %#v, want %#v", IsUnconventional(tt.flags), tt.wantUnconventional)
			}
			if !reflect.DeepEqual(IsCompressed(tt.flags), tt.wantCompressed) {
				t.Errorf("got %#v, want %#v", IsCompressed(tt.flags), tt.wantCompressed)
			}
			if !reflect.DeepEqual(AppFlags(tt.flags), tt.wantAppFlags) {
				t.Errorf("got %#v, want %#v", AppFlags(tt.flags), tt.wantAppFlags)
			}
		})
	}
}
