package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pbinitiative/zenbpm/pkg/zenclient"
	"github.com/pbinitiative/zenbpm/pkg/zenclient/proto"
	"github.com/triskill/tret/pkg/artifacts"
	"github.com/triskill/tret/pkg/journal"
)

var _ zenclient.WorkerFunc = NewWorker(nil).Handle

func runInput(t *testing.T, w *Worker, input map[string]any) (map[string]any, *zenclient.WorkerError) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"llm_request": input})
	if err != nil {
		t.Fatal(err)
	}
	return w.Handle(context.Background(), &proto.WaitingJob{InputVariables: b})
}
func basicInput() map[string]any {
	return map[string]any{"model_profile": "default", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
}
func fixture(t *testing.T, body string, status int, check func(map[string]any)) *Worker {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("request path/auth = %s/%s", r.URL.Path, r.Header.Get("Authorization"))
		}
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if check != nil {
			check(request)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return NewWorker(map[string]Profile{"default": {BaseURL: srv.URL + "/v1/", Model: "server-model", APIKey: "secret"}})
}
func TestWorkerOneCallNoTools(t *testing.T) {
	calls := 0
	worker := fixture(t, `{"id":"completion-1","model":"actual","choices":[{"message":{"content":"hello"},"finish_reason":"stop"}],"usage":{"total_tokens":3}}`, 200, func(req map[string]any) {
		calls++
		if _, ok := req["tools"]; ok {
			t.Error("default request offers tools")
		}
		if req["model"] != "server-model" {
			t.Errorf("request = %#v", req)
		}
	})
	output, err := runInput(t, worker, basicInput())
	if err != nil {
		t.Fatal(err)
	}
	result := output["llm_result"].(map[string]any)
	if calls != 1 || result["content"] != "hello" || result["model"] != "actual" || result["request_id"] != "completion-1" || result["finish_reason"] != "stop" {
		t.Fatalf("calls=%d result=%#v", calls, result)
	}
	if _, ok := result["structured_output"]; ok {
		t.Fatal("unrequested structured output")
	}
	if len(result["tool_calls"].([]any)) != 0 {
		t.Fatal(result)
	}
}
func TestWorkerNativeToolsAndMessages(t *testing.T) {
	worker := fixture(t, `{"choices":[{"message":{"content":null,"tool_calls":[{"id":"next-id","type":"function","function":{"name":"search","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`, 200, func(req map[string]any) {
		messages := req["messages"].([]any)
		if messages[1].(map[string]any)["tool_call_id"] != "previous-id" {
			t.Fatal(messages)
		}
		previous := messages[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
		if previous["id"] != "previous-id" {
			t.Fatal(previous)
		}
		if len(req["tools"].([]any)) != 1 {
			t.Fatal(req)
		}
	})
	input := basicInput()
	input["messages"] = []any{map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": "previous-id", "type": "function", "function": map[string]any{"name": "search", "arguments": "{}"}}}}, map[string]any{"role": "tool", "tool_call_id": "previous-id", "content": "found"}}
	input["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "search", "parameters": map[string]any{"type": "object"}}}}
	output, err := runInput(t, worker, input)
	if err != nil {
		t.Fatal(err)
	}
	call := output["llm_result"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if call["id"] != "next-id" || call["function"].(map[string]any)["arguments"] != "{}" {
		t.Fatal(call)
	}
}
func TestWorkerSchemaValidation(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"approved": map[string]any{"type": "boolean"}}, "required": []string{"approved"}, "additionalProperties": false}
	for _, tc := range []struct{ name, content, code string }{
		{"valid", `{"approved":true}`, ""}, {"type", `{"approved":"true"}`, "invalid_output"}, {"missing", `{}`, "invalid_output"}, {"extra", `{"approved":true,"extra":1}`, "invalid_output"}, {"non-json", `not json`, "invalid_output"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": tc.content}}}})
			worker := fixture(t, string(b), 200, func(req map[string]any) {
				if req["response_format"].(map[string]any)["type"] != "json_schema" {
					t.Fatal(req)
				}
			})
			input := basicInput()
			input["output_schema"] = schema
			output, err := runInput(t, worker, input)
			if tc.code != "" {
				assertCode(t, err, tc.code)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if output["llm_result"].(map[string]any)["structured_output"].(map[string]any)["approved"] != true {
				t.Fatal(output)
			}
		})
	}
}
func assertCode(t *testing.T, err *zenclient.WorkerError, code string) {
	t.Helper()
	if err == nil || err.ErrorCode != code || err.Retries == nil || *err.Retries != 0 {
		t.Fatalf("expected %s with zero retries; got %#v", code, err)
	}
}
func TestInvalidInputBeforeNetwork(t *testing.T) {
	worker := fixture(t, `{}`, 200, func(map[string]any) { t.Error("invalid input made a network request") })
	for _, mutate := range []func(map[string]any){
		func(i map[string]any) { delete(i, "messages") }, func(i map[string]any) { i["model_profile"] = "unknown" }, func(i map[string]any) { i["base_url"] = "https://evil.invalid" }, func(i map[string]any) { i["max_tokens"] = -1 }, func(i map[string]any) { i["max_tokens"] = 1.5 }, func(i map[string]any) { i["temperature"] = 3 }, func(i map[string]any) { i["messages"] = []any{map[string]any{"role": "tool", "content": "x"}} }, func(i map[string]any) { i["tools"] = []any{map[string]any{"type": "unknown"}} }, func(i map[string]any) { i["output_schema"] = map[string]any{"type": "nonsense"} }, func(i map[string]any) { i["output_schema"] = map[string]any{"$ref": "https://example.invalid/schema"} },
	} {
		input := basicInput()
		mutate(input)
		_, err := runInput(t, worker, input)
		assertCode(t, err, "invalid_input")
	}
}

// A provider which is busy, or which failed on its own side, is worth
// another attempt: the failure carries no error code, so the engine spends
// one of the job's retries and the task definition's backoff applies.
func TestProviderErrorsAreRetryable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"busy", 429, `slow down`},
		{"server error", 500, `secret provider detail`},
		{"gateway error", 502, `bad gateway`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker := fixture(t, tc.body, tc.status, nil)
			_, err := runInput(t, worker, basicInput())
			if err == nil {
				t.Fatal("expected a failure")
			}
			if err.ErrorCode != "" {
				t.Fatalf("expected a failure without an error code, got %q", err.ErrorCode)
			}
			if err.Retries != nil {
				t.Fatalf("expected the engine to spend a retry, got %v", *err.Retries)
			}
			if strings.Contains(err.Error(), "secret provider detail") {
				t.Fatal("provider body leaked")
			}
		})
	}
}

// A call which never reached the provider is worth another attempt too.
func TestTransportFailureIsRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	address := srv.URL
	srv.Close()
	worker := NewWorker(map[string]Profile{"default": {BaseURL: address, Model: "server-model"}})
	_, err := runInput(t, worker, basicInput())
	if err == nil || err.ErrorCode != "" || err.Retries != nil {
		t.Fatalf("expected a retryable failure, got %#v", err)
	}
}

// A request the provider refused, or an answer it could not use, is a BPMN
// error the process can catch.
func TestProviderErrorsAreTerminal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		code   string
	}{
		{"refused", 400, `bad request`, "provider_error"},
		{"unauthorized", 401, `no key`, "provider_auth"},
		{"forbidden", 403, `no key`, "provider_auth"},
		{"not json", 200, `not json`, "provider_error"},
		{"no choices", 200, `{"choices":[]}`, "provider_error"},
		{"no message", 200, `{"choices":[{}]}`, "provider_error"},
		{"empty message", 200, `{"choices":[{"message":{}}]}`, "provider_error"},
		{"null content", 200, `{"choices":[{"message":{"content":null}}]}`, "provider_error"},
		{"too large", 200, strings.Repeat("x", maxResponseBytes+1), "provider_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker := fixture(t, tc.body, tc.status, nil)
			_, err := runInput(t, worker, basicInput())
			assertCode(t, err, tc.code)
		})
	}
}

func TestStructuredOutputRejectsIncompleteFinish(t *testing.T) {
	for _, reason := range []string{"length", "content_filter"} {
		t.Run(reason, func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": "{}"}, "finish_reason": reason}}})
			worker := fixture(t, string(body), 200, nil)
			input := basicInput()
			input["output_schema"] = map[string]any{"type": "object"}
			_, err := runInput(t, worker, input)
			assertCode(t, err, "invalid_output")
		})
	}
}

func TestNativeShapesValidatedBeforeNetwork(t *testing.T) {
	worker := fixture(t, `{}`, 200, func(map[string]any) { t.Error("malformed native shape reached provider") })
	for _, message := range []map[string]any{
		{"role": "user", "content": []any{7}},
		{"role": "user", "content": []any{map[string]any{"type": "text", "text": 7}}},
		{"role": "user", "content": []any{map[string]any{"type": "image_url", "image_url": map[string]any{}}}},
		{"role": "assistant", "tool_calls": []any{7}},
		{"role": "assistant", "tool_calls": []any{map[string]any{"id": "x", "type": "function", "function": map[string]any{"name": "f", "arguments": 7}}}},
		{"role": "assistant", "tool_calls": []any{map[string]any{"id": "x", "type": "function", "function": map[string]any{"name": "f", "arguments": "[]"}}}},
	} {
		input := basicInput()
		input["messages"] = []any{message}
		_, err := runInput(t, worker, input)
		assertCode(t, err, "invalid_input")
	}
	for _, parameters := range []any{7, nil, []any{}, map[string]any{"type": "bogus"}, map[string]any{"$ref": "https://example.invalid/schema"}} {
		input := basicInput()
		input["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "f", "parameters": parameters}}}
		_, err := runInput(t, worker, input)
		assertCode(t, err, "invalid_input")
	}
}

func TestNativeContentPartsAndBooleanToolSchema(t *testing.T) {
	calls := 0
	worker := fixture(t, `{"choices":[{"message":{"content":"ok"}}]}`, 200, func(request map[string]any) {
		calls++
		parts := request["messages"].([]any)[0].(map[string]any)["content"].([]any)
		if len(parts) != 2 || parts[1].(map[string]any)["image_url"].(map[string]any)["url"] != "data:image/png;base64,AA==" {
			t.Fatal(parts)
		}
	})
	input := basicInput()
	input["messages"] = []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "inspect"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AA=="}}}}}
	input["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": "f", "parameters": true}}}
	if _, err := runInput(t, worker, input); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}

// A job the engine hands out again must repeat its result, not call the
// provider a second time. The journal is keyed on the engine job key.
func TestRedeliveryRepeatsTheResult(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		calls++
		io.WriteString(w, `{"choices":[{"message":{"content":"hello"}}]}`)
	}))
	defer srv.Close()
	guard := journal.NewGuard(journal.NewMemory(), "worker-a", time.Minute)
	worker := NewWorker(map[string]Profile{"default": {BaseURL: srv.URL, Model: "server-model"}}, guard)
	raw, err := json.Marshal(map[string]any{"llm_request": basicInput()})
	if err != nil {
		t.Fatal(err)
	}
	key := int64(4242)
	job := &proto.WaitingJob{InputVariables: raw, Key: &key}
	first, workerErr := worker.Handle(context.Background(), job)
	if workerErr != nil {
		t.Fatal(workerErr)
	}
	second, workerErr := worker.Handle(context.Background(), job)
	if workerErr != nil {
		t.Fatal(workerErr)
	}
	if calls != 1 {
		t.Fatalf("the provider was called %d times", calls)
	}
	firstContent := first["llm_result"].(map[string]any)["content"]
	secondContent := second["llm_result"].(map[string]any)["content"]
	if firstContent != "hello" || secondContent != "hello" {
		t.Fatalf("first=%v second=%v", first, second)
	}
}

// Another job is another step: it calls the provider again.
func TestJournalKeysOnTheJobKey(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		calls++
		io.WriteString(w, `{"choices":[{"message":{"content":"hello"}}]}`)
	}))
	defer srv.Close()
	guard := journal.NewGuard(journal.NewMemory(), "worker-a", time.Minute)
	worker := NewWorker(map[string]Profile{"default": {BaseURL: srv.URL, Model: "server-model"}}, guard)
	raw, err := json.Marshal(map[string]any{"llm_request": basicInput()})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []int64{1, 2} {
		k := key
		if _, err := worker.Handle(context.Background(), &proto.WaitingJob{InputVariables: raw, Key: &k}); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatalf("the provider was called %d times", calls)
	}
}

// A redelivery which finds the step running waits for its result. Failing
// would spend a retry of the job, and with the default retry budget that
// ends the instance with an incident — while the work is about to finish.
func TestRedeliveryWaitsForTheRunningStep(t *testing.T) {
	calls := 0
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		close(started)
		<-release
		io.WriteString(w, `{"choices":[{"message":{"content":"hello"}}]}`)
	}))
	defer srv.Close()
	guard := journal.NewGuard(journal.NewMemory(), "worker-a", time.Minute)
	worker := NewWorker(map[string]Profile{"default": {BaseURL: srv.URL, Model: "server-model"}}, guard)
	raw, err := json.Marshal(map[string]any{"llm_request": basicInput()})
	if err != nil {
		t.Fatal(err)
	}
	key := int64(99)
	job := &proto.WaitingJob{InputVariables: raw, Key: &key}
	first := make(chan *zenclient.WorkerError, 1)
	go func() {
		_, workerErr := worker.Handle(context.Background(), job)
		first <- workerErr
	}()
	<-started
	// The redelivery finds the step running.
	second := make(chan *zenclient.WorkerError, 1)
	go func() {
		_, workerErr := worker.Handle(context.Background(), job)
		second <- workerErr
	}()
	time.Sleep(50 * time.Millisecond)
	close(release)
	if workerErr := <-first; workerErr != nil {
		t.Fatal(workerErr)
	}
	if workerErr := <-second; workerErr != nil {
		t.Fatalf("the redelivery failed instead of waiting: %v", workerErr)
	}
	if calls != 1 {
		t.Fatalf("the provider was called %d times", calls)
	}
}

// The provider call must survive a broken job stream. The engine cancels the
// job context when the stream to the worker breaks and hands the job out
// again; a call which dies with the stream is a paid-for call whose answer
// is thrown away.
func TestCallSurvivesCancelledJobContext(t *testing.T) {
	calls := 0
	worker := fixture(t, `{"choices":[{"message":{"content":"hello"}}]}`, 200, func(map[string]any) { calls++ })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b, _ := json.Marshal(map[string]any{"llm_request": basicInput()})
	output, err := worker.Handle(ctx, &proto.WaitingJob{InputVariables: b})
	if err != nil {
		t.Fatalf("cancelled job context aborted the call: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls=%d", calls)
	}
	if output["llm_result"].(map[string]any)["content"] != "hello" {
		t.Fatalf("result=%v", output)
	}
}

func completionBody(content string) string {
	b, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": "stop"}}})
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestWorkerSpillsLargeContent(t *testing.T) {
	store, err := artifacts.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Run("plain content", func(t *testing.T) {
		blob := strings.Repeat("x", spillThreshold+4096)
		worker := fixture(t, completionBody(blob), 200, nil)
		worker.Store = store
		output, err := runInput(t, worker, basicInput())
		if err != nil {
			t.Fatal(err)
		}
		result := output["llm_result"].(map[string]any)
		if got := result["content"].(string); len(got) != spillThreshold {
			t.Fatalf("inline content = %d bytes, want the %d byte threshold", len(got), spillThreshold)
		}
		ref, ok := result["content_ref"].(string)
		if !ok || !artifacts.ParseRef(ref) {
			t.Fatalf("content_ref = %v", result["content_ref"])
		}
		full, getErr := store.Get(context.Background(), ref)
		if getErr != nil || string(full) != blob {
			t.Fatalf("Get(%s) = %d bytes, err %v", ref, len(full), getErr)
		}
		if _, exists := result["structured_output"]; exists {
			t.Fatal("structured_output survived the spill")
		}
	})
	t.Run("schema content", func(t *testing.T) {
		note := strings.Repeat("n", spillThreshold)
		worker := fixture(t, completionBody(`{"approved":true,"note":"`+note+`"}`), 200, nil)
		worker.Store = store
		input := basicInput()
		input["output_schema"] = map[string]any{"type": "object", "additionalProperties": false, "required": []string{"approved", "note"}, "properties": map[string]any{"approved": map[string]any{"type": "boolean"}, "note": map[string]any{"type": "string"}}}
		output, err := runInput(t, worker, input)
		if err != nil {
			t.Fatal(err)
		}
		result := output["llm_result"].(map[string]any)
		if _, exists := result["structured_output"]; exists {
			t.Fatal("structured_output survived the spill")
		}
		full, getErr := store.Get(context.Background(), result["content_ref"].(string))
		if getErr != nil {
			t.Fatal(getErr)
		}
		var parsed map[string]any
		if err := json.Unmarshal(full, &parsed); err != nil || parsed["approved"] != true || parsed["note"] != note {
			t.Fatalf("resolved content = %.64s, err %v", full, err)
		}
	})
	t.Run("utf8 boundary", func(t *testing.T) {
		// The threshold cut lands inside a two-byte rune: the preview must
		// still be valid UTF-8, one byte shorter than the threshold.
		blob := strings.Repeat("a", spillThreshold-1) + "é"
		worker := fixture(t, completionBody(blob), 200, nil)
		worker.Store = store
		output, err := runInput(t, worker, basicInput())
		if err != nil {
			t.Fatal(err)
		}
		result := output["llm_result"].(map[string]any)
		preview := result["content"].(string)
		if !utf8.ValidString(preview) || len(preview) != spillThreshold-1 {
			t.Fatalf("preview = %d bytes, valid=%v", len(preview), utf8.ValidString(preview))
		}
	})
	t.Run("small content stays inline", func(t *testing.T) {
		worker := fixture(t, completionBody("hello"), 200, nil)
		worker.Store = store
		output, err := runInput(t, worker, basicInput())
		if err != nil {
			t.Fatal(err)
		}
		result := output["llm_result"].(map[string]any)
		if result["content"] != "hello" {
			t.Fatalf("result=%v", result)
		}
		if _, exists := result["content_ref"]; exists {
			t.Fatalf("small content was spilled: %v", result)
		}
	})
}

func TestCompileSchemaCache(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","additionalProperties":false,"required":["a"],"properties":{"a":{"type":"string"}}}`)
	first, err := compileSchema(raw)
	if err != nil {
		t.Fatal(err)
	}
	second, err := compileSchema(raw)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatal("compileSchema recompiled an identical schema")
	}
	// A different schema still compiles on its own.
	other := json.RawMessage(`{"type":"object","additionalProperties":false,"required":["b"],"properties":{"b":{"type":"string"}}}`)
	third, err := compileSchema(other)
	if err != nil {
		t.Fatal(err)
	}
	if third == first {
		t.Fatal("different schemas share one compiled instance")
	}
}
