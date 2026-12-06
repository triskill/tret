package llm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/pbinitiative/zenbpm/pkg/zenclient"
	"github.com/pbinitiative/zenbpm/pkg/zenclient/proto"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"github.com/triskill/tret/pkg/artifacts"
	"github.com/triskill/tret/pkg/contract"
	"github.com/triskill/tret/pkg/journal"
	"github.com/triskill/tret/pkg/worker"
)

const JobType = "llm-call-v1"

// MaxCallDuration bounds one provider call. It is also the worker's longest
// runtime, which the job lock must outlast.
const MaxCallDuration = 120 * time.Second

// spillThreshold is the longest content the worker keeps inline in the job
// result. A longer answer is written to the artifact store once and referenced
// by its digest, so no provider answer can bloat an engine row without limit.
const spillThreshold = 32 * 1024

// errStore marks a failure of the artifact store: a technical fault which is
// worth another attempt, not a verdict on the provider or the answer.
var errStore = errors.New("artifact store failed")

// Worker serves trusted process definitions. Native tool definitions are sent
// to the provider but never executed. Endpoints and secrets remain server-owned.
type Worker struct {
	profiles map[string]Profile
	Client   *Client
	// Store receives provider answers longer than spillThreshold. A worker
	// without one keeps every answer inline in the job result.
	Store *artifacts.Store
	guard *journal.Guard
}

// NewWorker returns a worker for the given profiles. The guard makes a
// redelivery of a job repeat its result instead of calling the provider
// again; a worker without one calls the provider once per delivery.
func NewWorker(profiles map[string]Profile, guards ...*journal.Guard) *Worker {
	copy := make(map[string]Profile, len(profiles))
	for name, profile := range profiles {
		copy[name] = profile
	}
	var guard *journal.Guard
	if len(guards) > 0 {
		guard = guards[0]
	}
	return &Worker{profiles: copy, Client: NewClient(), guard: guard}
}

// failure and transient are the shared contract taxonomy: a Failure is a
// catchable BPMN error with zero scheduled retries (an unmatched one becomes
// an incident); a Transient spends one of the job's retries.
var (
	failure   = contract.Failure
	transient = contract.Transient
)

func validate(input Request) (*jsonschema.Schema, error) {
	if strings.TrimSpace(input.ModelProfile) == "" {
		return nil, fmt.Errorf("model_profile is required")
	}
	if len(input.Messages) == 0 {
		return nil, fmt.Errorf("messages must not be empty")
	}
	for i, m := range input.Messages {
		role, _ := m["role"].(string)
		switch role {
		case "system", "developer", "user", "assistant", "tool":
		default:
			return nil, fmt.Errorf("messages[%d]: invalid role", i)
		}
		content, exists := m["content"]
		if exists && content != nil {
			switch parts := content.(type) {
			case string:
			case []any:
				if len(parts) == 0 {
					return nil, fmt.Errorf("messages[%d]: empty content parts", i)
				}
				for _, rawPart := range parts {
					part, ok := rawPart.(map[string]any)
					if !ok {
						return nil, fmt.Errorf("messages[%d]: invalid content part", i)
					}
					switch part["type"] {
					case "text":
						if _, ok := part["text"].(string); !ok {
							return nil, fmt.Errorf("messages[%d]: text part requires text", i)
						}
					case "image_url":
						image, _ := part["image_url"].(map[string]any)
						location, _ := image["url"].(string)
						if strings.TrimSpace(location) == "" {
							return nil, fmt.Errorf("messages[%d]: image_url part requires url", i)
						}
					default:
						return nil, fmt.Errorf("messages[%d]: unsupported content part type", i)
					}
				}
			default:
				return nil, fmt.Errorf("messages[%d]: invalid content", i)
			}
		}
		if rawCalls, exists := m["tool_calls"]; exists {
			calls, ok := rawCalls.([]any)
			if role != "assistant" || !ok || len(calls) == 0 {
				return nil, fmt.Errorf("messages[%d]: invalid tool_calls", i)
			}
			for _, rawCall := range calls {
				call, ok := rawCall.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("messages[%d]: invalid tool call", i)
				}
				id, _ := call["id"].(string)
				function, _ := call["function"].(map[string]any)
				name, _ := function["name"].(string)
				arguments, argumentsOK := function["arguments"].(string)
				var argumentObject map[string]any
				if id == "" || call["type"] != "function" || name == "" || !argumentsOK || json.Unmarshal([]byte(arguments), &argumentObject) != nil || argumentObject == nil {
					return nil, fmt.Errorf("messages[%d]: invalid native function call", i)
				}
			}
		}
		if role == "tool" {
			if id, ok := m["tool_call_id"].(string); !ok || id == "" {
				return nil, fmt.Errorf("messages[%d]: tool_call_id required", i)
			}
		}
		if !exists || content == nil {
			if calls, ok := m["tool_calls"].([]any); role != "assistant" || !ok || len(calls) == 0 {
				return nil, fmt.Errorf("messages[%d]: content required", i)
			}
		}
	}
	for i, tool := range input.Tools {
		function, ok := tool["function"].(map[string]any)
		name, _ := function["name"].(string)
		if tool["type"] != "function" || !ok || strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("tools[%d]: function definition required", i)
		}
		if parameters, exists := function["parameters"]; exists {
			raw, err := json.Marshal(parameters)
			if err != nil {
				return nil, fmt.Errorf("tools[%d]: invalid parameters: %w", i, err)
			}
			if _, err := compileSchema(raw); err != nil {
				return nil, fmt.Errorf("tools[%d]: invalid parameters: %w", i, err)
			}
		}
	}
	if input.MaxTokens != nil && *input.MaxTokens <= 0 {
		return nil, fmt.Errorf("max_tokens must be positive")
	}
	if input.Temperature != nil && (*input.Temperature < 0 || *input.Temperature > 2) {
		return nil, fmt.Errorf("temperature must be between 0 and 2")
	}
	if len(input.OutputSchema) == 0 {
		return nil, nil
	}
	return compileSchema(input.OutputSchema)
}

// schemaCache remembers compiled schemas across jobs: the same output schema
// arrives with every job of the same process, and recompiling it per job is
// pure waste. Compiled schemas are safe for concurrent validation.
var schemaCache sync.Map // hex(sha256(raw)) -> *jsonschema.Schema

func compileSchema(raw json.RawMessage) (*jsonschema.Schema, error) {
	var shape any
	if err := json.Unmarshal(raw, &shape); err != nil {
		return nil, err
	}
	switch shape.(type) {
	case map[string]any, bool:
	default:
		return nil, fmt.Errorf("schema must be an object or boolean")
	}
	sum := sha256.Sum256(raw)
	key := hex.EncodeToString(sum[:])
	if cached, ok := schemaCache.Load(key); ok {
		return cached.(*jsonschema.Schema), nil
	}
	compiler := jsonschema.NewCompiler()
	compiler.LoadURL = func(string) (io.ReadCloser, error) { return nil, fmt.Errorf("external schema loading is disabled") }
	if err := compiler.AddResource("urn:tret:output", bytes.NewReader(raw)); err != nil {
		return nil, err
	}
	compiled, err := compiler.Compile("urn:tret:output")
	if err != nil {
		return nil, err
	}
	schemaCache.Store(key, compiled)
	return compiled, nil
}

// providerFailure maps a failed call to a worker error. A provider which is
// busy, which failed on its own side, or which was not reached at all is
// worth another attempt and spends a retry of the job. A provider which
// refused the request, or answered something unusable, is a BPMN error the
// process can catch.
func providerFailure(err error) (map[string]any, *zenclient.WorkerError) {
	var providerErr *ProviderError
	if errors.As(err, &providerErr) {
		if providerErr.Retryable() {
			return transient(err)
		}
		switch providerErr.Status {
		case http.StatusUnauthorized, http.StatusForbidden:
			return failure("provider_auth", err)
		}
		return failure("provider_error", err)
	}
	return failure("provider_error", err)
}

// invalidOutput reports an answer which does not match the schema the
// process asked for. It is a BPMN error, not a technical failure.
type invalidOutput struct{ err error }

func (e *invalidOutput) Error() string { return e.err.Error() }

func (e *invalidOutput) Unwrap() error { return e.err }

func (w *Worker) Handle(ctx context.Context, job *proto.WaitingJob) (map[string]any, *zenclient.WorkerError) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(job.GetInputVariables(), &envelope); err != nil {
		return failure("invalid_input", err)
	}
	raw, ok := envelope["llm_request"]
	if !ok {
		return failure("invalid_input", fmt.Errorf("llm_request is required"))
	}
	var input Request
	if err := contract.DecodeStrict(raw, &input); err != nil {
		return failure("invalid_input", err)
	}
	schema, err := validate(input)
	if err != nil {
		return failure("invalid_input", err)
	}
	profile, ok := w.profiles[input.ModelProfile]
	if !ok {
		return failure("invalid_input", fmt.Errorf("unknown model_profile %q", input.ModelProfile))
	}
	endpoint, err := url.Parse(profile.BaseURL)
	if err != nil || endpoint.Host == "" || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || strings.TrimSpace(profile.Model) == "" {
		return failure("invalid_input", fmt.Errorf("invalid server model profile %q", input.ModelProfile))
	}
	// The call is the step. The journal makes a redelivery of the job repeat
	// its result instead of calling the provider a second time.
	out, err := w.guard.Do(ctx, journal.Key{JobKey: job.GetKey()}, func() (map[string]any, error) {
		return w.call(ctx, profile, input, schema)
	})
	if err != nil {
		if errors.Is(err, journal.ErrHeld) {
			// Another worker is running the step: let the engine hand the
			// job out again instead of calling the provider twice.
			return transient(err)
		}
		if errors.Is(err, errStore) {
			// The store is a local disk problem: worth another attempt,
			// not a verdict on the provider or the answer.
			return transient(err)
		}
		var invalid *invalidOutput
		if errors.As(err, &invalid) {
			return failure("invalid_output", err)
		}
		return providerFailure(err)
	}
	return out, nil
}

// call makes one provider call and turns the answer into the result of the
// job.
func (w *Worker) call(ctx context.Context, profile Profile, input Request, schema *jsonschema.Schema) (map[string]any, error) {
	// The provider call must not die with the job stream: the engine
	// redelivers the job after a reconnect, and an interrupted call is a
	// paid-for call whose answer is thrown away.
	callCtx, cancel := worker.Detach(ctx, MaxCallDuration)
	defer cancel()
	started := time.Now()
	result, err := w.Client.Complete(callCtx, profile, input)
	if err != nil {
		return nil, err
	}
	slog.Info("provider call", "model", profile.Model, "duration_ms", time.Since(started).Milliseconds(), "finish_reason", result.FinishReason, "usage", result.Usage, "request_id", result.RequestID)
	if schema != nil {
		if result.FinishReason == "length" || result.FinishReason == "content_filter" {
			return nil, &invalidOutput{fmt.Errorf("structured completion ended with %s", result.FinishReason)}
		}
		var value any
		if err := json.Unmarshal([]byte(result.Content), &value); err != nil {
			return nil, &invalidOutput{fmt.Errorf("completion is not JSON: %w", err)}
		}
		if err := schema.Validate(value); err != nil {
			return nil, &invalidOutput{fmt.Errorf("completion does not match output_schema: %w", err)}
		}
		result.StructuredOutput = value
	}
	// Return JSON-native variables, not Go structs, for both direct callers and
	// the engine's variable encoder.
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, &invalidOutput{err}
	}
	var value map[string]any
	if err := json.Unmarshal(encoded, &value); err != nil {
		return nil, &invalidOutput{err}
	}
	if schema != nil {
		value["structured_output"] = result.StructuredOutput
	}
	if err := w.spill(callCtx, value); err != nil {
		return nil, err
	}
	return map[string]any{"llm_result": value}, nil
}

// spill moves an answer longer than the threshold into the artifact store. The
// inline content becomes a bounded preview, the digest arrives as content_ref,
// and structured_output is dropped: it is the same bytes parsed a second time,
// and keeping it would leave the row unbounded. A consumer which needs the
// full answer fetches content_ref from the store.
func (w *Worker) spill(ctx context.Context, value map[string]any) error {
	if w.Store == nil {
		return nil
	}
	content, _ := value["content"].(string)
	if len(content) <= spillThreshold {
		return nil
	}
	ref, err := w.Store.Put(ctx, []byte(content))
	if err != nil {
		return fmt.Errorf("%w: %w", errStore, err)
	}
	value["content"] = strings.ToValidUTF8(content[:spillThreshold], "")
	value["content_ref"] = ref
	delete(value, "structured_output")
	return nil
}
