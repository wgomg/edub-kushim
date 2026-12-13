package analyzer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/wgomg/edub-kushim/internal/llm"
)

// responsesCapsJSON serves the testprovider model the way the opencode
// gateway serves its Responses-only models: reasoning cannot be disabled, the
// chat-only output-bound field is meaningless, and structured output travels
// under text.format.
const responsesCapsJSON = `"max_input_tokens":100000,"max_output_tokens":4096,"disable_reasoning":false,"reasoning_efforts":["minimal","low","medium","high","xhigh"],"supports_structured_output":true,"supports_temperature":true,"uses_max_completion_tokens":true,"uses_responses_endpoint":true`

// completedResponses wraps text in the shape the Responses dialect returns
// for a finished reply.
func completedResponses(text string) map[string]any {
	return map[string]any{
		"status": "completed",
		"output": []any{
			map[string]any{"type": "message", "role": "assistant", "content": []any{
				map[string]any{"type": "output_text", "text": text},
			}},
		},
		"usage": map[string]any{"input_tokens": 10, "output_tokens": 20, "total_tokens": 30},
	}
}

func TestResponses_Envelope(t *testing.T) {
	gotPath := make(chan string, 1)
	gotReq := make(chan []byte, 1)
	f := newFixtureWithCatalog(t, responsesCapsJSON, func(w http.ResponseWriter, r *http.Request) {
		gotPath <- r.URL.Path
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		} else {
			gotReq <- raw
		}
		writeTestJSON(w, http.StatusOK, completedResponses(fencedVerdictResponse))
	})

	if _, err := f.openAI(t, f.catalogedCaps(t)).Adjudicate(context.Background(), testPairs()); err != nil {
		t.Fatalf("Adjudicate() error = %v", err)
	}

	if path := <-gotPath; path != "/responses" {
		t.Errorf("path = %q, want /responses", path)
	}

	var body map[string]any
	if err := json.Unmarshal(<-gotReq, &body); err != nil {
		t.Fatal(err)
	}

	if body["instructions"] != AdjudicationSystemMessage {
		t.Errorf("instructions = %v, want the system message", body["instructions"])
	}
	input, ok := body["input"].([]any)
	if !ok || len(input) != 1 {
		t.Fatalf("input = %v, want the conversation turns only", body["input"])
	}
	turn, _ := input[0].(map[string]any)
	if turn["role"] != "user" || turn["content"] != BuildAdjudicationPrompt(testPairs()) {
		t.Errorf("input turn = %v, want the prompt as the sole user turn", turn)
	}

	for _, chatOnly := range []string{"messages", "stream", "response_format", "max_completion_tokens"} {
		if _, present := body[chatOnly]; present {
			t.Errorf("%s is a chat-completions field, sent on the Responses dialect", chatOnly)
		}
	}
	if _, present := body["max_output_tokens"]; !present {
		t.Error("max_output_tokens missing: the Responses dialect names the bound this way")
	}
	if body["store"] != false {
		t.Errorf("store = %v, want false: the pipeline replays its own context", body["store"])
	}

	reasoning, _ := body["reasoning"].(map[string]any)
	if reasoning["effort"] != "minimal" {
		t.Errorf("reasoning = %v, want the lowest cataloged effort", body["reasoning"])
	}
	format, _ := body["text"].(map[string]any)
	if f, _ := format["format"].(map[string]any); f["type"] != "json_object" {
		t.Errorf("text.format = %v, want json_object", format)
	}
}

// TestResponses_FoldsOutputTextAndUsage pins the normalization contract:
// reasoning items are skipped, every output_text block is joined, and usage
// lands in the analysis stats the callers already read.
func TestResponses_FoldsOutputTextAndUsage(t *testing.T) {
	split := strings.Index(analysisWireResponse, `"type"`)
	part1, part2 := analysisWireResponse[:split], analysisWireResponse[split:]

	f := newFixtureWithCatalog(t, responsesCapsJSON, func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{
			"status": "completed",
			"output": []any{
				map[string]any{"type": "reasoning", "summary": []any{
					map[string]any{"type": "summary_text", "text": "no visible content"},
				}},
				map[string]any{"type": "message", "role": "assistant", "content": []any{
					map[string]any{"type": "output_text", "text": part1},
					map[string]any{"type": "output_text", "text": part2},
				}},
			},
			"usage": map[string]any{"input_tokens": 10, "output_tokens": 20, "total_tokens": 30},
		})
	})

	analysis, err := f.openAI(t, f.catalogedCaps(t)).Analyze(context.Background(), "text", nil, nil, nil)
	if err != nil {
		t.Fatalf("Analyze() error = %v", err)
	}
	if analysis.Title != "sample" || analysis.DocType != "article" {
		t.Errorf("analysis = %+v, want the joined output_text blocks to parse", analysis)
	}
	if analysis.Stats == nil {
		t.Fatal("Stats missing, want the Responses usage")
	}
	var usage tokenUsage
	if err := json.Unmarshal(*analysis.Stats, &usage); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if usage.PromptTokens != 10 || usage.CompletionTokens != 20 || usage.TotalTokens != 30 {
		t.Errorf("usage = %+v, want 10/20/30 from input_tokens/output_tokens/total_tokens", usage)
	}
}

func TestResponses_OutputCapError(t *testing.T) {
	f := newFixtureWithCatalog(t, responsesCapsJSON, func(w http.ResponseWriter, _ *http.Request) {
		payload := completedResponses(fencedVerdictResponse)
		payload["status"] = "incomplete"
		payload["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
		writeTestJSON(w, http.StatusOK, payload)
	})

	_, err := f.openAI(t, f.catalogedCaps(t)).Adjudicate(context.Background(), testPairs())
	capErr, ok := errors.AsType[*OutputCapError](err)
	if !ok {
		t.Fatalf("error type = %T, want *OutputCapError, got %v", err, err)
	}
	if capErr.Cap != 1280 {
		t.Errorf("Cap = %d, want the doubled judged budget", capErr.Cap)
	}
}

// TestOpenAI_ReasoningPolicy pins the catalog's two-state policy on the chat
// dialect for the three states a default configuration can reach.
func TestOpenAI_ReasoningRequestShapes(t *testing.T) {
	tests := []struct {
		name     string
		capsJSON string
		want     map[string]any
	}{
		{
			name:     "toggle and effort",
			capsJSON: `"reasoning_efforts":["high"],"reasoning_toggle":{"field":"thinking.type","on":"enabled","off":"disabled"},"reasoning_effort_field":"reasoning_effort"`,
			want:     map[string]any{"thinking": map[string]any{"type": "enabled"}, "reasoning_effort": "high"},
		},
		{
			name:     "toggle only",
			capsJSON: `"reasoning_efforts":["high"],"reasoning_toggle":{"field":"enable_thinking","on":true,"off":false}`,
			want:     map[string]any{"enable_thinking": true},
		},
		{
			name:     "disable form when the toggle is off",
			capsJSON: `"disable_reasoning":true,"reasoning_toggle":{"field":"thinking.type","on":"enabled","off":"disabled"},"reasoning_effort_field":"reasoning_effort"`,
			want:     map[string]any{"thinking": map[string]any{"type": "disabled"}},
		},
		{
			name:     "no vendor knob falls back to reasoning_effort",
			capsJSON: `"reasoning_efforts":["minimal"]`,
			want:     map[string]any{"reasoning_effort": "minimal"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotReq := make(chan []byte, 1)
			f := newFixtureWithCatalog(t, tt.capsJSON, func(w http.ResponseWriter, r *http.Request) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read request: %v", err)
				} else {
					gotReq <- raw
				}
				writeTestJSON(w, http.StatusOK, map[string]any{
					"choices": []any{map[string]any{"message": map[string]any{"content": fencedVerdictResponse}}},
				})
			})

			if _, err := f.openAI(t, f.catalogedCaps(t)).Adjudicate(context.Background(), testPairs()); err != nil {
				t.Fatalf("Adjudicate() error = %v", err)
			}
			var body map[string]any
			if err := json.Unmarshal(<-gotReq, &body); err != nil {
				t.Fatal(err)
			}
			for key, want := range tt.want {
				if !reflect.DeepEqual(body[key], want) {
					t.Errorf("%s = %v, want %v", key, body[key], want)
				}
			}
			for _, key := range []string{"thinking", "reasoning_effort", "enable_thinking"} {
				if _, expected := tt.want[key]; expected {
					continue
				}
				if _, present := body[key]; present {
					t.Errorf("unexpected %s in request body", key)
				}
			}
		})
	}
}

func TestOpenAI_ResponsesDisableUsesEffortNone(t *testing.T) {
	gotReq := make(chan []byte, 1)
	f := newFixtureWithCatalog(t,
		`"max_input_tokens":100000,"max_output_tokens":4096,"disable_reasoning":true,`+
			`"reasoning_efforts":["low"],"uses_responses_endpoint":true`,
		func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read request: %v", err)
			} else {
				gotReq <- raw
			}
			writeTestJSON(w, http.StatusOK, completedResponses(fencedVerdictResponse))
		})

	if _, err := f.openAI(t, f.catalogedCaps(t)).Adjudicate(context.Background(), testPairs()); err != nil {
		t.Fatalf("Adjudicate() error = %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(<-gotReq, &body); err != nil {
		t.Fatal(err)
	}
	reasoning, ok := body["reasoning"].(map[string]any)
	if !ok || reasoning["effort"] != "none" {
		t.Errorf("reasoning = %v, want effort none", body["reasoning"])
	}
	for _, key := range []string{"reasoning_effort", "thinking", "enable_thinking"} {
		if _, present := body[key]; present {
			t.Errorf("chat-dialect %s must not be sent on the Responses dialect", key)
		}
	}
}

func TestOpenAI_ReasoningPolicy(t *testing.T) {
	tests := []struct {
		name string
		caps *llm.ModelCapability
		want string // "" asserts the knob is absent
	}{
		{"no effort levels cataloged", &llm.ModelCapability{MaxInputTokens: 100000, MaxOutputTokens: 4096}, ""},
		{"cannot disable reasoning runs at the lowest effort", &llm.ModelCapability{MaxInputTokens: 100000, MaxOutputTokens: 4096, ReasoningEffortLevels: []string{"minimal", "low"}}, "minimal"},
		{"disableable model takes the disable form", &llm.ModelCapability{MaxInputTokens: 100000, MaxOutputTokens: 4096, CanDisableReasoning: true}, "none"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotReq := make(chan []byte, 1)
			f := newJudgedFixture(t, func(w http.ResponseWriter, r *http.Request) {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read request: %v", err)
				} else {
					gotReq <- raw
				}
				writeTestJSON(w, http.StatusOK, map[string]any{
					"choices": []any{map[string]any{"message": map[string]any{"content": fencedVerdictResponse}}},
				})
			})

			if _, err := f.openAI(t, tt.caps).Adjudicate(context.Background(), testPairs()); err != nil {
				t.Fatalf("Adjudicate() error = %v", err)
			}
			var body map[string]any
			if err := json.Unmarshal(<-gotReq, &body); err != nil {
				t.Fatal(err)
			}
			got, present := body["reasoning_effort"]
			if tt.want == "" {
				if present {
					t.Errorf("reasoning_effort = %v, want no reasoning knob", got)
				}
				return
			}
			if !present || got != tt.want {
				t.Errorf("reasoning_effort = %v, want %q", got, tt.want)
			}
		})
	}
}

const visionCapsJSON = `"max_input_tokens":100000,"max_output_tokens":4096,"supports_vision":true,` +
	`"image_media_types":["image/png"],"supports_temperature":true`

// TestOpenAI_VisionChatRequest pins the chat dialect's image parts: the system turn stays a plain
// string message, the user turn carries the prompt and one data-URL image part per image, and the
// capability-gated envelope matches the text path (no structured-output block on a text reply).
func TestOpenAI_VisionChatRequest(t *testing.T) {
	gotReq := make(chan []byte, 1)
	f := newFixtureWithCatalog(t, visionCapsJSON, func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		} else {
			gotReq <- raw
		}
		writeTestJSON(w, http.StatusOK, map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": "page text"}}},
		})
	})

	text, err := f.openAI(t, f.catalogedCaps(t)).CompleteWithImages(context.Background(),
		"system prompt", "user prompt",
		[]ImageInput{{MediaType: "image/png", Data: []byte{0x89, 0x50}}}, 2048)
	if err != nil {
		t.Fatalf("CompleteWithImages() error = %v", err)
	}
	if text != "page text" {
		t.Errorf("text = %q, want the reply text", text)
	}

	var body map[string]any
	if err := json.Unmarshal(<-gotReq, &body); err != nil {
		t.Fatal(err)
	}
	messages, ok := body["messages"].([]any)
	if !ok || len(messages) != 2 {
		t.Fatalf("messages = %v, want the system and user turns", body["messages"])
	}
	system, _ := messages[0].(map[string]any)
	if system["role"] != "system" || system["content"] != "system prompt" {
		t.Errorf("system turn = %v, want the prompt as a plain string message", system)
	}
	user, _ := messages[1].(map[string]any)
	if user["role"] != "user" {
		t.Errorf("user turn role = %v, want user", user["role"])
	}
	parts, ok := user["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("user content = %v, want the text part and one image part", user["content"])
	}
	textPart, _ := parts[0].(map[string]any)
	if textPart["type"] != "text" || textPart["text"] != "user prompt" {
		t.Errorf("text part = %v, want the prompt text", textPart)
	}
	imagePart, _ := parts[1].(map[string]any)
	imageURL, _ := imagePart["image_url"].(map[string]any)
	wantURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte{0x89, 0x50})
	if imagePart["type"] != "image_url" || imageURL["url"] != wantURL {
		t.Errorf("image part = %v, want an image_url part with %q", imagePart, wantURL)
	}
	if body["max_tokens"] != float64(2048) {
		t.Errorf("max_tokens = %v, want the requested bound", body["max_tokens"])
	}
	if _, present := body["temperature"]; !present {
		t.Error("temperature missing although the model supports it")
	}
	if _, present := body["response_format"]; present {
		t.Error("response_format sent on a text-reply vision call")
	}
}

// TestOpenAI_VisionResponsesRequest pins the Responses dialect's image parts: the system prompt becomes
// instructions, the user item carries input_text and input_image parts, and the image URL is a plain
// string data URL in this dialect.
func TestOpenAI_VisionResponsesRequest(t *testing.T) {
	gotReq := make(chan []byte, 1)
	f := newFixtureWithCatalog(t,
		`"max_input_tokens":100000,"max_output_tokens":4096,"supports_vision":true,"image_media_types":["image/png"],"uses_responses_endpoint":true`,
		func(w http.ResponseWriter, r *http.Request) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read request: %v", err)
			} else {
				gotReq <- raw
			}
			writeTestJSON(w, http.StatusOK, completedResponses("page text"))
		})

	text, err := f.openAI(t, f.catalogedCaps(t)).CompleteWithImages(context.Background(),
		"system prompt", "user prompt",
		[]ImageInput{{MediaType: "image/png", Data: []byte{0x89, 0x50}}}, 2048)
	if err != nil {
		t.Fatalf("CompleteWithImages() error = %v", err)
	}
	if text != "page text" {
		t.Errorf("text = %q, want the reply text", text)
	}

	var body map[string]any
	if err := json.Unmarshal(<-gotReq, &body); err != nil {
		t.Fatal(err)
	}
	if body["instructions"] != "system prompt" {
		t.Errorf("instructions = %v, want the system prompt", body["instructions"])
	}
	input, ok := body["input"].([]any)
	if !ok || len(input) != 1 {
		t.Fatalf("input = %v, want one user item", body["input"])
	}
	item, _ := input[0].(map[string]any)
	if item["role"] != "user" {
		t.Errorf("input item role = %v, want user", item["role"])
	}
	parts, ok := item["content"].([]any)
	if !ok || len(parts) != 2 {
		t.Fatalf("item content = %v, want the input_text and input_image parts", item["content"])
	}
	textPart, _ := parts[0].(map[string]any)
	if textPart["type"] != "input_text" || textPart["text"] != "user prompt" {
		t.Errorf("text part = %v, want an input_text part with the prompt", textPart)
	}
	imagePart, _ := parts[1].(map[string]any)
	wantURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte{0x89, 0x50})
	if imagePart["type"] != "input_image" || imagePart["image_url"] != wantURL {
		t.Errorf("image part = %v, want an input_image part with the plain string %q", imagePart, wantURL)
	}
	if body["max_output_tokens"] != float64(2048) {
		t.Errorf("max_output_tokens = %v, want the requested bound", body["max_output_tokens"])
	}
	for _, chatOnly := range []string{"messages", "stream", "max_tokens", "response_format"} {
		if _, present := body[chatOnly]; present {
			t.Errorf("%s is a chat-completions field, sent on the Responses dialect", chatOnly)
		}
	}
}

// TestOpenAI_VisionGate pins the catalog gate: a non-vision model, an unsupported media type, an image
// without media type or bytes, and a non-positive output bound all fail before the provider is contacted.
func TestOpenAI_VisionGate(t *testing.T) {
	calls := 0
	f := newFixtureWithCatalog(t,
		`"max_input_tokens":100000,"max_output_tokens":4096,"image_media_types":["image/png"]`,
		func(w http.ResponseWriter, _ *http.Request) {
			calls++
			writeTestJSON(w, http.StatusOK, map[string]any{"choices": []any{}})
		})
	a := f.openAI(t, f.catalogedCaps(t))
	images := []ImageInput{{MediaType: "image/png", Data: []byte("x")}}

	if _, err := a.CompleteWithImages(context.Background(), "", "u", images, 2048); err == nil {
		t.Error("non-vision model: want an error")
	}
	caps := f.catalogedCaps(t)
	caps.SupportsVision = true
	if _, err := a.CompleteWithImages(context.Background(), "", "u",
		[]ImageInput{{MediaType: "image/jpeg", Data: []byte("x")}}, 2048); err == nil {
		t.Error("unsupported media type: want an error")
	}
	if _, err := a.CompleteWithImages(context.Background(), "", "u",
		[]ImageInput{{MediaType: "image/png"}}, 2048); err == nil {
		t.Error("image without data: want an error")
	}
	if _, err := a.CompleteWithImages(context.Background(), "", "u", images, 0); err == nil {
		t.Error("zero output bound: want an error")
	}
	if _, err := a.CompleteWithImages(context.Background(), "", "u", nil, 2048); err == nil {
		t.Error("no images: want an error")
	}
	if calls != 0 {
		t.Errorf("provider contacted %d times for refused calls, want 0", calls)
	}
}

// TestOpenAI_VisionOutputCap pins truncation surfacing: a chat reply stopped at the bound reports the
// output-cap error instead of returning truncated text.
func TestOpenAI_VisionOutputCap(t *testing.T) {
	f := newFixtureWithCatalog(t, visionCapsJSON, func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"content": "partial"},
				"finish_reason": "length",
			}},
		})
	})

	_, err := f.openAI(t, f.catalogedCaps(t)).CompleteWithImages(context.Background(),
		"", "u", []ImageInput{{MediaType: "image/png", Data: []byte("x")}}, 2048)
	capErr, ok := errors.AsType[*OutputCapError](err)
	if !ok {
		t.Fatalf("error type = %T, want *OutputCapError, got %v", err, err)
	}
	if capErr.Cap != 2048 {
		t.Errorf("Cap = %d, want the requested bound", capErr.Cap)
	}
}
