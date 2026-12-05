# RFC: Multi-Mode OpenAI-Compatible LLM Worker (`llm-call-v2`) & Artifact Store

## 1. Objective
Evolve `llm-call-v1` into a multi-mode, multi-provider LLM job worker built around the OpenAI API specification (supporting native OpenAI as well as compatible providers such as OpenRouter, Gemini, MiniMax, vLLM, and Ollama), while strictly preserving `tret`’s core architectural invariant:

> **ZenBPM owns all process state, routing, and history; workers remain stateless, deterministic, and idempotent.**

This design achieves three concrete goals:
1. **Smooth Stateful Chat Without KV-Cache Recalculation:** Supports OpenAI’s `/v1/responses` endpoint using immutable `previous_response_id` chaining so the provider keeps the KV cache hot across turns without resending the full history.
2. **Multi-Provider Switching Within a Single BPMN Process:** Resolves credentials, endpoint URLs, and API modes per job via server-side `model_profile` definitions—allowing a single BPMN workflow to route different steps to OpenAI, Gemini, OpenRouter, MiniMax, or local models seamlessly.
3. **Eliminating the 128 KiB Process Variable Limit (Output Spill):** Introduces an immutable, content-addressed `ArtifactStore` (`file://` for local use, `s3://` for clusters) to store full transcripts and large outputs safely outside ZenBPM variables.

*(Note: Dedicated fast-routing / System One workers—such as Jev—are intentionally out of scope for this RFC and will be implemented as separate job workers.)*

---

## 2. Core Principles & Guarantees

* **Zero Split-Brain State:** Workers maintain no local session databases or mutable thread maps. All loop counters, retries (`tret resolve`), and branching remain inside the BPMN process.
* **Idempotent Retries Under At-Least-Once Delivery:**
  * In `responses` mode, `previous_response_id` acts as an immutable tree pointer. If a BPMN task fails and retries, re-sending the same `previous_response_id` + input produces a clean, duplicate-free retry.
  * In `chat` mode, `transcript_ref` points to an immutable SHA-256 blob (`artifact://sha256/<hex>`). Retries read the exact same input snapshot and write the exact same content-addressed output.
* **Seamless Mid-Process Provider Switching:** Even when a step runs in `responses` mode, the worker still records the canonical turn history into `ArtifactStore` (`transcript_ref`). If a subsequent BPMN gateway routes the workflow to a different `model_profile` (e.g., switching from OpenAI `responses` to Gemini or MiniMax `chat`), the worker automatically hydrates the full history from `transcript_ref` and continues without losing context.

---

## 3. Execution Modes

| Mode | Endpoint | How Context & KV Cache Work | Best Used For |
| :--- | :--- | :--- | :--- |
| **`responses`** | `POST /v1/responses` | Sends only the new turn input + `previous_response_id`. Provider preserves KV cache server-side ($O(1)$ prefill). | Native OpenAI multi-turn agent loops, hosted tools, and reasoning models. |
| **`chat`** | `POST /v1/chat/completions` | Sends full message history (inline or hydrated from `transcript_ref`). Relies on provider automatic prefix caching. | OpenRouter, Gemini, MiniMax, Ollama, vLLM, and single-turn prompts. |

* **Mode Resolution Order:** Explicit `mode` in the job input overrides the profile default; otherwise, the worker uses `api_mode` from `model_profile` (defaulting to `chat` for backward compatibility with `llm-call-v1`).

---

## 4. Content-Addressed `ArtifactStore`

### Backends
* **`file` (Default for Local Machines):** Stores immutable blobs at `<dir>/sha256/<prefix>/<hash>` using temp-file + atomic `os.Rename()` so concurrent readers never observe partial writes.
* **`s3` (Multi-Node / High-Traffic Clusters):** Stores immutable blobs in any S3-compatible object store (AWS S3, Cloudflare R2, MinIO, Garage) under `sha256/<hash>`.

### Go Interface (`pkg/artifacts`)
```go
package artifact

import "context"

// Store provides immutable, content-addressed blob storage.
type Store interface {
	// Put writes data idempotently and returns a canonical URI ("artifact://sha256/<hex>").
	Put(ctx context.Context, data []byte) (uri string, err error)

	// Get retrieves the exact immutable bytes for a canonical artifact URI.
	Get(ctx context.Context, uri string) ([]byte, error)
}
```

---

## 5. Configuration (`config.yaml`)

Each `model_profile` encapsulates endpoint URL, credentials, default protocol mode, and provider capability flags. `${VAR}` placeholders in `api_key` values are expanded from the environment by the config loader — **new behaviour: the loader must add env expansion (`os.ExpandEnv` on string values), it does not do this today**:

```yaml
artifacts:
  backend: file
  dir: ./data/artifacts
  spill_threshold_bytes: 32768 # Spill payloads > 32 KiB to ArtifactStore

  # Cluster / High-Traffic S3 option:
  # backend: s3
  # bucket: tret-artifacts
  # region: us-east-1
  # endpoint: http://localhost:9000

model_profiles:
  openai-main:
    api_base: https://api.openai.com/v1
    api_key: ${OPENAI_API_KEY}
    model: gpt-5.4
    api_mode: responses
    strict_json_schema: true

  gemini-flash:
    api_base: https://generativelanguage.googleapis.com/v1beta/openai
    api_key: ${GEMINI_API_KEY}
    model: gemini-2.5-flash
    api_mode: chat
    strict_json_schema: true

  openrouter-claude:
    api_base: https://openrouter.ai/api/v1
    api_key: ${OPENROUTER_API_KEY}
    model: anthropic/claude-sonnet-4.6
    api_mode: chat
    strict_json_schema: false

  minimax:
    api_base: https://api.minimax.io/v1
    api_key: ${MINIMAX_API_KEY}
    model: MiniMax-M2.5
    api_mode: chat
    strict_json_schema: false

  local-vllm:
    api_base: http://localhost:8000/v1
    api_key: dummy
    model: Qwen/Qwen2.5-Coder-32B-Instruct
    api_mode: chat
    strict_json_schema: true
```

---

## 6. Job Variable Contracts (`llm-call-v2`)

### Input Variables (`llm_request`)
```json
{
  "model_profile": "openai-main",
  "mode": "responses",
  "previous_response_id": "resp_01abc123...",
  "transcript_ref": "artifact://sha256/9f86d081884c7d659a2feaa0c55ad015...",
  "instructions": "You are a concise Go code reviewer.",
  "messages": [
    {
      "role": "user",
      "content": "Check internal/worker/llm.go for race conditions."
    }
  ],
  "structured_output": {
    "name": "review_result",
    "schema": {}
  }
}
```

### Output Variables (`llm_response`)
```json
{
  "content": "No race conditions found...",
  "structured_output": {},
  "response_id": "resp_02def456...",
  "provider_profile": "openai-main",
  "transcript_ref": "artifact://sha256/4b227777d4dd1fc61c6f884f48641d02...",
  "output_ref": "",
  "usage": {
    "prompt_tokens": 1240,
    "cached_tokens": 1024,
    "completion_tokens": 180
  }
}
```

### Fallback & Provider-Switch Rules
1. **Provider Change Detected:** If `previous_response_id` belongs to a different `model_profile` (tracked via `provider_profile`), the worker ignores `previous_response_id`, hydrates history from `transcript_ref`, and executes in `chat` mode (or starts a fresh `responses` chain).
2. **Expired `previous_response_id` (HTTP 404/400):** If the remote provider has evicted the cached response state, the worker automatically falls back to `transcript_ref` hydration so the BPMN process never crashes due to remote cache TTL expiration.

---

## 7. Implementation Roadmap

1. **Phase 1 — `ArtifactStore` (`pkg/artifacts`):**
   * Implement `Store` interface with atomic `FileStore` (`file://`) and `S3Store` (`s3://`).
2. **Phase 2 — Profile & Schema Extension:**
   * Add `api_mode` and `strict_json_schema` to `model_profile` in `config.yaml`; extend `llm_request` and `llm_response` structs while maintaining 100% compatibility with `llm-call-v1`.
   * Add `${VAR}` environment expansion to the config loader (`internal/config`); today it expands nothing.
3. **Phase 3 — Dual-Mode Execution (`responses` + `chat`):**
   * Implement `/v1/responses` handler (passing `instructions` + `previous_response_id`) alongside `/v1/chat/completions` handler using `openai-go`.
4. **Phase 4 — Cross-Provider Hydration & Output Spill:**
   * Wire automatic `transcript_ref` persistence on every turn, automatic fallback when switching providers mid-workflow, and spill-to-artifact for outputs exceeding `spill_threshold_bytes`.
5. **Phase 5 — Embedded Chat & Multi-Provider Example:**
   * Update the embedded terminal chat BPMN loop to use `response_id` / `transcript_ref` chaining, and add an example BPMN workflow demonstrating multi-provider routing in a single process.

