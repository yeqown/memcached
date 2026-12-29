package memcached

import (
	"context"
	"net"
	"time"

	memcodec "github.com/yeqown/memcached/codec"
	"github.com/yeqown/memcached/picker"
	"github.com/yeqown/memcached/resolver"
	"github.com/yeqown/memcached/telemetry"
)

// ClientOption is the option set pattern for the client.
type ClientOption func(*clientOptions)

// WithDialContext customizes data and probe connections, for example to use
// a tls.Dialer. The function must honor ctx, support concurrent calls and
// return a fresh, ready-to-use connection. Resolver I/O is independent.
func WithDialContext(dial func(ctx context.Context, network, address string) (net.Conn, error)) ClientOption {
	return func(o *clientOptions) { o.dial = dial }
}

type clientOptions struct {
	picker picker.Picker

	// resolver maps the target to data nodes and supplies the refresh schedule.
	// The default static resolver supports TCP, UDP and Unix socket addresses.
	resolver       resolver.Resolver
	resolveTimeout time.Duration

	// dialTimeout is the timeout for dialing a connection to the Memcached server
	// node. Default is 5 seconds.
	// (Connection Timeout)
	dialTimeout time.Duration
	dial        func(context.Context, string, string) (net.Conn, error)
	// readTimeout is the timeout for reading from the connection.
	// Default is 5 seconds.
	// (Connection Timeout)
	readTimeout time.Duration
	// writeTimeout is the timeout for writing to the connection.
	// Default is 5 seconds.
	// (Connection Timeout)
	writeTimeout time.Duration

	// maxConns is the max connections in the pool.
	// Default is 100.
	maxConns int
	// maxIdleConns is the max idle connections in the pool.
	// Default is 10.
	maxIdleConns int
	// maxLifetime is the max lifetime for a connection, 0 means no lifetime limit.
	// Default is 0.
	maxLifetime time.Duration
	// maxIdleTimeout is the max idle timeout for a connection, 0 means no idle timeout.
	// Default is 0.
	maxIdleTimeout time.Duration

	// healthProbeInterval, when > 0, runs topology version probes on that interval.
	// Zero disables probing (the default for bare New).
	healthProbeInterval time.Duration
	// healthProbeFailures is consecutive probe failures before a node is excluded
	// from routing. Ignored when healthProbeInterval is non-positive.
	healthProbeFailures int

	// noReply is the flag to indicate whether the client should wait for the response.
	noReply bool

	// enableTLS means whether the client should use TLS to connect to the server.
	enableSASL    bool
	plainUsername string
	plainPassword string

	// enableUDP means whether the client should use UDP datagram to send the request.
	enableUDP bool

	// telemetryOptions holds the OpenTelemetry configuration options.
	telemetryOptions []telemetry.Option

	codec Codec
}

func newClientOptions() *clientOptions {
	return &clientOptions{
		picker:         picker.NewCRC32HashPicker(),
		resolver:       resolver.NewStatic(),
		resolveTimeout: 5 * time.Second,

		dialTimeout:  3 * time.Second,
		readTimeout:  5 * time.Second,
		writeTimeout: 5 * time.Second,

		maxConns:       100,
		maxIdleConns:   10,
		maxLifetime:    0,
		maxIdleTimeout: 0,

		noReply: false,

		enableSASL:    false,
		plainUsername: "",
		plainPassword: "",

		codec: memcodec.Noop,
	}
}

// WithResolver sets the target resolver and its refresh schedule.
func WithResolver(r resolver.Resolver) ClientOption {
	return func(o *clientOptions) {
		if r == nil {
			return
		}

		o.resolver = r
	}
}

// WithResolveTimeout bounds each initialization and background resolution.
// Non-positive values select the default timeout of five seconds.
func WithResolveTimeout(timeout time.Duration) ClientOption {
	return func(o *clientOptions) {
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		o.resolveTimeout = timeout
	}
}

// WithPicker sets the client's Picker. It must support concurrent Pick calls.
func WithPicker(p picker.Picker) ClientOption {
	return func(o *clientOptions) {
		if p == nil {
			return
		}

		o.picker = p
	}
}

// WithDialTimeout sets the dial timeout for the client.
// Default is 5 seconds.
func WithDialTimeout(timeout time.Duration) ClientOption {
	return func(o *clientOptions) {
		if timeout <= 0 {
			timeout = 5 * time.Second
		}

		o.dialTimeout = timeout
	}
}

// WithReadTimeout sets the read timeout for the client.
// Default is 5 seconds.
func WithReadTimeout(timeout time.Duration) ClientOption {
	return func(o *clientOptions) {
		if timeout <= 0 {
			timeout = 5 * time.Second
		}

		o.readTimeout = timeout
	}
}

// WithWriteTimeout sets the write timeout for the client.
func WithWriteTimeout(timeout time.Duration) ClientOption {
	return func(o *clientOptions) {
		if timeout <= 0 {
			timeout = 5 * time.Second
		}

		o.writeTimeout = timeout
	}
}

// WithMaxConns sets the max connections in the pool.
func WithMaxConns(n int) ClientOption {
	return func(o *clientOptions) {
		if n <= 0 {
			n = 100
		}

		o.maxConns = n
	}
}

// WithMaxIdleConns sets the max idle connections in the pool.
func WithMaxIdleConns(n int) ClientOption {
	return func(o *clientOptions) {
		if n <= 0 {
			n = 10
		}

		o.maxIdleConns = n
	}
}

// WithMaxLifetime sets the max lifetime for a connection, 0 means no lifetime limit.
func WithMaxLifetime(d time.Duration) ClientOption {
	return func(o *clientOptions) {
		o.maxLifetime = d
	}
}

// WithMaxIdleTimeout sets the max idle timeout for a connection, 0 means no idle timeout.
func WithMaxIdleTimeout(d time.Duration) ClientOption {
	return func(o *clientOptions) {
		o.maxIdleTimeout = d
	}
}

// WithHealthProbe enables topology-owned background version probes.
// Non-positive interval disables probing. failureThreshold is consecutive probe
// failures before a node is excluded from routing; values <= 0 become 1 when
// probing is enabled.
//
// Probes borrow from the same per-node pool as application requests. A slow
// connection checkout can exhaust the probe timeout before version is sent,
// even with MaxConns greater than 1. That timeout counts toward the failure
// threshold and can remove an otherwise healthy node from routing. A dedicated
// probe connection is a possible future option if contention with application
// traffic becomes a problem.
func WithHealthProbe(interval time.Duration, failureThreshold int) ClientOption {
	return func(o *clientOptions) {
		if interval <= 0 {
			o.healthProbeInterval = 0
			o.healthProbeFailures = 0
			return
		}
		if failureThreshold <= 0 {
			failureThreshold = 1
		}
		o.healthProbeInterval = interval
		o.healthProbeFailures = failureThreshold
	}
}

const (
	productionMaxLifetime         = 30 * time.Minute
	productionMaxIdleTimeout      = 5 * time.Minute
	productionHealthProbeInterval = 30 * time.Second
	productionHealthProbeFailures = 2
)

// WithProductionDefaults sets multi-node production pool recycling and health
// probing. Bare New stays unlimited on MaxLifetime/MaxIdleTimeout; call this
// (or NewProduction) explicitly. Dial/read/write timeouts are unchanged.
func WithProductionDefaults() ClientOption {
	return func(o *clientOptions) {
		o.maxLifetime = productionMaxLifetime
		o.maxIdleTimeout = productionMaxIdleTimeout
		o.healthProbeInterval = productionHealthProbeInterval
		o.healthProbeFailures = productionHealthProbeFailures
	}
}

// NewProduction is New with WithProductionDefaults prepended. Later options override.
func NewProduction(addr string, opts ...ClientOption) (Client, error) {
	all := make([]ClientOption, 0, len(opts)+1)
	all = append(all, WithProductionDefaults())
	all = append(all, opts...)
	return New(addr, all...)
}

// WithNoReply sets the flag to indicate whether the client should wait for the response.
func WithNoReply() ClientOption {
	return func(o *clientOptions) {
		o.noReply = true
	}
}

// WithSASL sets the SASL authentication for the client.
// @Deprecated: since SASL is supported over binary protocol, but binary protocol is deprecated.
func WithSASL(username, password string) ClientOption {
	return func(o *clientOptions) {
		o.enableSASL = true
		o.plainUsername = username
		o.plainPassword = password
	}
}

// WithUDPEnabled sets the UDP mode for the client.
// Note: UDP mode would affect all connections to all servers, NOT ONLY the udp servers.
func WithUDPEnabled() ClientOption {
	return func(o *clientOptions) {
		o.enableUDP = true
	}
}

// WithTelemetry enables OpenTelemetry tracing and metrics.
// Pass options from the telemetry package to configure behavior.
func WithTelemetry(opts ...telemetry.Option) ClientOption {
	return func(o *clientOptions) {
		o.telemetryOptions = opts
	}
}

// WithCodec sets the codec used to transform value and flags.
func WithCodec(codec Codec) ClientOption {
	return func(o *clientOptions) {
		if codec == nil {
			return
		}
		o.codec = codec
	}
}
