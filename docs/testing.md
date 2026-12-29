# Testing

The main module's default suite needs no Memcached daemon:

```sh
go test -race ./...
# or
make test
```

Most tests use fixed protocol responses and in-memory connections. Transport
tests open temporary local TCP, UDP or Unix sockets to check deadlines and
cancellation. They need permission to listen on loopback, but no external
service. Codec, picker, resolver and telemetry tests run in the same suite.

Resolver parsing, generation checks and cache behavior use fixed readers and
connections. Cancellation uses `net.Pipe`; TCP tests check dialing,
connection reuse, reconnection after a failed exchange and repeated shutdown.

For coverage, run `make coverage`. CI collects coverage from the default suite;
daemon compatibility runs in a separate job.

## Real Memcached compatibility

`TestMemcachedIntegration` in `client_test.go` checks classic storage, retrieval,
CAS, arithmetic and deletion, meta storage and
retrieval, compression flags and application transparency, and concurrent
MetaSet/Get/Touch behavior from issue #18.

Start a dedicated Memcached 1.6.37 instance and pass its single TCP endpoint
explicitly. The test skips if `MEMCACHED_TEST_ADDR` is absent. The
`make test-integration` target requires it. Each run uses unique keys and deletes
only those keys during cleanup.

```sh
make docker-up
MEMCACHED_TEST_ADDR=127.0.0.1:11211 make test-integration
make docker-down
```

To select the test directly or use a different dedicated endpoint:

```sh
MEMCACHED_TEST_ADDR=127.0.0.1:11212 \
  go test -race -run '^TestMemcachedIntegration$' -count=1 .
```

The Makefile and CI pin the same daemon version. Running only
`TestMemcachedIntegration` keeps compatibility checks independent of the default
suite, and `-count=1` ensures Go contacts the daemon on each run.

## Other modules and benchmarks

The root `./...` pattern does not enter nested Go modules. Run their checks
separately from the repository root.

```sh
make gui-test
(cd cmd/memcached-cli && go test ./...)
(cd benchmark && go test -run '^$' -bench '^$' ./...)
```

The last command compiles the benchmark module without contacting a daemon.
The actual benchmarks use `localhost:11211` and fixed keys, so run them against
a dedicated daemon:

```sh
make docker-up
(cd benchmark && go test -run '^$' -bench '^BenchmarkYeqownMemcached$' -benchmem -count=5)
make docker-down
```

The checked-in `go.work` connects these modules to the current client checkout.
Keep workspace mode enabled when checking working-tree changes. The GUI also
references the root module by a relative replacement for standalone desktop builds. See
[benchmark/README.md](../benchmark/README.md) for comparison and profiling
commands.

## Running examples

The files directly under `example/` are separate programs with their own `main`
functions. Run each file individually. They use fixed keys at `localhost:11211`,
and `flushall.go` clears the server, so use a dedicated daemon. Enable UDP on
that daemon to run `udp.go` as well.

```sh
cd example
for source in *.go; do
  go run -race "$source" || exit 1
done
go run -race ./otel
```

`options.go` intentionally uses a two-second context and prints deadline errors
after it expires. `cas.go` prints the expected failure when reusing a stale CAS.
These are part of the demonstrations. The concurrent example must complete
without a race report; the OTel example should report successful SET, GET and
DELETE operations and export telemetry.

The example module's local `replace` also supports `GOWORK=off`; CI builds each
program with `-mod=readonly` in that mode. The deprecated `SASL` example needs a
separately configured SASL server; building it does not verify authentication
or live compatibility. See [its setup instructions](../example/SASL/README.md).

## Protocol compatibility

The integration suite checks classic and Meta value framing with embedded
CRLF, NUL, and non-UTF-8 bytes, and verifies the Meta `mn` response.

## Desktop compatibility

To exercise connection switching, single and multi-key queries, CAS conflicts
and key browsing, use a dedicated test instance with the LRU crawler enabled.

```sh
MEMCACHED_TEST_ADDR=127.0.0.1:11211 make gui-test
```

The desktop tests also accept comma-separated endpoints to check routing.

For text authentication, mgdump and flush checks, the service test can start its own
short-lived daemon on a private Unix socket. This test never sends a flush
to `MEMCACHED_TEST_ADDR`. Use an absolute path to a local Memcached 1.6.37
executable with ASCII authentication enabled.

```sh
(cd cmd/gui && MEMCACHED_TEST_BINARY="$(command -v memcached)" go test -race -count=1 -v ./service -run TestDisposableServer)
```
