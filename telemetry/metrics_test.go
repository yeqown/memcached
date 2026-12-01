package telemetry

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/yeqown/memcached/internal/testutil"
)

func TestMetricsRecordResolve(t *testing.T) {
	meter := &testutil.CaptureMeter{}
	m, err := newMetrics(meter.Provider())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ctx := context.Background()
	before := time.Now().Unix()
	m.RecordResolve(ctx, 250*time.Millisecond, nil)
	m.RecordResolve(ctx, 500*time.Millisecond, errors.New("discovery unavailable"))
	after := time.Now().Unix()

	if got, want := meter.Values("memcached.discovery.resolve.duration"), []float64{0.25, 0.5}; !slices.Equal(got, want) {
		t.Fatalf("got duration %v, want %v", got, want)
	}
	if got, want := meter.Values("memcached.discovery.resolve.calls"), []float64{1, 1}; !slices.Equal(got, want) {
		t.Fatalf("got calls %v, want %v", got, want)
	}
	if got, want := meter.Values("memcached.discovery.resolve.errors"), []float64{1}; !slices.Equal(got, want) {
		t.Fatalf("got errors %v, want %v", got, want)
	}
	success := meter.Values("memcached.discovery.resolve.last_success")
	if len(success) != 1 {
		t.Fatalf("a failed attempt must not overwrite last success: got %v", success)
	}
	if success[0] < float64(before) {
		t.Fatalf("got success %v < before %v", success[0], before)
	}
	if success[0] > float64(after) {
		t.Fatalf("got success %v > after %v", success[0], after)
	}
	assertClientAttributes(t, meter.Measurements())
}

func TestMetricsRecordTopology(t *testing.T) {
	meter := &testutil.CaptureMeter{}
	m, err := newMetrics(meter.Provider())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ctx := context.Background()
	m.RecordTopology(ctx, 3, 1)
	m.RecordTopology(ctx, 4, 2)
	m.RecordTopology(ctx, 4, 2)
	m.RecordTopology(ctx, 0, 2)

	if got, want := meter.Values("memcached.topology.nodes"), []float64{3, 4, 4, 0}; !slices.Equal(got, want) {
		t.Fatalf("got nodes %v, want %v", got, want)
	}
	if got, want := meter.Values("memcached.topology.generation"), []float64{1, 2, 2, 2}; !slices.Equal(got, want) {
		t.Fatalf("got generation %v, want %v", got, want)
	}
	assertClientAttributes(t, meter.Measurements())
}

func TestMetricsSharedProviderKeepsClientTopologiesSeparate(t *testing.T) {
	meter := &testutil.CaptureMeter{}
	provider := meter.Provider()
	first, err := newMetrics(provider)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	second, err := newMetrics(provider)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ctx := context.Background()
	first.RecordTopology(ctx, 2, 1)
	second.RecordTopology(ctx, 5, 3)
	first.RecordTopology(ctx, 0, 1)

	byClient := make(map[string]float64)
	for _, measurement := range meter.Measurements() {
		if measurement.Name == "memcached.topology.nodes" {
			id, ok := measurement.Attributes.Value("memcached.client.id")
			if !ok {
				t.Fatal("expected memcached.client.id attribute")
			}
			byClient[id.AsString()] = measurement.Value
		}
	}
	if len(byClient) != 2 {
		t.Fatalf("closing one client must not replace another client's gauge: got %d", len(byClient))
	}
	got := mapValues(byClient)
	slices.Sort(got)
	want := []float64{0, 5}
	if !slices.Equal(got, want) {
		t.Fatalf("got values %v, want %v", got, want)
	}
}

func TestMetricsRecordTopologyUnsignedGeneration(t *testing.T) {
	for _, test := range []struct {
		name       string
		generation uint64
	}{
		{name: "zero"},
		{name: "above signed range", generation: 1 << 63},
		{name: "maximum uint64", generation: 1<<64 - 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			meter := &testutil.CaptureMeter{}
			m, err := newMetrics(meter.Provider())
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			m.RecordTopology(t.Context(), 1, test.generation)
			if got, want := meter.Values("memcached.topology.generation"), []float64{float64(test.generation)}; !slices.Equal(got, want) {
				t.Fatalf("got generation %v, want %v", got, want)
			}
		})
	}
}

func TestMetricsRegistrationFailures(t *testing.T) {
	names := []string{
		"memcached.operation.duration",
		"memcached.operation.calls",
		"memcached.operation.errors",
		"memcached.discovery.resolve.duration",
		"memcached.discovery.resolve.calls",
		"memcached.discovery.resolve.errors",
		"memcached.discovery.resolve.last_success",
		"memcached.topology.nodes",
		"memcached.topology.generation",
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			failure := errors.New("instrument registration failed")
			meter := &testutil.CaptureMeter{FailName: name, Failure: failure}
			m, err := newMetrics(meter.Provider())
			if !errors.Is(err, failure) {
				t.Fatalf("got error %v, want %v", err, failure)
			}
			if m != nil {
				t.Fatalf("got metrics %v, want nil", m)
			}
		})
	}
}

func TestMetricsDisabledWithoutProvider(t *testing.T) {
	if got := NewConfig().Metrics(); got != nil {
		t.Fatalf("got %v, want nil", got)
	}
	if got := NewConfig(WithMeterProvider(nil)).Metrics(); got != nil {
		t.Fatalf("got %v, want nil", got)
	}
	var config *Config
	if got := config.Metrics(); got != nil {
		t.Fatalf("got %v, want nil", got)
	}
}

func TestMetricsRecordDuration(t *testing.T) {
	meter := &testutil.CaptureMeter{}
	m, err := newMetrics(meter.Provider())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	m.RecordDuration(t.Context(), "get", "cache.example:11211", 100*time.Millisecond, nil)
	m.RecordDuration(t.Context(), "get", "cache.example:11211", 200*time.Millisecond, errors.New("cache miss"))
	if got, want := meter.Values("memcached.operation.duration"), []float64{0.1, 0.2}; !slices.Equal(got, want) {
		t.Fatalf("got duration %v, want %v", got, want)
	}
	if got, want := meter.Values("memcached.operation.calls"), []float64{1, 1}; !slices.Equal(got, want) {
		t.Fatalf("got calls %v, want %v", got, want)
	}
	if got, want := meter.Values("memcached.operation.errors"), []float64{1}; !slices.Equal(got, want) {
		t.Fatalf("got errors %v, want %v", got, want)
	}
	wantAttrs := attribute.NewSet(
		attribute.String("db.system", "memcached"),
		attribute.String("db.operation", "get"),
		attribute.String("net.peer.name", "cache.example:11211"),
	)
	for _, measurement := range meter.Measurements() {
		if !reflect.DeepEqual(measurement.Attributes, wantAttrs) {
			t.Fatalf("got attributes %#v, want %#v", measurement.Attributes, wantAttrs)
		}
	}
}

func assertClientAttributes(t *testing.T, measurements []testutil.Measurement) {
	t.Helper()
	var identity string
	for _, measurement := range measurements {
		if measurement.Attributes.Len() != 1 {
			t.Fatalf("discovery labels must not expose the target or topology: got %d", measurement.Attributes.Len())
		}
		id, ok := measurement.Attributes.Value("memcached.client.id")
		if !ok {
			t.Fatal("expected memcached.client.id attribute")
		}
		if id.AsString() == "" {
			t.Fatal("expected non-empty client id")
		}
		if identity == "" {
			identity = id.AsString()
		}
		if id.AsString() != identity {
			t.Fatalf("the client identity must stay stable: got %q, want %q", id.AsString(), identity)
		}
	}
}

func mapValues(values map[string]float64) []float64 {
	result := make([]float64, 0, len(values))
	for _, value := range values {
		result = append(result, value)
	}
	return result
}
