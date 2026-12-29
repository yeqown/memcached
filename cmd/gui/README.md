# Memcached desktop

The desktop app uses Go and **Wails v3.2.0 FluidUI**. A GPU window renders the controls directly. The project has no web frontend, JavaScript bindings, Node installation or browser fallback. FluidUI is experimental. Wails still shares some libraries with its webview backend.

![Data view with sample order data on macOS](../../docs/gui-redesign/desktop.png)

## Run and build

Use Go 1.26 and the [FluidUI platform prerequisites](https://github.com/wailsapp/wails/blob/v3.2.0/docs/mpress/content/experimental/fluidui/install.md). On macOS install Xcode command-line tools. On Ubuntu 24.04 the default cgo build requires `build-essential pkg-config libgtk-4-dev libwebkitgtk-6.0-dev`. Windows and Linux can opt into software rendering with `WAILS_FLUIDUI_SOFTWARE=1`.

From the repository root, run the following commands as needed.

```sh
make gui-dev
make gui-test
make gui-build
make gui-clean
```

The Makefile uses `wails3` from PATH when available and falls back to `go run` at v3.2.0. To install that CLI explicitly, run `go install github.com/wailsapp/wails/v3/cmd/wails3@v3.2.0`. For a quick launch without the CLI, use `cd cmd/gui && go run .`. The GUI module uses this checkout's client through `go.work` and a relative `replace` when `GOWORK=off`.

On macOS, `make gui-dev`, `make gui-build` and `make gui-test` target macOS 12.0. Direct Go commands bypass `wails.yaml`. If running Go directly on a newer SDK, append `-mmacosx-version-min=12.0` to both `CGO_CFLAGS` and `CGO_LDFLAGS` for that command.

Build outputs live in `cmd/gui/bin/`. Look for `Memcached.app` on macOS, `memcached-gui.exe` on Windows or `memcached-gui` on Linux. Cleaning removes this directory and the local Wails build cache.

## Text and display changes

The app embeds [Noto Sans SC](internal/ui/fonts/README.md) for interface labels and controls. The font license is available in **Settings → General → Font license**. Code and cache values use monospace fonts. The operating system supplies missing glyphs.

On macOS, Wails 3.2.0 can recursively enter its own view callbacks when AppKit subclasses a FluidUI view. [The compatibility code](internal/ui/view_darwin.go) forwards repeated calls on that view to NSView. When upgrading Wails, check the three superclass calls and run `go test ./internal/ui -run TestNativeViewSuperDispatch`. Move a window between displays, resize it on each one and check that text, keyboard focus and rendering still work.

The main window uses the normal window level. Check that switching applications leaves the other window in front, including after moving the app to another display.

The sidebar, running application and Wails packages share [build/appicon.png](build/appicon.png). Keep the embedded path in `main.go` and `project.icon` in `wails.yaml` in sync.

## Connect

Open **Settings → Connections** to create, edit, test, duplicate or remove profiles. The connection dropdown switches to a saved profile or opens the new connection form. Authenticated profiles prompt for a password in Settings. When the sidebar is hidden, the same dropdown appears in the toolbar.

Supply one address or an ordered, comma-separated list such as `localhost:11211,[::1]:11212`. Unix sockets use `unix:///tmp/memcached.sock`. UDP requires a separate profile with explicit `udp://` addresses. For AWS or Google discovery, supply the provider's configuration endpoint and enable discovery. Changing node order, hash algorithm or seed can remap existing keys.

**Test** checks that at least one member can answer a version request. Use **Monitoring** to inspect each node. A failed connection attempt leaves the existing session available. Production profiles start read-only. This local guard does not replace server permissions.

Advanced settings include timeouts, connection limits, health probes, compression, TLS, text authentication (`-Y`) and legacy SASL. TLS verifies the certificate and hostname with the system trust store. Use static TCP endpoints for TLS. Discovery and UDP do not support authenticated or TLS profiles. The key browser uses a separate text connection and is unavailable for SASL and UDP. Without TLS, the connection is unencrypted.

## Work with the cache

- **Query** accepts one key per line. Press Enter to query, Shift+Enter for another line, or paste a list. Suggestions come from the current profile's pins and recent keys.
- **One key** opens a value preview with expiry, CAS, flags and the source node. JSON formatting and the tree affect only the preview. File export saves the full client value, decoded when a codec is active. Values above 64 KiB are paged. Search filters lines on the current page.
- **Multiple keys** return a read-only table in the same view. Each of up to 10,000 keys is routed independently. Repeated keys keep their own rows. Select a row to preview up to 1 KiB or double-click to fetch the full value. Use **Failed keys** to put only errors back into the query box.
- **New** uses Add. **Edit** uses CAS on the original node. Its arrow opens other key operations. Resolve conflicts against a fresh read and review the merged draft before saving. Use Set only when unconditional replacement is intended. Expiry accepts `0`, seconds, a Go duration or an RFC3339 timestamp. A lost reply can leave a write unconfirmed. Read again before deciding whether another operation is needed.
- **Monitoring → Overview** samples nodes every five seconds while visible. Compare current values in the table. Choose a metric to plot every node on a shared chart, change the time range or pause sampling. Missing samples leave gaps. The hit rate is unavailable during idle intervals.
- **Monitoring → Browse keys** scans one node on demand. Choose `lru_crawler metadump` for item details or `lru_crawler mgdump` for names. The scan reads up to 10,000 rows, skips unsupported binary keys and can miss concurrent changes. Filter the results, select a row to copy its key or double-click to fetch its value from the same node. Stopping the client may leave the server scan running.

The status bar shows the latest result, connection, read-only state and routing policy. Use the toolbar or Escape to stop waiting.

Use ⌘ on macOS or Ctrl elsewhere with **L** to focus the key, **S** to review a draft, **F** to find text and **R** to refresh. Escape dismisses confirmation or stops waiting.

## Local data and testing

Profiles, pins, window dimensions, theme, language and privacy preferences are stored in `os.UserConfigDir()/memcached-gui/desktop.json` (schema 1). On first use the app imports IDs, names and ordered servers from `contexts.json`. It keeps the old file untouched. If loading fails, restore the file and choose Retry. WebView local storage is not imported.

Passwords and drafts stay in memory. Query suggestions can use up to 100 recent keys per profile in memory. Clear or disable this history under **Settings → General**. Explicitly pinned keys are saved. Review exports and clipboard contents before sharing.

See the [integration tests](../../docs/testing.md#desktop-compatibility) and [Chinese design and validation notes](../../docs/gui-redesign/README.md).
