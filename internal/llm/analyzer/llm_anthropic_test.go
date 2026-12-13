package analyzer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/llm"
)

func TestApplyReasoning_Disabled(t *testing.T) {
	l := &LlmAnthropic{
		llmCfg: &config.LlmConfig{Reasoning: false},
		caps:   &llm.ModelCapability{CanDisableReasoning: true, ReasoningEffortLevels: []string{"low", "high"}},
	}
	reqBody := &anthropicRequest{}
	l.applyReasoning(reqBody, 64000)

	if reqBody.Thinking == nil || reqBody.Thinking.Type != "disabled" {
		t.Errorf("expected thinking disabled, got %+v", reqBody.Thinking)
	}
	if reqBody.OutputConfig != nil {
		t.Errorf("expected no output_config, got %+v", reqBody.OutputConfig)
	}
}

func TestApplyReasoning_EffortCapableModel(t *testing.T) {
	l := &LlmAnthropic{
		llmCfg: &config.LlmConfig{Model: "claude-opus-4-8", Reasoning: true},
		caps:   &llm.ModelCapability{CanDisableReasoning: true, ReasoningEffortLevels: []string{"low", "medium", "high", "xhigh", "max"}},
	}
	reqBody := &anthropicRequest{}
	l.applyReasoning(reqBody, 64000)

	if reqBody.OutputConfig == nil || reqBody.OutputConfig.Effort != "low" {
		t.Errorf("expected output_config.effort=low (the lowest cataloged level), got %+v", reqBody.OutputConfig)
	}
	if reqBody.Thinking == nil || reqBody.Thinking.Type != "adaptive" {
		t.Errorf("expected adaptive thinking, got %+v", reqBody.Thinking)
	}
	if reqBody.Thinking.BudgetTokens != 0 {
		t.Errorf("expected no budget_tokens for adaptive thinking, got %d", reqBody.Thinking.BudgetTokens)
	}
}

func TestApplyReasoning_EffortDefaultsToLowest(t *testing.T) {
	l := &LlmAnthropic{
		llmCfg: &config.LlmConfig{Model: "claude-sonnet-5", Reasoning: true},
		caps:   &llm.ModelCapability{CanDisableReasoning: true, ReasoningEffortLevels: []string{"low", "medium", "high", "xhigh", "max"}},
	}
	reqBody := &anthropicRequest{}
	l.applyReasoning(reqBody, 64000)

	if reqBody.OutputConfig == nil || reqBody.OutputConfig.Effort != "low" {
		t.Errorf("expected output_config.effort=low default, got %+v", reqBody.OutputConfig)
	}
}

func TestApplyReasoning_ManualThinkingModel(t *testing.T) {
	l := &LlmAnthropic{
		llmCfg: &config.LlmConfig{Model: "claude-opus-4-5", Reasoning: true},
		caps:   &llm.ModelCapability{CanDisableReasoning: true, ReasoningEffortLevels: []string{"low", "medium", "high"}},
	}
	reqBody := &anthropicRequest{}
	l.applyReasoning(reqBody, 64000)

	if reqBody.OutputConfig == nil || reqBody.OutputConfig.Effort != "low" {
		t.Errorf("expected output_config.effort=low, got %+v", reqBody.OutputConfig)
	}
	if reqBody.Thinking == nil || reqBody.Thinking.Type != "enabled" || reqBody.Thinking.BudgetTokens == 0 {
		t.Errorf("expected manual thinking with a budget, got %+v", reqBody.Thinking)
	}
}

func TestApplyReasoning_BudgetOnlyModel(t *testing.T) {
	l := &LlmAnthropic{
		llmCfg: &config.LlmConfig{Model: "claude-sonnet-4-5", Reasoning: true},
		caps:   &llm.ModelCapability{CanDisableReasoning: true, ReasoningEffortLevels: nil},
	}
	reqBody := &anthropicRequest{}
	l.applyReasoning(reqBody, 64000)

	if reqBody.OutputConfig != nil {
		t.Errorf("expected no output_config for a budget-only model, got %+v", reqBody.OutputConfig)
	}
	if reqBody.Thinking == nil || reqBody.Thinking.Type != "enabled" || reqBody.Thinking.BudgetTokens < minThinkingBudgetTokens {
		t.Errorf("expected manual thinking with a valid budget, got %+v", reqBody.Thinking)
	}
}

func TestApplyReasoning_BudgetOnlyModel_TooFewMaxTokens(t *testing.T) {
	l := &LlmAnthropic{
		llmCfg: &config.LlmConfig{Model: "claude-haiku-4-5", Reasoning: true},
		caps:   &llm.ModelCapability{CanDisableReasoning: true, ReasoningEffortLevels: nil},
	}
	reqBody := &anthropicRequest{}
	l.applyReasoning(reqBody, 256)

	if reqBody.Thinking != nil {
		t.Errorf("expected thinking to be skipped when maxTokens is too small, got %+v", reqBody.Thinking)
	}
}

func TestThinkingBudget(t *testing.T) {
	tests := []struct {
		maxTokens int
		want      int
	}{
		{256, 0},
		{2000, 0},
		{2048, 1024},
		{4000, 2000},
		{100000, maxThinkingBudgetTokens},
	}
	for _, tt := range tests {
		if got := thinkingBudget(tt.maxTokens); got != tt.want {
			t.Errorf("thinkingBudget(%d) = %d, want %d", tt.maxTokens, got, tt.want)
		}
	}
}

const anthropicVisionCapsJSON = `"max_input_tokens":100000,"max_output_tokens":4096,"supports_vision":true,` +
	`"image_media_types":["image/png"]`

// TestAnthropic_VisionRequest pins the Messages-API image blocks: the system prompt stays the request's
// system field, the user message carries the text block and one base64 image block per image, and the
// shared envelope (model, output bound, thinking disabled) matches the text path.
func TestAnthropic_VisionRequest(t *testing.T) {
	gotReq := make(chan []byte, 1)
	f := newFixtureWithCatalog(t, anthropicVisionCapsJSON, func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
		} else {
			gotReq <- raw
		}
		writeTestJSON(w, http.StatusOK, map[string]any{
			"content": []any{map[string]any{"type": "text", "text": "page text"}},
		})
	})

	text, err := f.anthropic(t, f.catalogedCaps(t)).CompleteWithImages(context.Background(),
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
	if body["model"] != "test-model" {
		t.Errorf("model = %v, want the configured model", body["model"])
	}
	if body["max_tokens"] != float64(2048) {
		t.Errorf("max_tokens = %v, want the requested bound", body["max_tokens"])
	}
	if body["system"] != "system prompt" {
		t.Errorf("system = %v, want the system prompt field", body["system"])
	}
	messages, ok := body["messages"].([]any)
	if !ok || len(messages) != 1 {
		t.Fatalf("messages = %v, want the single user turn", body["messages"])
	}
	user, _ := messages[0].(map[string]any)
	if user["role"] != "user" {
		t.Errorf("user turn role = %v, want user", user["role"])
	}
	blocks, ok := user["content"].([]any)
	if !ok || len(blocks) != 2 {
		t.Fatalf("user content = %v, want the text block and one image block", user["content"])
	}
	textBlock, _ := blocks[0].(map[string]any)
	if textBlock["type"] != "text" || textBlock["text"] != "user prompt" {
		t.Errorf("text block = %v, want the prompt text", textBlock)
	}
	imageBlock, _ := blocks[1].(map[string]any)
	source, _ := imageBlock["source"].(map[string]any)
	wantData := base64.StdEncoding.EncodeToString([]byte{0x89, 0x50})
	if imageBlock["type"] != "image" ||
		source["type"] != "base64" || source["media_type"] != "image/png" || source["data"] != wantData {
		t.Errorf("image block = %v, want a base64 source with data %q", imageBlock, wantData)
	}
	thinking, _ := body["thinking"].(map[string]any)
	if thinking["type"] != "disabled" {
		t.Errorf("thinking = %v, want the disabled form while reasoning is off", body["thinking"])
	}
	if _, present := body["temperature"]; present {
		t.Error("temperature sent although the model does not support it")
	}
}

// TestAnthropic_VisionGate pins the shared refusal contract on the Anthropic side: a non-vision model
// and an unsupported media type fail before the provider is contacted.
func TestAnthropic_VisionGate(t *testing.T) {
	calls := 0
	f := newFixtureWithCatalog(t,
		`"max_input_tokens":100000,"max_output_tokens":4096,"image_media_types":["image/png"]`,
		func(w http.ResponseWriter, _ *http.Request) {
			calls++
			writeTestJSON(w, http.StatusOK, map[string]any{"content": []any{}})
		})
	a := f.anthropic(t, f.catalogedCaps(t))

	if _, err := a.CompleteWithImages(context.Background(), "", "u",
		[]ImageInput{{MediaType: "image/png", Data: []byte("x")}}, 2048); err == nil {
		t.Error("non-vision model: want an error")
	}
	caps := f.catalogedCaps(t)
	caps.SupportsVision = true
	if _, err := a.CompleteWithImages(context.Background(), "", "u",
		[]ImageInput{{MediaType: "image/jpeg", Data: []byte("x")}}, 2048); err == nil {
		t.Error("unsupported media type: want an error")
	}
	if calls != 0 {
		t.Errorf("provider contacted %d times for refused calls, want 0", calls)
	}
}

// TestAnthropic_VisionOutputCap pins truncation surfacing: a reply stopped at the bound reports the
// output-cap error instead of returning truncated text.
func TestAnthropic_VisionOutputCap(t *testing.T) {
	f := newFixtureWithCatalog(t, anthropicVisionCapsJSON, func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{
			"content":     []any{map[string]any{"type": "text", "text": "partial"}},
			"stop_reason": "max_tokens",
		})
	})

	_, err := f.anthropic(t, f.catalogedCaps(t)).CompleteWithImages(context.Background(),
		"", "u", []ImageInput{{MediaType: "image/png", Data: []byte("x")}}, 2048)
	capErr, ok := errors.AsType[*OutputCapError](err)
	if !ok {
		t.Fatalf("error type = %T, want *OutputCapError, got %v", err, err)
	}
	if capErr.Cap != 2048 {
		t.Errorf("Cap = %d, want the requested bound", capErr.Cap)
	}
}
