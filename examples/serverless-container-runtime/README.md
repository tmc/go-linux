# A serverless container runtime, with Next.js apps a model builds

Say what app you want. A coding model writes it as a Next.js page, and the
runtime builds and serves it in an isolated Linux machine in the same Go
process. Ask for a change, and the model writes the app again while keeping its
SQLite data in `/data`.

All of it is one `go run`: no Docker, no daemon, no root, no Node.js on the
host. By default the model runs locally via
[go-llama](https://github.com/goccy/go-llama) (llama.cpp translated to Go), or
you can point the runtime at any OpenAI-compatible `/chat/completions` API
(OpenAI, Gemini OpenAI-compat, Anthropic proxy, local Ollama, vLLM).

## Quick start

With the default local `go-llama` model:

```sh
go run . fetch-model   # once: Qwen2.5-Coder-1.5B-Instruct from Hugging Face, 1.9 GB
go run . serve         # then open http://localhost:8080/
```

With an OpenAI-compatible API (no local GGUF download required):

```sh
# Local Ollama
go run . serve -llm-url http://localhost:11434/v1 -llm-model qwen2.5-coder:7b

# OpenAI / Gemini OpenAI-compat / proxy (API key via -llm-key, LLM_API_KEY, or OPENAI_API_KEY)
OPENAI_API_KEY=... go run . serve -llm-url https://api.openai.com/v1 -llm-model gpt-4o-mini
```

The first `serve` installs Next.js 16 and React 19 with npm in a machine that
may reach the npm registry and nothing else (about two minutes). Each app is at
`http://ID.localhost:8080/`. Browsers and curl resolve any name under
`localhost` to this host; elsewhere, send the name in the `Host` header.

On an arm64 host (Linux or macOS) machines run with go-linux's `BasicBlockJIT`,
which translates guest code to native code (`next build` takes about 55 s with
it and 100 s without). `-jit=false` disables the JIT.

## V2 architecture and improvements

Compared to the initial single-VM snapshot-per-write design (PR #20), v2 adds:

- **Externalized quota-bounded `/data` (`HostDir` + `SetQuota`).** Each app's
  `/data` directory is mounted as an uncached `linux.HostDir` bounded by
  `-data-quota` (default 64 MiB; exceeding the quota returns `ENOSPC`).
  Mutating requests (`POST`, `PUT`, `PATCH`, `DELETE`) persist directly to
  `/data` instead of pausing the VM to write a ~170 MiB full-VM snapshot on
  every request. Generation metadata and data backups remain atomic on deploy.
- **Immutable deployment snapshot + `PrepareCoW` + warm `Reset()` pool (`pool.go`).**
  After warmup, the runtime captures one immutable deployment snapshot and
  prepares it with `PrepareCoW()`. Requests are served by a warm `machinePool`
  (`-pool-size`, default 2; `-max-concurrency`, default 4) that supports
  concurrent CoW fan-out across cloned machines and recycles or rolls back
  machines in place via `Machine.Reset()` (reusing the `BasicBlockJIT` arena
  and `T0` slots) instead of cold-restoring from disk on every wake or error.
- **Multi-tenant isolation and resource bounds:**
  - **Numeric `UID:GID` execution.** Each app runs as an unprivileged
    numeric `UID:GID` (`1000:1000`, matching go-linux's 9P `DefaultOwner`)
    without needing `/etc/passwd` or `/etc/group`, with `<space>/data`
    restricted to `0700` on the host.
  - **Per-request CPU step budget (`-step-limit`).** Uses `linux.Limits.StepLimit`
    so runaway guest loops abort cleanly with `ErrStepLimit` and trigger a clean
    `Machine.Reset()`.
  - **Optional allowlisted egress (`-egress-allow`).** Apps have no network by
    default; passing comma-separated hosts enables allowlisted egress via
    go-linux's `net.Allow`.
- **Incremental `.next/cache` `HostDir`.** Each app mounts a quota-bounded
  `HostDir` at `/app/.next/cache` (`-build-cache-quota`, default 128 MiB)
  during `next build` so repeated edits reuse the Next.js build cache.
- **Pluggable OpenAI-compatible LLM backend (`coder_api.go`).** Uses only the
  Go standard library (`net/http`, `encoding/json`) with zero new external
  dependencies. Supports Bearer auth, context cancellation, structured HTTP
  error reporting, code-fence extraction matching `coder.go`, and forwarding
  build-failure diagnostics back to the model on retry. Falls back to local
  `go-llama` when `-llm-url` / `LLM_BASE_URL` / `OPENAI_BASE_URL` is unset.
- **Host-served static files & shared read-only toolchain.** `/_next/static`
  assets are served directly from the host (~1 ms) without waking a machine,
  and the shared 340 MB `node_modules` directory is mounted read-only.

## CLI flags (`serve`)

| Flag | Default | Description |
| --- | --- | --- |
| `-addr` | `127.0.0.1:8080` | Address to serve the console and apps |
| `-data` | `data` | Directory where app state and toolchain are stored |
| `-model` | `models/qwen2.5-coder-1.5b-instruct-q8_0.gguf` | Local GGUF model path (used when `-llm-url` is unset) |
| `-idle` | `5s` | How long an app's machine pool stays warm after its last request |
| `-model-idle` | `5m` | How long the local `go-llama` model stays loaded after a build |
| `-jit` | `true` on arm64 | Enable go-linux `BasicBlockJIT` |
| `-data-quota` | `67108864` (64 MiB) | Per-app `/data` `HostDir` quota in bytes (negative disables) |
| `-build-cache-quota` | `134217728` (128 MiB) | Per-app `/app/.next/cache` `HostDir` quota in bytes (negative disables) |
| `-pool-size` | `2` | Warm CoW machines kept per active app |
| `-max-concurrency` | `4` | Maximum concurrent CoW machines per app |
| `-step-limit` | `0` (unlimited) | Per-request guest CPU step budget (`linux.Limits.StepLimit`) |
| `-egress-allow` | `""` (no network) | Comma-separated allowlisted egress hosts (`net.Allow`) |
| `-llm-url` | `""` | OpenAI-compatible `/chat/completions` base URL (env: `LLM_BASE_URL`, `OPENAI_BASE_URL`) |
| `-llm-model` | `""` | Model name for the API backend (env: `LLM_MODEL`, `OPENAI_MODEL`) |
| `-llm-key` | `""` | Bearer API key (env: `LLM_API_KEY`, `OPENAI_API_KEY`) |

## Benchmarks

Warm `PrepareCoW` + `Machine.Reset()` cycle vs cold `Restore` (`BenchmarkV2CoWResetVsColdRestore`, Apple M4 Max, `darwin/arm64`):

| Benchmark | Time / op | Bytes / op | Allocs / op |
| --- | ---: | ---: | ---: |
| `CoW_Reset-16` | `3.97 ms` | `20,953 B` | `372` |
| `Cold_Restore-16` | `15.18 ms` | `7,640,726 B` | `23,040` |

`PrepareCoW` + `Reset()` is **3.8× faster**, allocates **365× fewer bytes** (`B/op`), and performs **62× fewer allocations** (`allocs/op`) than cold restore.

Baseline Next.js lifecycle timings (Apple M5, `darwin/arm64`, `BasicBlockJIT`):

| Operation | Typical time |
| --- | ---: |
| `npm install` of the toolchain (once) | ~100 s |
| `next build` of an app (cold) | ~55 s |
| `next start` until ready | ~3.5 s |
| Static asset from host (`/_next/static`) | ~1 ms |

## What the model does

The model writes one file, `app/page.jsx`: a Next.js 16 / React 19 server
component that reads its data from SQLite (`node:sqlite`, `/data/app.db`) and
mutates it in server actions (`"use server"` + `revalidatePath("/")`).

It is given one example page (a reading list in `coder.go`) to adapt. When a
build or startup check fails, the builder appends the failed output and build
diagnostic to the conversation and asks the model to fix `app/page.jsx` (up to
3 attempts).

- **Local `go-llama` (default):** `go run . fetch-model` downloads
  [Qwen2.5-Coder-1.5B-Instruct](https://huggingface.co/Qwen/Qwen2.5-Coder-1.5B-Instruct-GGUF)
  (Apache 2.0, Q8_0, SHA-256 verified). It loads lazily on first build and
  unloads after `-model-idle`.
- **OpenAI-compatible API (`coder_api.go`):** Set `-llm-url` and `-llm-model`
  (or `LLM_BASE_URL` / `OPENAI_BASE_URL` and `LLM_MODEL` / `OPENAI_MODEL`).
  Works with OpenAI, Gemini's OpenAI-compatible endpoint, Anthropic proxies,
  Ollama, and vLLM.

## Files

| File | Purpose |
| --- | --- |
| `main.go` | `fetch-model` and `serve` CLI commands and flag wiring |
| `toolchain.go` | One-time `npm install` of Next.js and React for all apps |
| `runtime.go` | On-disk spaces, runtime options, unprivileged numeric `UID:GID`, egress validation, idle reaping |
| `pool.go` | Immutable `PrepareCoW` snapshot + warm `Machine.Reset()` concurrency pool |
| `space.go` | Per-app lifecycle: externalized `/data` `HostDir`, proxy, deploy on fork |
| `app.go` | Building, starting, and probing an app in a machine |
| `static.go` | Serving `/_next/static` directly from the host |
| `builder.go` | Build queue, incremental `.next/cache` mount, and retry loop |
| `coder.go` | Local `go-llama` coder, system prompt, example page, and `codeBlock` |
| `coder_api.go` | `Coder` interface and stdlib-only OpenAI-compatible `APICoder` backend |
| `coder_api_test.go` | Table-driven `httptest` suite for `APICoder` |
| `runtime_v2_test.go` | Fast real-guest (`alpine.erofs`) v2 isolation/pool tests and benchmarks |
| `console.go`, `console.html` | Web console |

## Tests

Fast v2 runtime, isolation, and API coder tests (no LLM or `npm install` needed):

```sh
go test -v -race -count=1 -run 'TestV2|TestCoderAPI' .
go test -bench=BenchmarkV2 -benchmem -count=1 -run=^$ .
```

Full end-to-end Next.js runtime tests (downloads/installs toolchain on first run):

```sh
go test -timeout 30m .
```

## License

This example is under go-linux's MIT license. Every program built with go-linux
carries the Linux kernel, under the GPL-2.0: see go-linux's README. The model,
Next.js, and React are not part of the example; they are downloaded under their
own licenses.
