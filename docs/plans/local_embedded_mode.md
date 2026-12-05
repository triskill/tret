# RFC: Zero-Docker Local Mode (`tret` Embedded ZenBPM Runtime)

## 1. Objective
Allow users to run `tret` (especially `tret chat` and local BPMN testing) on a personal computer **without Docker or an external ZenBPM server** by embedding ZenBPM directly as a Go library when running locally, while keeping `tret server` strictly decoupled for production/cluster deployments.

### Core Invariant
> **Workers and CLI commands never know whether ZenBPM is embedded or remote.** Both modes communicate over standard loopback/network gRPC and REST endpoints—only the engine lifecycle owner changes.

---

## 2. Mode Separation (`local` vs. `server`)

| Command / Flag | Engine Lifecycle | Default Storage | Target Environment |
| :--- | :--- | :--- | :--- |
| **`tret` / `tret chat`** *(default when `-engine` is omitted)* | Boots an **in-process ZenBPM** instance bound to `127.0.0.1` on ephemeral ports; shuts down gracefully on exit. | Local disk (`.tret/engine` + `.tret/artifacts`) | Personal computer (zero Docker, single binary). |
| **`tret -engine http://...`** | Connects to an already-running external ZenBPM engine. | Managed by external engine | Local Docker Compose or remote dev server. |
| **`tret server`** | **Never** starts an embedded engine. Requires `-engine` (or `engine_url` in `config.yaml`). | Configurable (`file` or `s3`) | Production / multi-node worker pools. |

---

## 3. Guardrails (How Not to Mess It Up)

Follow these five rules strictly so embedding ZenBPM does not pollute `tret`’s architecture:

1. **No Direct In-Memory Shortcuts:**
   Do **not** bypass gRPC/REST to call internal ZenBPM Go structs directly from workers. Bind the embedded ZenBPM instance to `127.0.0.1:0` (OS-assigned free ports) and connect `tret`’s existing gRPC/REST clients to those loopback ports. This guarantees 100% behavioral parity between local and server runs.
2. **Isolate Engine Bootstrap in One Package (`internal/embedded`):**
   Keep all `github.com/pbinitiative/zenbpm` engine imports confined to a single package (`internal/embedded`). No other package in `tret` may import `zenbpm` engine internals.
3. **Optional Build Tag for Slim Server Binaries (`!noembedded`):**
   Include embedded ZenBPM by default so `go install` gives users the zero-Docker experience out of the box, while allowing server builds to strip out `rqlite`/engine dependencies via `-tags noembedded`.
4. **Workspace-Scoped Data & Ephemeral Ports:**
   * Store embedded `rqlite`/Raft state in `.tret/engine` (or a configured `local_data_dir`) so state persists across `tret chat` restarts if desired, or use a temp directory when `--ephemeral` is passed.
   * Always bind to `127.0.0.1` (never `0.0.0.0`) so a local `tret` session is never exposed on public Wi-Fi.
5. **Strict Startup & Shutdown Ordering:**
   * **Start:** Boot embedded ZenBPM → poll `/health` until ready (with a 10s timeout) → register workers → deploy/start BPMN.
   * **Stop:** Cancel worker subscriptions first → wait for in-flight jobs to finish → shut down embedded ZenBPM cleanly so `rqlite` flushes its WAL without corruption.

---

## 4. Architecture & Package Layout

```text
internal/
└── embedded/
    ├── engine.go          # Real implementation (//go:build !noembedded)
    └── engine_stub.go     # Returns ErrEmbeddedDisabled (//go:build noembedded)
```

### Clean Go Interface (`internal/embedded/engine.go`)
```go
package embedded

import "context"

type Config struct {
	DataDir   string // e.g., ".tret/engine"
	Ephemeral bool   // If true, uses os.MkdirTemp and deletes on Close()
}

type Instance struct {
	RESTAddr string // e.g., "http://127.0.0.1:54321"
	GRPCAddr string // e.g., "127.0.0.1:54322"
	closeFn  func(context.Context) error
}

// Start boots an in-process ZenBPM engine bound strictly to 127.0.0.1.
func Start(ctx context.Context, cfg Config) (*Instance, error)

// Close gracefully drains and stops the embedded engine.
func (i *Instance) Close(ctx context.Context) error
```

---

## 5. Step-by-Step Implementation Plan

### Step 1: Expose a Clean Entrypoint in `zenbpm`
* In `github.com/pbinitiative/zenbpm`, inspect `cmd/zenbpm/main.go` and move the engine initialization/shutdown wiring into an exported package (e.g., `pkg/zenbpm` with `New(cfg)` / `Start(ctx)` / `Shutdown(ctx)`).
* Ensure `zenbpm` accepts explicit `DataDir`, `HTTPAddr` (`127.0.0.1:0`), and `GRPCAddr` (`127.0.0.1:0`), and returns the actual bound listener addresses.

### Step 2: Implement `internal/embedded` in `tret`
* ZenBPM is already a dependency in `go.mod` (`github.com/pbinitiative/zenbpm v1.9.0`); no new module requirement is needed unless the embedded engine moves to a separate module.
* Implement `embedded.Start()` and `embedded.Close()` in `internal/embedded/engine.go`.
* Add `internal/embedded/engine_stub.go` (`//go:build noembedded`) so `tret server` can be compiled without engine dependencies.

### Step 3: Wire CLI Entrypoints (`cmd/tret`)
* **`tret` / `tret chat`:**
  * If `-engine` is **not** set and `engine_url` is empty in `config.yaml`, call `embedded.Start()`, pass `inst.RESTAddr` and `inst.GRPCAddr` into the existing client/worker setup, and `defer inst.Close()`.
  * If `-engine` **is** set, skip `embedded.Start()` and connect remotely as before.
* **`tret server`:**
  * Never calls `embedded.Start()`. Fails fast with a clear error message if no external `-engine` / `engine_url` is configured.

### Step 4: Update `config.example.yaml` & `.gitignore`
* `.tret/` is already in `.gitignore`; keep it there so local embedded engine state and journals are never accidentally committed.
* Document the zero-Docker default in `README.md`:
  ```bash
  go install github.com/triskill/tret@latest
  tret chat   # Starts embedded ZenBPM automatically — no Docker required
  ```

### Step 5: Verification Checklist
* [ ] Run `tret chat` with Docker completely stopped → verifies embedded boot, BPMN deployment, and tool execution.
* [ ] Run two `tret chat` sessions in two different directories simultaneously → verifies zero port or data-directory conflicts.
* [ ] Send `Ctrl-C` during a session → verifies clean `rqlite` shutdown with no corrupted state on next launch.
* [ ] Build with `go build -tags noembedded ./cmd/tret` → verifies `tret server` compiles cleanly without `zenbpm` engine dependencies.

