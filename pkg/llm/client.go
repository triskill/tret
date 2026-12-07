package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
	"github.com/openai/openai-go/packages/param"
	"github.com/openai/openai-go/shared"
)

// Message preserves native message fields, including tool_calls and tool_call_id.
type Message map[string]any

type Request struct {
	ModelProfile string           `json:"model_profile"`
	Messages     []Message        `json:"messages"`
	Tools        []map[string]any `json:"tools,omitempty"`
	OutputSchema json.RawMessage  `json:"output_schema,omitempty"`
	MaxTokens    *int             `json:"max_tokens,omitempty"`
	Temperature  *float64         `json:"temperature,omitempty"`
}

type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type Result struct {
	Content          string         `json:"content"`
	StructuredOutput any            `json:"structured_output,omitempty"`
	ToolCalls        []ToolCall     `json:"tool_calls"`
	FinishReason     string         `json:"finish_reason"`
	Usage            map[string]any `json:"usage"`
	Model            string         `json:"model"`
	RequestID        string         `json:"request_id"`
}

// Client makes exactly one non-streaming completion call through the
// openai-go SDK. The SDK speaks the OpenAI wire protocol and nothing else,
// so any compatible endpoint works: a profile's BaseURL points at Ollama,
// vLLM, LM Studio, or OpenAI itself. The SDK client is built per call from
// the profile; no provider is privileged over another.
type Client struct{ HTTPClient *http.Client }

func NewClient() *Client {
	return &Client{HTTPClient: &http.Client{
		Timeout:   120 * time.Second,
		Transport: &cappedTransport{base: http.DefaultTransport, max: maxResponseBytes},
	}}
}

const maxResponseBytes = 8 << 20

// cappedTransport stops a runaway response from being read into memory whole:
// a response over the cap fails to decode and the call fails.
type cappedTransport struct {
	base http.RoundTripper
	max  int64
}

func (t *cappedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	resp.Body = &limitedBody{reader: io.LimitReader(resp.Body, t.max+1), closer: resp.Body}
	return resp, nil
}

// limitedBody keeps a Close method next to the capped reader.
type limitedBody struct {
	reader io.Reader
	closer io.ReadCloser
}

func (b *limitedBody) Read(p []byte) (int, error) { return b.reader.Read(p) }

func (b *limitedBody) Close() error { return b.closer.Close() }

// ProviderError reports a call which did not yield a usable answer. Status
// is the HTTP status the provider answered with, zero when the call never
// reached it.
type ProviderError struct {
	Status int
	Err    error
}

func (e *ProviderError) Error() string {
	if e.Status == 0 {
		return e.Err.Error()
	}
	return fmt.Sprintf("%v (HTTP status %d)", e.Err, e.Status)
}

func (e *ProviderError) Unwrap() error { return e.Err }

// Retryable reports whether another attempt can succeed. A call which never
// reached the provider, a provider which is busy, and a provider which
// failed on its own side are all worth another attempt; a request the
// provider refused is not.
func (e *ProviderError) Retryable() bool {
	if e.Status == 0 {
		return true
	}
	if e.Status == http.StatusTooManyRequests {
		return true
	}
	return e.Status >= 500
}

func (c *Client) Complete(ctx context.Context, profile Profile, input Request) (*Result, error) {
	messages, err := convertMessages(input.Messages)
	if err != nil {
		return nil, err
	}
	params := openai.ChatCompletionNewParams{
		Messages: messages,
		Model:    shared.ChatModel(profile.Model),
		Tools:    convertTools(input.Tools),
	}
	if input.MaxTokens != nil {
		params.MaxTokens = openai.Int(int64(*input.MaxTokens))
	}
	if input.Temperature != nil {
		params.Temperature = openai.Float(*input.Temperature)
	}
	if len(input.OutputSchema) > 0 {
		params.ResponseFormat = openai.ChatCompletionNewParamsResponseFormatUnion{
			OfJSONSchema: &shared.ResponseFormatJSONSchemaParam{
				JSONSchema: shared.ResponseFormatJSONSchemaJSONSchemaParam{
					Name:   "output",
					Strict: openai.Bool(true),
					Schema: input.OutputSchema,
				},
			},
		}
	}

	var requestID string
	opts := []option.RequestOption{
		option.WithBaseURL(strings.TrimRight(profile.BaseURL, "/")),
		option.WithHTTPClient(c.HTTPClient),
		// The SDK retries on its own by default; retries belong to the job
		// layer here, driven by ProviderError.Retryable, so the SDK sends
		// exactly one request.
		option.WithMaxRetries(0),
		option.WithMiddleware(func(req *http.Request, nxt option.MiddlewareNext) (*http.Response, error) {
			resp, err := nxt(req)
			if err == nil && resp != nil {
				requestID = resp.Header.Get("x-request-id")
			}
			return resp, err
		}),
		// openai.NewClient reads OPENAI_* from the environment; a profile
		// must not inherit from it, so environment-derived headers are
		// removed and only the profile's key is applied.
		option.WithHeaderDel("authorization"),
		option.WithHeaderDel("OpenAI-Organization"),
		option.WithHeaderDel("OpenAI-Project"),
	}
	if profile.APIKey != "" {
		opts = append(opts, option.WithAPIKey(profile.APIKey))
	}
	client := openai.NewClient(opts...)

	completion, err := client.Chat.Completions.New(ctx, params)
	if err != nil {
		return nil, providerError(err)
	}
	if len(completion.Choices) == 0 {
		return nil, fmt.Errorf("completion has no choices")
	}
	choice := completion.Choices[0]
	if choice.Message.Content == "" && len(choice.Message.ToolCalls) == 0 {
		return nil, fmt.Errorf("completion has no message content or tool calls")
	}
	calls := make([]ToolCall, 0, len(choice.Message.ToolCalls))
	for _, call := range choice.Message.ToolCalls {
		calls = append(calls, ToolCall{
			ID:   call.ID,
			Type: string(call.Type),
			Function: struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}{Name: call.Function.Name, Arguments: call.Function.Arguments},
		})
	}
	var usage map[string]any
	if raw := completion.Usage.RawJSON(); raw != "" {
		if err := json.Unmarshal([]byte(raw), &usage); err != nil {
			return nil, fmt.Errorf("decode usage: %w", err)
		}
	}
	if requestID == "" {
		requestID = completion.ID
	}
	return &Result{Content: choice.Message.Content, ToolCalls: calls, FinishReason: choice.FinishReason, Usage: usage, Model: completion.Model, RequestID: requestID}, nil
}

// providerError maps an SDK failure onto the taxonomy the job layer reads.
// A provider refusal keeps its status and drives Retryable(). A response
// which arrived but could not be parsed is returned raw: the worker treats
// any non-ProviderError failure as a terminal provider_error, which is the
// right verdict for an answer the provider already gave us. Anything else
// never yielded an answer and stays retryable. The provider's error body
// is deliberately not carried into any message.
func providerError(err error) error {
	var apiErr *openai.Error
	if errors.As(err, &apiErr) {
		return &ProviderError{Status: apiErr.StatusCode, Err: fmt.Errorf("completion HTTP status %d", apiErr.StatusCode)}
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
		return err
	}
	return &ProviderError{Err: fmt.Errorf("completion request: %w", err)}
}

// convertMessages maps the validated native message shape onto the SDK's
// typed message union. Roles and content shapes are validated by validate()
// before a call; the conversions here only refuse what cannot be represented.
func convertMessages(msgs []Message) ([]openai.ChatCompletionMessageParamUnion, error) {
	out := make([]openai.ChatCompletionMessageParamUnion, 0, len(msgs))
	for i, m := range msgs {
		role, _ := m["role"].(string)
		text, parts, err := contentOf(m, i)
		if err != nil {
			return nil, err
		}
		var union openai.ChatCompletionMessageParamUnion
		switch role {
		case "system":
			textParts, err := asTextParts(parts, role, i)
			if err != nil {
				return nil, err
			}
			union.OfSystem = &openai.ChatCompletionSystemMessageParam{Content: openai.ChatCompletionSystemMessageParamContentUnion{OfString: text, OfArrayOfContentParts: textParts}}
		case "developer":
			textParts, err := asTextParts(parts, role, i)
			if err != nil {
				return nil, err
			}
			union.OfDeveloper = &openai.ChatCompletionDeveloperMessageParam{Content: openai.ChatCompletionDeveloperMessageParamContentUnion{OfString: text, OfArrayOfContentParts: textParts}}
		case "user":
			// Only user messages can carry image content; the SDK's types
			// mirror the OpenAI wire protocol here.
			union.OfUser = &openai.ChatCompletionUserMessageParam{Content: openai.ChatCompletionUserMessageParamContentUnion{OfString: text, OfArrayOfContentParts: parts}}
		case "assistant":
			var assistantParts []openai.ChatCompletionAssistantMessageParamContentArrayOfContentPartUnion
			for _, part := range parts {
				if part.OfImageURL != nil {
					return nil, fmt.Errorf("messages[%d]: %s messages cannot carry image content", i, role)
				}
				assistantParts = append(assistantParts, openai.ChatCompletionAssistantMessageParamContentArrayOfContentPartUnion{OfText: &openai.ChatCompletionContentPartTextParam{Text: part.OfText.Text}})
			}
			msg := &openai.ChatCompletionAssistantMessageParam{Content: openai.ChatCompletionAssistantMessageParamContentUnion{OfString: text, OfArrayOfContentParts: assistantParts}}
			if rawCalls, ok := m["tool_calls"]; ok {
				list, ok := rawCalls.([]any)
				if !ok {
					return nil, fmt.Errorf("messages[%d]: invalid tool_calls", i)
				}
				msg.ToolCalls = make([]openai.ChatCompletionMessageToolCallParam, 0, len(list))
				for _, rawCall := range list {
					call, ok := rawCall.(map[string]any)
					if !ok {
						return nil, fmt.Errorf("messages[%d]: invalid tool call", i)
					}
					id, _ := call["id"].(string)
					function, _ := call["function"].(map[string]any)
					name, _ := function["name"].(string)
					arguments, _ := function["arguments"].(string)
					msg.ToolCalls = append(msg.ToolCalls, openai.ChatCompletionMessageToolCallParam{
						ID:       id,
						Function: openai.ChatCompletionMessageToolCallFunctionParam{Name: name, Arguments: arguments},
					})
				}
			}
			union.OfAssistant = msg
		case "tool":
			textParts, err := asTextParts(parts, role, i)
			if err != nil {
				return nil, err
			}
			id, _ := m["tool_call_id"].(string)
			union.OfTool = &openai.ChatCompletionToolMessageParam{Content: openai.ChatCompletionToolMessageParamContentUnion{OfString: text, OfArrayOfContentParts: textParts}, ToolCallID: id}
		default:
			return nil, fmt.Errorf("messages[%d]: invalid role", i)
		}
		out = append(out, union)
	}
	return out, nil
}

// contentOf maps one message's content onto the SDK's string-or-parts union.
func contentOf(m Message, i int) (param.Opt[string], []openai.ChatCompletionContentPartUnionParam, error) {
	content, exists := m["content"]
	if !exists || content == nil {
		return param.Opt[string]{}, nil, nil
	}
	switch parts := content.(type) {
	case string:
		return openai.String(parts), nil, nil
	case []any:
		out := make([]openai.ChatCompletionContentPartUnionParam, 0, len(parts))
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]any)
			if !ok {
				return param.Opt[string]{}, nil, fmt.Errorf("messages[%d]: invalid content part", i)
			}
			switch part["type"] {
			case "text":
				text, _ := part["text"].(string)
				out = append(out, openai.ChatCompletionContentPartUnionParam{OfText: &openai.ChatCompletionContentPartTextParam{Text: text}})
			case "image_url":
				image, _ := part["image_url"].(map[string]any)
				location, _ := image["url"].(string)
				detail, _ := image["detail"].(string)
				out = append(out, openai.ChatCompletionContentPartUnionParam{OfImageURL: &openai.ChatCompletionContentPartImageParam{ImageURL: openai.ChatCompletionContentPartImageImageURLParam{URL: location, Detail: detail}}})
			default:
				return param.Opt[string]{}, nil, fmt.Errorf("messages[%d]: unsupported content part type", i)
			}
		}
		if len(out) == 0 {
			return param.Opt[string]{}, nil, nil
		}
		return param.Opt[string]{}, out, nil
	default:
		return param.Opt[string]{}, nil, fmt.Errorf("messages[%d]: invalid content", i)
	}
}

// asTextParts maps content parts onto the text-only shape the SDK allows for
// system, developer, and tool messages: image content is only representable
// on user messages, and a request that carries it elsewhere fails loudly.
func asTextParts(parts []openai.ChatCompletionContentPartUnionParam, role string, i int) ([]openai.ChatCompletionContentPartTextParam, error) {
	if len(parts) == 0 {
		return nil, nil
	}
	out := make([]openai.ChatCompletionContentPartTextParam, 0, len(parts))
	for _, part := range parts {
		if part.OfImageURL != nil {
			return nil, fmt.Errorf("messages[%d]: %s messages cannot carry image content", i, role)
		}
		out = append(out, openai.ChatCompletionContentPartTextParam{Text: part.OfText.Text})
	}
	return out, nil
}

// convertTools maps the validated tool definitions onto the SDK's typed tool
// param. Unknown fields inside a tool definition are not carried over: the
// validated contract is type, function.name, function.description and
// function.parameters.
func convertTools(raws []map[string]any) []openai.ChatCompletionToolParam {
	if len(raws) == 0 {
		return nil
	}
	out := make([]openai.ChatCompletionToolParam, 0, len(raws))
	for _, raw := range raws {
		function, _ := raw["function"].(map[string]any)
		name, _ := function["name"].(string)
		definition := shared.FunctionDefinitionParam{Name: name}
		if description, ok := function["description"].(string); ok {
			definition.Description = openai.String(description)
		}
		if parameters, ok := function["parameters"].(map[string]any); ok {
			definition.Parameters = shared.FunctionParameters(parameters)
		}
		out = append(out, openai.ChatCompletionToolParam{Function: definition})
	}
	return out
}
