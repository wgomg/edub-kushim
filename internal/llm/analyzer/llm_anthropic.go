package analyzer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/llm"
	"github.com/wgomg/edub-kushim/internal/log"
)

// LlmAnthropic is the Anthropic Messages-API implementation of the Analyzer, TagAdjudicator, TagQualityJudge
// and VisionAnalyzer contracts, gated by the model catalog's capabilities (thinking budget, temperature,
// prompt caching, image input).
type LlmAnthropic struct {
	logger         *log.Logger
	config         config.ToolConfig
	llmCfg         *config.LlmConfig
	caps           *llm.ModelCapability
	promptTemplate string
	minTags        int
	client         *http.Client
	reg            *llm.Registry
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// anthropicContentPart is one content block of a vision message: the prompt as a text block and each
// image as an image block carrying a base64 source.
type anthropicContentPart struct {
	Type   string                `json:"type"`
	Text   string                `json:"text,omitempty"`
	Source *anthropicImageSource `json:"source,omitempty"`
}

type anthropicImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

// anthropicVisionMessage is the vision call's user turn: the only message whose content is a block array;
// string-content anthropicMessage serves every other call.
type anthropicVisionMessage struct {
	Role    string                 `json:"role"`
	Content []anthropicContentPart `json:"content"`
}

// anthropicVisionRequest is the vision call's request: the shared capability-gated envelope of the base
// anthropicRequest plus parts-based messages. The outer Messages field shadows the embedded one in JSON, so
// the wire body carries the block array.
type anthropicVisionRequest struct {
	anthropicRequest
	Messages []anthropicVisionMessage `json:"messages"`
}

type anthropicThinkingConfig struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

type anthropicOutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

type cacheControlEphemeral struct {
	Type string `json:"type"`
}

type anthropicRequest struct {
	Model        string                   `json:"model"`
	MaxTokens    int                      `json:"max_tokens"`
	Messages     []anthropicMessage       `json:"messages"`
	System       string                   `json:"system,omitempty"`
	Thinking     *anthropicThinkingConfig `json:"thinking,omitempty"`
	OutputConfig *anthropicOutputConfig   `json:"output_config,omitempty"`
	StopSeq      any                      `json:"stop_sequences,omitempty"`
	Stream       bool                     `json:"stream,omitempty"`
	Temperature  *float64                 `json:"temperature,omitempty"`
	TopK         int                      `json:"top_k,omitempty"`
	CacheControl *cacheControlEphemeral   `json:"cache_control,omitempty"`
}

var anthropicManualThinkingModels = map[string]bool{
	"claude-opus-4-5": true,
}

const (
	minThinkingBudgetTokens = 1024
	maxThinkingBudgetTokens = 32000
)

func thinkingBudget(maxTokens int) int {
	budget := min(maxTokens/2, maxThinkingBudgetTokens)
	if budget < minThinkingBudgetTokens {
		return 0
	}
	return budget
}

type anthropicContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type anthropicUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

type anthropicResponse struct {
	ID           string                  `json:"id"`
	Type         string                  `json:"type"`
	Role         string                  `json:"role"`
	Content      []anthropicContentBlock `json:"content"`
	Model        string                  `json:"model"`
	StopReason   string                  `json:"stop_reason"`
	StopSequence *string                 `json:"stop_sequence"`
	Usage        anthropicUsage          `json:"usage"`
}

// NewLlmAnthropic wires the adapter; caps may be nil, in which case the
// capability gates are skipped.
func NewLlmAnthropic(logger *log.Logger, cfg config.ToolConfig, llmCfg *config.LlmConfig, caps *llm.ModelCapability, promptTemplate string, minTags int, reg *llm.Registry) (*LlmAnthropic, error) {
	return &LlmAnthropic{
		logger:         logger,
		config:         cfg,
		llmCfg:         llmCfg,
		caps:           caps,
		promptTemplate: promptTemplate,
		minTags:        minTags,
		client:         &http.Client{},
		reg:            reg,
	}, nil
}

type anthropicPassContext struct {
	System     string `json:"system"`
	UserPrompt string `json:"user_prompt"`
}

func (l *LlmAnthropic) baseURL() string {
	return l.reg.ProviderDefaultURL(l.llmCfg.Provider)
}

func (l *LlmAnthropic) applyReasoning(reqBody *anthropicRequest, maxTokens int) {
	reasoningOn := l.llmCfg.Reasoning && l.caps != nil && l.caps.CanDisableReasoning
	if !reasoningOn {
		reqBody.Thinking = &anthropicThinkingConfig{Type: "disabled"}
		return
	}

	if len(l.caps.ReasoningEffortLevels) == 0 {
		if budget := thinkingBudget(maxTokens); budget > 0 {
			reqBody.Thinking = &anthropicThinkingConfig{Type: "enabled", BudgetTokens: budget}
		}
		return
	}

	reqBody.OutputConfig = &anthropicOutputConfig{Effort: l.caps.ReasoningEffortLevels[0]}

	if anthropicManualThinkingModels[l.llmCfg.Model] {
		if budget := thinkingBudget(maxTokens); budget > 0 {
			reqBody.Thinking = &anthropicThinkingConfig{Type: "enabled", BudgetTokens: budget}
		}
		return
	}

	reqBody.Thinking = &anthropicThinkingConfig{Type: "adaptive"}
}

func (l *LlmAnthropic) applyTemperature(reqBody *anthropicRequest, temp float64) {
	if l.caps != nil && l.caps.SupportsTemperature {
		reqBody.Temperature = &temp
	}
}

// buildEnvelope assembles the capability-gated envelope every Anthropic call shares — model, output
// bound, system, streaming, caching, reasoning and temperature — leaving the messages to its caller.
func (l *LlmAnthropic) buildEnvelope(system string, maxTokens int, temp float64) anthropicRequest {
	reqBody := anthropicRequest{
		Model:        l.llmCfg.Model,
		MaxTokens:    maxTokens,
		System:       system,
		Stream:       false,
		CacheControl: &cacheControlEphemeral{Type: "ephemeral"},
	}
	l.applyReasoning(&reqBody, reqBody.MaxTokens)
	l.applyTemperature(&reqBody, temp)
	return reqBody
}

// buildRequest assembles the request every Anthropic call shares — model, max tokens, messages, system,
// caching, and the reasoning and temperature gates are set here, never at call sites.
func (l *LlmAnthropic) buildRequest(system string, messages []anthropicMessage, maxTokens int, temp float64) anthropicRequest {
	reqBody := l.buildEnvelope(system, maxTokens, temp)
	reqBody.Messages = messages
	return reqBody
}

// buildVisionRequest mirrors buildRequest with parts-based messages, so the reasoning and temperature
// gates stay identical to every other call.
func (l *LlmAnthropic) buildVisionRequest(system string, messages []anthropicVisionMessage, maxTokens int, temp float64) anthropicVisionRequest {
	return anthropicVisionRequest{
		anthropicRequest: l.buildEnvelope(system, maxTokens, temp),
		Messages:         messages,
	}
}

func (l *LlmAnthropic) doRequest(ctx context.Context, reqBody any, errLabel string) (*anthropicResponse, string, error) {
	jsonBody, err := json.Marshal(reqBody)
	if err != nil {
		return nil, "", fmt.Errorf("marshal request: %w", err)
	}

	// the deadline bounds only the HTTP round trip and body read; the pacing sleep and parsing stay outside it
	attemptCtx := ctx
	if timeout := l.config.Timeout; timeout > 0 {
		var cancel context.CancelFunc
		attemptCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	httpReq, err := http.NewRequestWithContext(attemptCtx, "POST", l.baseURL()+"/messages", bytes.NewBuffer(jsonBody))
	if err != nil {
		return nil, "", fmt.Errorf("create request: %w", err)
	}

	if l.llmCfg.Token != "" {
		httpReq.Header.Set("x-api-key", l.llmCfg.Token)
	}
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if h := l.reg.ProviderSessionHeader(l.llmCfg.Provider); h != "" {
		httpReq.Header.Set(h, llm.SessionID())
	}

	resp, err := l.client.Do(httpReq)
	defer sleepAfterRequest(ctx, l.llmCfg.RequestDelay)
	if err != nil {
		return nil, "", fmt.Errorf("send request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if ctxErr := attemptCtx.Err(); ctxErr != nil {
			return nil, "", ctxErr
		}
		return nil, "", fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		if tokErr := parseTokenLimitError(body); tokErr != nil {
			return nil, "", tokErr
		}
		if credErr := parseInsufficientCreditsError(body, resp.StatusCode, "anthropic"); credErr != nil {
			return nil, "", credErr
		}
		return nil, "", fmt.Errorf("%s: status %s: %s", errLabel, resp.Status, string(body))
	}

	var anthResp anthropicResponse
	if err := json.Unmarshal(body, &anthResp); err != nil {
		return nil, "", fmt.Errorf("decode response: %w", err)
	}

	if len(anthResp.Content) == 0 {
		return nil, "", fmt.Errorf("empty response from LLM")
	}

	var responseText strings.Builder
	for _, block := range anthResp.Content {
		if block.Type == "text" && block.Text != "" {
			responseText.WriteString(block.Text)
		}
	}

	if responseText.Len() == 0 {
		return nil, "", fmt.Errorf("no text content in response")
	}

	responseContent := strings.TrimSpace(responseText.String())
	responseContent = cleanCodeBlock(responseContent)
	return &anthResp, responseContent, nil
}

// Endpoint returns the provider and model this adapter was configured with.
func (l *LlmAnthropic) Endpoint() (string, string) {
	return l.llmCfg.Provider, l.llmCfg.Model
}

// CompleteWithImages sends the system and user prompts with the images through the Messages API and returns
// the reply text trimmed and stripped of a wrapping code fence. It refuses a model the catalog does not mark
// as vision-capable and an image whose media type the catalog does not list, so a misconfigured call fails
// before the request leaves the process. A reply truncated at the output bound fails as an output-cap error.
func (l *LlmAnthropic) CompleteWithImages(ctx context.Context, system, user string, images []ImageInput, maxOutputTokens int) (string, error) {
	if err := checkVisionCall(l.caps, l.llmCfg.Provider, l.llmCfg.Model, images); err != nil {
		return "", err
	}
	if maxOutputTokens <= 0 {
		return "", fmt.Errorf("max output tokens must be positive, got %d", maxOutputTokens)
	}
	if err := checkContentTooLarge(l.caps, system+"\n"+user); err != nil {
		return "", err
	}

	parts := make([]anthropicContentPart, 0, len(images)+1)
	parts = append(parts, anthropicContentPart{Type: "text", Text: user})
	for _, image := range images {
		parts = append(parts, anthropicContentPart{
			Type: "image",
			Source: &anthropicImageSource{
				Type:      "base64",
				MediaType: image.MediaType,
				Data:      base64.StdEncoding.EncodeToString(image.Data),
			},
		})
	}

	maxOutput := clampOutputBudget(l.caps, maxOutputTokens)
	reqBody := l.buildVisionRequest(system, []anthropicVisionMessage{{Role: "user", Content: parts}}, maxOutput, l.llmCfg.Temperature)

	resp, responseContent, err := l.doRequest(ctx, reqBody, "vision completion")
	if err != nil {
		return "", err
	}
	if resp.StopReason == "max_tokens" {
		return "", &OutputCapError{Model: l.llmCfg.Model, Cap: maxOutput}
	}
	return responseContent, nil
}

// Analyze runs the document analysis call against the Anthropic API.
func (l *LlmAnthropic) Analyze(ctx context.Context, text string, docTypes []TypeRef, peopleTypes []TypeRef, tagSuggestions []string) (*AnalysisResult, error) {
	prompt := BuildPrompt(text, docTypes, peopleTypes, tagSuggestions, l.promptTemplate, l.minTags)

	if err := checkContentTooLarge(l.caps, SystemMessage+"\n"+prompt); err != nil {
		return nil, err
	}

	reqBody := l.buildRequest(SystemMessage,
		[]anthropicMessage{
			{Role: "user", Content: prompt},
		},
		clampOutputBudget(l.caps, analysisOutputBudget),
		l.llmCfg.Temperature)

	chatResp, responseContent, err := l.doRequest(ctx, reqBody, "API error")
	if err != nil {
		return nil, err
	}

	analysisResult, err := ParseAnalysisResponse(responseContent)
	if err != nil {
		return nil, fmt.Errorf("LLM returned invalid JSON: %w\nraw: %s", err, responseContent)
	}

	analysisResult.Stats = buildTokenUsageStats(
		chatResp.Usage.InputTokens,
		chatResp.Usage.OutputTokens,
		chatResp.Usage.InputTokens+chatResp.Usage.OutputTokens,
	)
	analysisResult.Prompt = prompt

	passCtxObj := anthropicPassContext{System: SystemMessage, UserPrompt: prompt}
	ctxJSON, _ := json.Marshal(passCtxObj)
	rm := json.RawMessage(ctxJSON)
	analysisResult.PassContext = &rm

	return analysisResult, nil
}

// AnalyzeDocType refines the document type against the Anthropic API.
func (l *LlmAnthropic) AnalyzeDocType(ctx context.Context, prevResult *AnalysisResult, headTailText string, docTypes []TypeRef, metadata DocMetadata) (string, error) {
	if prevResult.PassContext == nil {
		return "", fmt.Errorf("pass context is nil")
	}

	var passCtx anthropicPassContext
	if err := json.Unmarshal(*prevResult.PassContext, &passCtx); err != nil {
		return "", fmt.Errorf("unmarshal pass context: %w", err)
	}

	assistantJSON, _ := json.Marshal(struct {
		Title    string         `json:"title"`
		Type     string         `json:"type"`
		Tags     []string       `json:"tags"`
		People   []PeopleResult `json:"people"`
		Language string         `json:"language"`
	}{
		Title:    prevResult.Title,
		Type:     prevResult.DocType,
		Tags:     prevResult.Tags,
		People:   prevResult.People,
		Language: prevResult.Language,
	})

	docTypePrompt := BuildDocTypePrompt(headTailText, docTypes, metadata)

	if err := checkContentTooLarge(l.caps, passCtx.System+"\n"+passCtx.UserPrompt+"\n"+string(assistantJSON)+"\n"+docTypePrompt); err != nil {
		return "", err
	}

	reqBody := l.buildRequest(passCtx.System,
		[]anthropicMessage{
			{Role: "user", Content: passCtx.UserPrompt},
			{Role: "assistant", Content: string(assistantJSON)},
			{Role: "user", Content: docTypePrompt},
		},
		clampOutputBudget(l.caps, analysisOutputBudget),
		0)

	_, responseContent, err := l.doRequest(ctx, reqBody, "doc type refinement")
	if err != nil {
		return "", err
	}

	var result struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(responseContent), &result); err != nil {
		return "", fmt.Errorf("LLM returned invalid JSON: %w\nraw: %s", err, responseContent)
	}
	if result.Type == "" {
		if full, perr := ParseAnalysisResponse(responseContent); perr == nil {
			return full.DocType, nil
		}
	}
	return result.Type, nil
}

// judgedAnthropic runs one judged step against the Anthropic API: the size
// gate, the messages request under the step's output bound with caching and
// reasoning, the labeled transport call, the bare-array drift log, the
// parser, and one debug line per call with label, model, candidate count
// and duration. A parse failure carries the step, the model and a bounded
// raw prefix; a typed-incomplete reply keeps its returned entries and is
// labeled with the step so the caller can salvage them.
func judgedAnthropic[T any](ctx context.Context, l *LlmAnthropic, system, prompt, label string, n int, budget func(int) int, parse func(string, int) (T, error)) (T, error) {
	var zero T
	start := time.Now()
	defer func() {
		l.logger.Debug("", "%s: model %s n=%d duration %s", label, l.llmCfg.Model, n, time.Since(start))
	}()

	if err := checkContentTooLarge(l.caps, system+"\n"+prompt); err != nil {
		return zero, err
	}

	reqBody := l.buildRequest(system,
		[]anthropicMessage{
			{Role: "user", Content: prompt},
		},
		clampOutputBudget(l.caps, budget(n)),
		0)

	_, responseContent, err := l.doRequest(ctx, reqBody, label)
	if err != nil {
		return zero, err
	}
	if isBareArray(responseContent) {
		l.logger.Debug("", "%s: model %s replied with a bare top-level array, wrapped", label, l.llmCfg.Model)
	}
	results, err := parse(responseContent, n)
	if err != nil {
		if _, ok := errors.AsType[*IncompleteReplyError](err); ok {
			return results, fmt.Errorf("%s: %w", label, err)
		}
		return zero, newReplyParseError(label, l.llmCfg.Model, responseContent)
	}
	return results, nil
}

// Adjudicate answers the same-intent pairs through the Anthropic API.
func (l *LlmAnthropic) Adjudicate(ctx context.Context, pairs []TagPairEvidence) ([]TagVerdictResult, error) {
	return judgedAnthropic(ctx, l, AdjudicationSystemMessage, BuildAdjudicationPrompt(pairs), "tag adjudication", len(pairs), judgedOutputBudget, ParseAdjudicationResponse)
}

// JudgeTagParts scores values through the Anthropic API.
func (l *LlmAnthropic) JudgeTagParts(ctx context.Context, values []string) ([]TagPartResult, error) {
	return judgedAnthropic(ctx, l, TagPartSystemMessage, BuildTagPartPrompt(values), "tag part judge", len(values), judgedOutputBudget, ParseTagPartResponse)
}

// JudgeTagCompounds classifies compounds through the Anthropic API.
func (l *LlmAnthropic) JudgeTagCompounds(ctx context.Context, candidates []string) ([]TagCompoundResult, error) {
	return judgedAnthropic(ctx, l, TagCompoundSystemMessage, BuildTagCompoundPrompt(candidates), "tag compound judge", len(candidates), judgedOutputBudget, ParseTagCompoundResponse)
}

// JudgeTagConflicts arbitrates the disagreeing compounds through the Anthropic API.
func (l *LlmAnthropic) JudgeTagConflicts(ctx context.Context, candidates []TagConflictCandidate) ([]TagConflictResult, error) {
	return judgedAnthropic(ctx, l, TagConflictSystemMessage, BuildTagConflictPrompt(candidates), "tag conflict arbiter", len(candidates), judgedOutputBudget, ParseTagConflictResponse)
}

// JudgeTagQuality scores candidates through the Anthropic API under the
// quality judge's own wider budget.
func (l *LlmAnthropic) JudgeTagQuality(ctx context.Context, text string, candidates []TagQualityCandidate) ([]TagQualityResult, error) {
	return judgedAnthropic(ctx, l, TagQualitySystemMessage, BuildTagQualityPrompt(text, candidates), "tag quality judge", len(candidates), qualityOutputBudget, ParseTagQualityResponse)
}

// JudgeTagTranslations normalizes values to English through the Anthropic API.
func (l *LlmAnthropic) JudgeTagTranslations(ctx context.Context, values []string) ([]TagTranslationResult, error) {
	return judgedAnthropic(ctx, l, TagTranslationSystemMessage, BuildTagTranslationPrompt(values), "tag translation", len(values), judgedOutputBudget, ParseTagTranslationResponse)
}

// JudgeTagAudit decides the flagged dimensions' applicability through the Anthropic API.
func (l *LlmAnthropic) JudgeTagAudit(ctx context.Context, text string, candidates []TagAuditCandidate) ([]TagAuditResult, error) {
	return judgedAnthropic(ctx, l, TagAuditSystemMessage, BuildTagAuditPrompt(text, candidates), "tag audit judge", len(candidates), judgedOutputBudget, ParseTagAuditResponse)
}

// JudgeTagPhraseFolds answers the residual phrase-context fold questions through the Anthropic API.
func (l *LlmAnthropic) JudgeTagPhraseFolds(ctx context.Context, candidates []TagPhraseFoldCandidate) ([]TagPhraseFoldResult, error) {
	return judgedAnthropic(ctx, l, TagPhraseFoldSystemMessage, BuildTagPhraseFoldPrompt(candidates), "tag phrase fold judge", len(candidates), judgedOutputBudget, ParseTagPhraseFoldResponse)
}

// JudgeTagIdentity decides canonical forms through the Anthropic API.
func (l *LlmAnthropic) JudgeTagIdentity(ctx context.Context, candidates []TagIdentityCandidate) ([]TagIdentityResult, error) {
	return judgedAnthropic(ctx, l, TagIdentitySystemMessage, BuildTagIdentityPrompt(candidates), "tag identity judge", len(candidates), judgedOutputBudget, ParseTagIdentityResponse)
}

// JudgeTagRelations gates fold proposals through the Anthropic API before the fold judge sees them.
func (l *LlmAnthropic) JudgeTagRelations(ctx context.Context, candidates []TagRelationCandidate) ([]TagRelationResult, error) {
	return judgedAnthropic(ctx, l, TagRelationSystemMessage, BuildTagRelationPrompt(candidates), "tag relation gate", len(candidates), judgedOutputBudget, ParseTagRelationResponse)
}
