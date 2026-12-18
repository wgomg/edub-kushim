# Developer Guide — LLM Integration and Enrichment

This guide explains how edub-kushim talks to LLM providers: the content
analyzer adapters (Anthropic + OpenAI-compatible), the prompt contract, JSON
result parsing, the error taxonomy (with the token/credit handling that
drives batch pausing), the model catalog registry, and the enricher pipeline
that ties it all to documents.

Audience: developers touching `internal/llm/analyzer/`,
`internal/llm/`, `internal/enrichment/`, or the `enricher.*` config, or anyone
adding a new model/provider.

---

## Table of contents

1. [Orientation](#1-orientation)
2. [The analyzer contracts](#2-the-analyzer-contracts)
3. [The prompt contract](#3-the-prompt-contract)
4. [The Anthropic adapter](#4-the-anthropic-adapter)
5. [The OpenAI-compatible adapter](#5-the-openai-compatible-adapter)
6. [JSON parsing and validation](#6-json-parsing-and-validation)
7. [The error taxonomy](#7-the-error-taxonomy)
8. [Token estimation](#8-token-estimation)
9. [The model catalog and registry](#9-the-model-catalog-and-registry)
10. [The enricher pipeline](#10-the-enricher-pipeline)
11. [Configuration knobs](#11-configuration-knobs)
12. [Gotchas](#12-gotchas)

---

## 1. Orientation

The enrichment step analyzes a document's text and produces structured
metadata — title, document type, tags, people, language — via an LLM. The
pieces:

| Piece | Files | Role |
|---|---|---|
| `Analyzer` / `TagAdjudicator` / `TagLexicalGate` / `TagQualityJudge` / `VisionAnalyzer` interfaces | `analyzer/adapter.go` | the four runner role contracts (analysis, semantic judging, context-free gate, document reading) and the image-input completion contract |
| Anthropic adapter | `analyzer/llm_anthropic.go` | Claude via `POST /messages` |
| OpenAI-compatible adapter | `analyzer/openai_compatible.go` | anything with a `/chat/completions` API |
| Prompt, parse and gate logic | `analyzer/prompt.go` · `analyzer/facets.go` · `analyzer/gates.go` · the per-step files | system prompt, template, JSON cleaning, pre-flight errors, judged-step prompts/parsers |
| Model catalogs | `llm/registry.go` + `provider_catalog.json`/`model_catalog.json` | provider endpoints and per-model capabilities |
| The enricher | `internal/enrichment/enricher.go` | orchestrates: reduce → match → analyze → persist |
| Task handler | `internal/enrichment/enrich.go` | the `enrich` task type |

Flow: a document's text is reduced (TextRank — see
`algorithms.md`), tag-matched (see
`semantic-matching.md`), analyzed by the LLM, and the result
is validated and persisted. If the LLM provider reports exhausted credits,
the whole batch pauses (§10).

---

## 2. The analyzer contracts

`internal/llm/analyzer/adapter.go:33-133`:

```go
type TypeRef struct {
  Name        string
  Description string
}

type Analyzer interface {
  Analyze(ctx context.Context, text string, docTypes []TypeRef, peopleTypes []TypeRef, tagSuggestions []string) (*AnalysisResult, error)
  AnalyzeDocType(ctx context.Context, prevResult *AnalysisResult, headTailText string, docTypes []TypeRef, metadata DocMetadata) (string, error)
}

type TagAdjudicator interface {
  Adjudicate(ctx context.Context, pairs []TagPairEvidence) ([]TagVerdictResult, error)
  JudgeTagConflicts(ctx context.Context, candidates []TagConflictCandidate) ([]TagConflictResult, error)
  JudgeTagPhraseFolds(ctx context.Context, candidates []TagPhraseFoldCandidate) ([]TagPhraseFoldResult, error)
  JudgeTagIdentity(ctx context.Context, candidates []TagIdentityCandidate) ([]TagIdentityResult, error)
  JudgeTagRelations(ctx context.Context, candidates []TagRelationCandidate) ([]TagRelationResult, error)
}

type TagLexicalGate interface {
  JudgeTagParts(ctx context.Context, values []string) ([]TagPartResult, error)
  JudgeTagCompounds(ctx context.Context, candidates []string) ([]TagCompoundResult, error)
  JudgeTagTranslations(ctx context.Context, values []string) ([]TagTranslationResult, error)
}

type TagQualityJudge interface {
  JudgeTagQuality(ctx context.Context, text string, candidates []TagQualityCandidate) ([]TagQualityResult, error)
  JudgeTagAudit(ctx context.Context, text string, candidates []TagAuditCandidate) ([]TagAuditResult, error)
}

type ImageInput struct {
  MediaType string
  Data      []byte
}

type VisionAnalyzer interface {
  CompleteWithImages(ctx context.Context, system, user string, images []ImageInput, maxOutputTokens int) (string, error)
}

type AnalysisResult struct {
  Title       string           `json:"title"`
  DocType     string           `json:"type"`
  Tags        []string         `json:"tags"`
  TagDetails  []TagDetail      `json:"tag_details,omitempty"`
  People      []PeopleResult   `json:"people"`
  Language    string           `json:"language"`
  Stats       *json.RawMessage `json:"stats"`
  Prompt      string           `json:"prompt"`
  PassContext *json.RawMessage `json:"-"`
}
```

The runner holds one value per role: `Analyzer` for the analysis calls, `TagAdjudicator`
for the semantic passes served by the model configured under
`enricher.tag_adjudicator`, `TagLexicalGate` for the context-free gate passes under
`enricher.tag_lexical_gate`, and `TagQualityJudge` for the document-reading calls under
`enricher.tag_quality`. Both client implementations satisfy all five; the vision
contract is used by the runner's `ocrlangdetect` capability for pre-OCR language
detection ([ocr-pipeline.md §3](ocr-pipeline.md#pre-ocr-language-detection)). The bullets
below describe the methods and result fields individually.

- `Analyze` — the main call: full text (already reduced), the known document
  types and people types (to constrain the answer), and tag suggestions (the
  semantic matcher's output). Both type lists are `TypeRef` values — the name
  and description each prompt line renders — so the interface carries no
  persistence type.
- `AnalyzeDocType` — a **second, cheaper call** that re-evaluates only the
  document type using the head/tail of the full text (§10). It receives the
  previous result so it can replay the conversation (§4).
- `Adjudicate` — classifies gate subjects against the same-intent test by a
  typed relation (`same_concept` / `near_synonym` / `distinct` / `uncertain`)
  plus a `canonical` direction (`query` / `target` / `tie`) for `same_concept`,
  with a temperature-0 request built from `BuildAdjudicationPrompt`
  and parsed by `ParseAdjudicationResponse` (structured output where the
  provider supports it). Used by the tag adjudicator when
  `enricher.tag_adjudicator.enabled` is true; see the
  [semantic matching guide](semantic-matching.md#identity-adjudication).
- `JudgeTagParts` — the split gate's parts pass: decides whether each value, on
  its own, names a subject a searcher would filter by, with a temperature-0
  request built from `BuildTagPartPrompt` and parsed by
  `ParseTagPartResponse` (an entry without a complete dimensional answer is
  missing; a truncated reply carries its entries alongside
  `*IncompleteReplyError`). Used by the enricher's decomposition step under
  `enricher.tag_lexical_gate` (active while `enricher.tag_adjudicator.enabled` is
  true).
- `JudgeTagCompounds` — the split gate's compound pass: reads what each
  compound phrase denotes (`named_unit` / `composition` / `no_dimension`, plus
  an abstention) with a temperature-0 request built from
  `BuildTagCompoundPrompt` and parsed by `ParseTagCompoundResponse` (an entry
  outside the trichotomy is missing; a truncated reply carries its entries
  alongside `*IncompleteReplyError`). Used by the enricher's decomposition step
  and the reconciliation compound sweep under the same section.
- `JudgeTagTranslations` — the language guard's judged translation: returns each
  value's English canonical form, or the value unchanged when it is already
  English, with a temperature-0 request built from `BuildTagTranslationPrompt` and
  parsed by `ParseTagTranslationResponse`. Used by the language guard under
  `enricher.tag_lexical_gate`.
- `JudgeTagConflicts` — the split gate's conflict arbiter: settles the compounds
  whose constituent verdicts disagree with the compound reading (`split` /
  `keep` / `defer`) with a temperature-0 request built from
  `BuildTagConflictPrompt` and parsed by `ParseTagConflictResponse` (an entry
  without a recognized action is missing; a truncated reply carries its entries
  alongside `*IncompleteReplyError`). Used by the composition gate when the parts
  and compound passes disagree, under `enricher.tag_adjudicator.enabled`; a
  defer or an unavailable arbiter keeps the `conflicting_evidence` hold.
- `JudgeTagIdentity` — answers the three binary canonical-form criteria for a
  flagged candidate (`fold_to_base`, `fold_preserves_denotation`,
  `conventional_form`) with a temperature-0 request built from
  `BuildTagIdentityPrompt` and parsed by `ParseTagIdentityResponse` (a
  candidate without a complete verdict is missing, and a truncated reply
  returns its answers alongside `*IncompleteReplyError`). Used by the tag gate
  when `enricher.tag_adjudicator.enabled` is true.
- `JudgeTagRelations` — screens a mechanically proposed fold pair for semantic
  relatedness (`related` / `unrelated`) with a temperature-0 request built from
  `BuildTagRelationPrompt` and parsed by `ParseTagRelationResponse` (a pair without
  a complete verdict is missing, and a truncated reply returns its answers alongside
  `*IncompleteReplyError`). The prompt carries the proposal class and, when the
  anchor ranked, the matcher similarity as weak evidence. An `unrelated` answer drops
  the proposal and writes no fold evidence; only `related` candidates reach
  `JudgeTagIdentity`. Used by the tag gate when `enricher.tag_adjudicator.enabled` is true.
- `JudgeTagQuality` — judges novel tags against the dimension rubric
  (`subject_matter`, `dimension`, `person_class`, `atomic`,
  `not_form_genre`, plus the optional `defer` abstention); `person_class` answers one of
  `not_person`, `real_individual`, `mythological_or_legendary`, `fictional` or `uncertain`,
  and any other value counts as missing. It uses a temperature-0
  request built from
  `BuildTagQualityPrompt` (the reduced document text scoped to the
  `subject_matter` question, plus one line per candidate
  with its term and typed category) and
  parsed by `ParseTagQualityResponse` (a missing or partially specified
  verdict for any candidate is an incomplete reply, never a silent rejection;
  an omitted `defer` reads as false). Used by the enricher when
  `enricher.tag_quality.enabled` is true; see the
  [semantic matching guide](semantic-matching.md#rubric-judge-for-novel-tags).
- `JudgeTagAudit` — the completeness audit's applicability call: decides whether
  each flagged dimension is a subject the document is about, reading the reduced
  document text and abstaining when unclear, with a temperature-0 request built
  from `BuildTagAuditPrompt` and parsed by `ParseTagAuditResponse`. Served by the
  same instance, model, and timeout as `JudgeTagQuality`, so the audit can judge
  with the adjudicator disabled; a schedule with no resolved endpoint runs without
  a judge and leaves the flagged dimensions for review.
- `CompleteWithImages` — sends a text prompt with page images (`ImageInput` carries
  the wire media type and the raw bytes) to a cataloged vision-capable model and
  returns the reply text trimmed and stripped of a wrapping code fence. It refuses
  an uncataloged model, an image without media type or bytes, and a media type the
  catalog's list rejects; a reply stopped at the output bound returns
  `*OutputCapError`.
- `TagDetails` — the typed mirror of `Tags`, one `{term, category}` entry per
  annotated tag. `category` is folded to `topic` / `form_genre` / `place` /
  `person` / `work` / `other` (a missing or unknown value becomes `other`),
  and a plain-string tag entry yields no detail at all — an unannotated
  emission, not a defaulted category. Consumed once by the enricher's facet
  gate (`SeparateFacets`, §10) and the quality judge's feature pass — never
  persisted or returned to clients.
- `PassContext` (`json:"-"`) carries the exact system+user prompts from the
  first call so the second call can replay them — never serialized to the
  API response.
- `Stats` carries the token usage, persisted as the `stats` member of the
  enrich task result — the stored payload is the
  `{"stats": …, "counts": …}` envelope, where `counts` carries the
  per-document admission tallies (assignments, births, promotions, rejects,
  defers, composition dispositions) the batch settle bookend aggregates.

The factories (`adapter.go:151-219`) require the model registry, look up the
configured provider/model capabilities, and share one adapter switch on
`Llm.Adapter`: `"anthropic"` → the Anthropic adapter, anything else → the
OpenAI-compatible adapter (the default branch — unknown adapter names silently
mean "openai-compatible"). `NewAnalyzer` takes the prompt template and minimum
tag count the analysis calls render and builds the Runner's `contentanalyzer`
capability (including its fallbacks); `NewTagAdjudicator`, `NewTagLexicalGate`, and
`NewTagQualityJudge` build the three judged roles for the Runner's `tagjudge`
capability and take no analysis prompt settings. `NewVisionAnalyzer` builds the
vision contract with the same registry and no analysis prompt settings.

---

## 3. The prompt contract

### The system message

`prompt.go:11`:

```go
const SystemMessage = "You are a helpful assistant specialized in document analysis and metadata extraction"
```

### The default prompt template

`prompt.go:13-21` — a Go `text/template` (not a string concat), the heart
of the extraction contract:

```
Analyze the excerpts of a document provided below and extract the following data:
- Document title: The title as written in the document, in excerpts language, copied verbatim — never invent or append wording of your own; colons and subtitles are legitimate only when the original title itself has one. If no title line appears in the excerpts, use the first substantive line of the text as the title, still copied verbatim. Truncate to {{.TitleMaxRunes}} characters if longer
{{.DocTypePrompt}}
- Tags: At least {{.MinTags}} tags naming the broad subjects the document is about — the topics a reader would use to find other documents like this one. English only. ... Tags describe subject matter only; what the document is as a publication — its publishing format (a book, article, tutorial, report) — belongs in the document type field, never in tags. A genre or art form (poetry, science fiction, autobiography) is subject matter and may be a tag. Tags are never specific people or works. A place may be a tag only when it denotes a country or a continent — including contested or partially recognized states such as 'palestine' or 'taiwan' — never a city, province, region, or other sub-national place. ... When the parts of a phrase each name a subject that would work as a tag on its own, emit the parts as separate tags instead of the phrase — 'russia' and 'history', not 'russian history'; ... A phrase that names one subject its parts cannot compose stays whole ('cold war', 'internet of things', 'black bloc', '19th century', 'air fryer'). ... Each tag is an object with keys: term, category. Category is exactly one of: topic (subject matter), form_genre (the document's publishing format), place, person, work, other. Do not emit tags like these: 'literary anthology' (a form — it belongs in the document type), 'racial scapegoating' (an argument specific to this document), 'newfoundland' (a sub-national place — only countries and continents may be tags).{{.TagsPrompt}}
- People: People associated with the document. For each person provide: name (the person's name in their own native script/language ...), name_romanized (...), and a type from the list below. ...
{{.PeoplePrompt}}- Language: 3-letter ISO 639-2 code (e.g. 'eng','spa','jpn',...). Detect the primary language even from noisy or mixed text. Only use 'und' as a last resort ...

Return ONLY a json string without any explanations, numbers, additional text, text formatting or text/code blocks, with keys: title, type, tags (array of objects with keys: term, category), people (array of objects with keys: name, name_romanized, type), language.

Document Excerpts: {{.Text}}
```

Design points:

- **The output contract is spelled out in the prompt**: "Return ONLY a json
  string ... with keys: title, type, tags, people, language" — with tags as
  typed objects (`term`, `category`). The adapters parse
  that shape and the older plain-string array alike (§6).
- **Titles are copied, never composed**: the model returns the document's
  own title verbatim — no invented subtitles, summaries, or appended
  clauses; colons/subtitles are legitimate only when the original title has
  one. With no title line in the excerpts, it falls back to the first
  substantive line of the text, also verbatim. The title cap in the
  prompt is guidance; `enricher.go` truncates server-side regardless.
- **The constraint lists are injected** as template sub-blocks:
  `documentTypePrompt` (`"- Document type: choose one of the following:\n  -
  %s (%s)\n"` per type, `prompt.go:79-86`), `peopleTypePrompt`
  (`"  Available types:\n    - %s (%s)\n"`, `prompt.go:70-77`), and
  `tagsPrompt` (`" Every tag must either come from this list of existing tags
  or be a defensible standard subject term that this document specifically
  warrants: '%s'"`, `prompt.go:88-97` — the semantic-matcher suggestions,
  comma-joined).
- **Tag count is a floor, not a range**: the prompt asks for "At least
  `min_tags`" tags (`enricher.contentanalyzer.min_tags`, default 3) and the
  post-processing filter applies no count cap; the size of the matcher
  suggestion list reaching the prompt is bounded by
  `enricher.tagmatcher.top_n` (default 15, minimum 3). The prompt forbids
  merging concepts with a conjunction and
  instructs compound decomposition — when each part of a phrase would work as
  a tag on its own, the parts are emitted instead of the phrase, while fixed
  names and set phrases stay whole. It also states the facet rule — tags
  describe subject matter, publishing formats belong in the document type, and a
  place is a tag only for countries and continents — plus one-line negative
  exemplars for each known failure mode (`literary anthology`,
  `racial scapegoating`, `newfoundland`).
- **`customTemplate` overrides** when set in config
  (`ContentAnalyzer.PromptTemplate`); **any parse/execute error falls back
  silently to the default** (`prompt.go:45-48, 60-65`) — a broken custom
  template degrades, it doesn't crash.
- **Head/tail and metadata** feed the second call (§10):
  `BuildDocTypePrompt` (`prompt.go:143-159`) asks to re-evaluate the type
  from "the opening and closing sections of the full document", with context
  like `"600 total words, 12 pages, application/pdf"` (`DocMetadata.Format`,
  `prompt.go:124-139`).

---

## 4. The Anthropic adapter

`llm_anthropic.go`. Request shape highlights (`llm_anthropic.go:50-62`): the
struct has fields for `stop_sequences`, `stream`, `top_k` — **declared but
never set** (streaming is hardcoded off, no stop sequences, no top-k).
`buildRequest` (`llm_anthropic.go:167-179`) sets the envelope — model, max
tokens, messages, system, `stream: false`, `cache_control: {type:
"ephemeral"}` — then applies the reasoning and temperature gates; every call
site goes through it:

```go
reqBody := l.buildRequest(SystemMessage,
  []anthropicMessage{
    {Role: "user", Content: prompt},
  },
  clampOutputBudget(l.caps, analysisOutputBudget),
  l.llmCfg.Temperature)
```

`doRequest` (`llm_anthropic.go:181-244`) sets the headers (`x-api-key`,
`anthropic-version: 2023-06-01`, `Content-Type`, `Accept`, plus the
catalog-declared session header when present) and decodes the response.

Anthropic-specific rules the adapter encodes:

- **`max_tokens` is mandatory** — every call passes a per-call-type output
  budget: the analysis family (`Analyze`, `AnalyzeDocType`) 4096, each judged
  step `512 + 128 × candidates`. `clampOutputBudget` caps the budget at the
  catalog's `MaxOutputTokens` when set; an uncataloged model keeps the budget
  as-is, so every call is bounded even without a catalog entry.
- **`system` is a top-level field**, not a message role.
- **`anthropic-version: 2023-06-01`** header, `x-api-key` auth (only when a
  token is set).
- **Prompt caching**: `cache_control: {type: "ephemeral"}` on both calls —
  the system prompt + first user turn are cached across requests.
- **Thinking modes** (`applyReasoning`, `llm_anthropic.go:129-153`),
  catalog-gated by `caps.CanDisableReasoning` and `ReasoningEffortLevels`:
  - reasoning off (the programmatic-only toggle defaults to off) →
    `thinking: disabled`;
  - reasoning on, model without effort levels → `thinking: enabled` with a
    `budget_tokens` of `min(maxTokens/2, 32000)` (floor 1024,
    `llm_anthropic.go:75-81`);
  - reasoning on, model with effort levels → `output_config: {effort}` at the
    **lowest cataloged level**, plus `thinking: enabled` **only for
    `claude-opus-4-5`**, which requires a manual budget alongside
    `output_config` (`anthropicManualThinkingModels`,
    `llm_anthropic.go:66-68`).
- **Temperature is catalog-gated**: only sent when
  `caps.SupportsTemperature` (`applyTemperature`, `llm_anthropic.go:158-162`)
  — newer models don't accept it. The doc-type call passes `temp = 0`.

Response parsing (`llm_anthropic.go:181-244`): content blocks with
`block.Type == "text"` are joined in `doRequest`, then `Analyze`
(`llm_anthropic.go:246-283`) runs `ParseAnalysisResponse` (§6) over the
cleaned text; usage → `Stats`; the full prompt is persisted in `Prompt`;
`PassContext` serializes `{system, user_prompt}` for the replay.

**`AnalyzeDocType` replays the conversation** (`llm_anthropic.go:286-337`):

```go
Messages: []anthropicMessage{
  {Role: "user", Content: passCtx.UserPrompt},
  {Role: "assistant", Content: string(assistantJSON)},
  {Role: "user", Content: docTypePrompt},
},
```

— original user turn, then the previous assistant answer (built from the
first result), then the new head/tail question. The call carries the
analysis-family budget (`clampOutputBudget(l.caps, analysisOutputBudget)`)
even though the answer is a single `type` field. Parsing tolerates both a bare
`{"type": "..."}` and a full `AnalysisResult` (`llm_anthropic.go:331-336`).

---

## 5. The OpenAI-compatible adapter

`openai_compatible.go` targets any `/chat/completions` API, plus the Responses
API (`/responses`) for catalog entries that set `uses_responses_endpoint`.
Request build (`buildRequestBody`, `openai_compatible.go:116`, delegating to
`buildRequest`, `openai_compatible.go:125`):

```go
func (l *LlmOpenAiCompatible) buildRequestBody(system, user, assistant string, temp float64, maxOutput int) map[string]any {
  return l.buildRequest(l.buildRequestMessages(system, user, assistant), temp, maxOutput)
}

func (l *LlmOpenAiCompatible) buildRequest(messages []openaiChatMessage, temp float64, maxOutput int) map[string]any {
  if l.caps != nil && l.caps.UsesResponsesEndpoint {
    return l.buildResponsesRequest(messages, temp, maxOutput)
  }
  body := map[string]any{
    "model":    l.llmCfg.Model,
    "messages": messages,
    "stream":   false,
  }
  outputField := "max_tokens"
  if l.caps != nil && l.caps.UsesMaxCompletionTokens {
    outputField = "max_completion_tokens"
  }
  body[outputField] = maxOutput
  if l.caps != nil && l.caps.SupportsTemperature {
    body["temperature"] = temp
    body["top_p"] = 1
  }
  if l.caps != nil && l.caps.SupportsStructuredOutput {
    body["response_format"] = &openaiResponseFormat{Type: "json_object"}
  }
  l.addThinkingConfig(body)
  return body
}
```

- Auth: `Authorization: Bearer <token>`; endpoint `baseURL() + "/chat/completions"`,
  or `baseURL() + "/responses"` for the Responses dialect.
- **`response_format: {type: "json_object"}`** only when the catalog says the
  model supports structured output — the API-level enforcement of the
  "return ONLY json" prompt instruction. Responses-dialect entries express the
  same intent as `text.format: {format: {type: "json_object"}}`.
- **The output-bound field is catalog-gated** — every chat call sends its
  output budget as `max_tokens`, or as `max_completion_tokens` when the
  catalog entry sets `uses_max_completion_tokens` (the OpenAI GPT-5 family
  rejects `max_tokens`). Responses-dialect entries always send
  `max_output_tokens`.
- **The Responses dialect** (`buildResponsesRequest`,
  `openai_compatible.go:161-186`) moves the system message to the top-level
  `instructions`, turns the remaining messages into `input`, and pins
  `store: false` (the pipeline is stateless and replays its own context).
  `decodeResponse` (`openai_compatible.go:293-338`) folds the Responses body
  back into the chat-completions shape — joining every `output_text` block of
  the `message` output items, skipping reasoning items, mapping usage, and
  reading an `incomplete` reply whose `incomplete_details.reason` is
  `max_output_tokens` as `finish_reason: "length"` so the output-cap check
  fires — leaving `Analyze`, `AnalyzeDocType` and the judged helper
  dialect-agnostic.
- **Reasoning knobs are catalog data** (`addThinkingConfig`,
  `openai_compatible.go:185-253`): each model entry names its vendor's request
  shape. `reasoning_toggle` is the dot-separated field that switches reasoning
  and the `on`/`off` value each state takes (a string or a boolean);
  `reasoning_effort_field` is the field that carries the level, empty when the
  toggle alone does the work. The default catalog declares
  `thinking: {type: enabled|disabled}` for DeepSeek and Z.AI,
  `enable_thinking: true|false` for Alibaba, plus `reasoning_effort` for
  DeepSeek; every other entry falls back to `reasoning_effort`.

  A model that can disable reasoning (`disable_reasoning: true`) takes the
  entry's `off` form while the reasoning toggle is off; without a toggle it
  sends `reasoning_effort: "none"` instead. A model that cannot disable
  reasoning always runs at its lowest cataloged effort, or sends no knob when
  it catalogs no effort levels. On the Responses dialect `reasoning.effort` is
  the only knob: the lowest level enables it and `none` disables it. The
  programmatic-only `Reasoning` toggle forces the enable form. A new vendor
  shape is data, not code: set the two fields on the entry — the catalog
  editor's Autofill proposes them for the providers the embedded defaults
  know.

`Analyze` and `AnalyzeDocType` mirror the Anthropic flow: same template,
same 3-turn replay, `temperature = 0` for refinement, same lenient `Type`
fallback.

---

## 6. JSON parsing and validation

Both adapters parse with the same three steps — no regex extraction, no JSON
Schema:

1. `strings.TrimSpace` on the response text.
2. `cleanCodeBlock` (`internal/llm/analyzer/text.go`) — strips
   `` ```json `` / `` ``` `` fences and trims.
3. `ParseAnalysisResponse` (`facets.go:51-91`) — decodes the wire shape
   (`title`, `type`, `tags`, `people`, `language`) and normalizes `tags`
   element by element: a JSON string becomes a tag with `category: other`; an
   object must carry a non-empty `term`, and its `category` is folded to the
   known set (missing or unknown → `other`). Mixed arrays parse element-wise
   and unparseable elements are skipped; a `tags` value that is not an array
   fails the whole parse, and a missing/`null` `tags` key yields empty slices.

If the top-level decode fails, the error embeds the raw text:
`"LLM returned invalid JSON: %w\nraw: %s"` (`llm_anthropic.go:265-268`) — the
raw response goes into the error so the failure is debuggable from the task
log. The `AnalyzeDocType` fallback for a response with no `type` key re-parses
through the same helper, so an object-shaped response still yields its
`DocType`.

The six judged parsers (`ParseAdjudicationResponse`, `ParseTagPartResponse`,
`ParseTagCompoundResponse`, `ParseTagConflictResponse`, `ParseTagQualityResponse`,
`ParseTagIdentityResponse`) run the same clean-then-decode steps with two tolerances for
replies that drift from the prompt's envelope: a bare top-level JSON array is wrapped under
the step's envelope key (`pairs`, `values`, `compounds`, `items`, `tags`, `terms`) before
decoding, and an entry that omits `index` is placed at its array position. A
present index is still range-checked and entries beyond the candidate count are
dropped; an entry that lacks a complete verdict counts as missing, and all six
parsers return one result per entry alongside a shared `*IncompleteReplyError`
(`Missing` lists the missing indices) whenever any is missing, so callers
salvage the entries they did read and defer only the rest. Both bridges log a
DEBUG drift line naming the model when the reply
is a bare array, and every judged call logs one DEBUG line with its step
label, model, candidate count and duration. Before parsing, the OpenAI side
turns a reply stopped at the output bound (`finish_reason: "length"`) into an
`OutputCapError` carrying the model and the effective cap. A parse failure is
a `ReplyParseError` carrying the step, the model, the raw reply's total length
and its first 2048 bytes — never the full body.

Validation happens *upstream* of parsing, in the enricher (§10): tags are
filtered/normalized, people canonicalized, doc type checked against the
known list, language checked. The LLM's word is never persisted raw.

---

## 7. The error taxonomy

Five typed errors in `gates.go`, each with a distinct recovery path:

```go
type ContentTooLargeError struct {       // pre-flight: estimated tokens > model budget
  EstimatedTokens int
  MaxInputTokens  int
}
type TokenLimitError struct {            // provider rejected: context length exceeded
  MaxTokens       int
  RequestedTokens int
  RawBody         string
}
type OutputCapError struct {             // provider stopped at the request's output bound
  Model string
  Cap   int
}
type ReplyParseError struct {            // judged reply failed to parse
  Step      string
  Model     string
  RawLen    int
  RawPrefix string
}
type InsufficientCreditsError struct {   // 402/429: billing problem
  Provider   string
  HTTPStatus int
  RawBody    string
}
```

- **`ContentTooLargeError`** — thrown *before* the HTTP call by
  `checkContentTooLarge` (`gates.go:144`): `estimateTokens(prompt) >
  caps.MaxInputTokens`. Skipped when the catalog lacks a max-input value.
- **`TokenLimitError`** — parsed from the provider's error body with a regex
  (`gates.go:140`):

```go
var tokenLimitRE = regexp.MustCompile(
  `maximum context length is (\d+) tokens.*?you requested (?:about )?(\d+) tokens`,
)
```

- **`InsufficientCreditsError`** (`gates.go:117`) — **HTTP 402 or 429** is
  a credit error for any provider; plus the Alibaba arrearage quirk: HTTP 400
  with `"arrearage"` in the body (provider `alibaba` or its legacy `qwen`
  name).
- **`OutputCapError`** — the provider stopped at the requested output bound
  (`finish_reason: "length"`); the judged call fails instead of handing the
  truncated body to the parser. Never retried.
- **`ReplyParseError`** — a judged reply failed to parse; it carries the
  step, the model, the raw reply's total length and a bounded 2048-byte
  prefix, so a degenerate reply cannot flood the log. Never retried.

Both adapters return these typed errors; **there is no retry inside the
adapters** — each `doRequest` is a single HTTP request. Retry decisions live in
the Runner: `ClassifyLlmError` (`internal/llm/analyzer/gates.go`) answers
`Retry` (transport and generic provider failures, empty responses, deadline
expiry), `NextEndpoint` (credit exhaustion — no retry, move on to the next
fallback) or `Abort` (cancellation, oversized prompts, provider token limits,
unparseable, incomplete or truncated replies). Each attempt is bounded by its
own deadline scoped to the HTTP round trip — request build, `client.Do` and the
body read (`config.ToolConfig.Timeout`, taken from the section's `timeout` at
construction); prompt building, reply parsing and the `request_delay` pacing
sleep run outside it. The adapters' `http.Client` deliberately has no timeout of
its own.

**Provider fallback** — when `enricher.contentanalyzer.fallbacks` is configured
(a list of `{enabled, llm}` blocks), the Runner builds one `Analyzer`
per **enabled** entry (`NewAnalyzer`, same prompt settings) and keeps them in
list order. `AnalyzeContent` and `AnalyzeDocType` walk the endpoints with the
shared classifier: each endpoint — primary and every fallback — is retried up to
`enricher.contentanalyzer.max_retries` times (default 3, `0`–`10`; `0` = off),
and every attempt gets its own fresh deadline plus its own `request_delay` sleep
after the request. A retryable failure consumes the endpoint's budget; a credit
error skips the rest of that budget and moves straight to the next fallback; an
aborting failure stops the walk. When every endpoint fails, the **last** error
(e.g. an `InsufficientCreditsError` naming the last failing provider) is what the
enricher sees — so the batch pauses on credit errors only when the primary
**and all** enabled fallbacks end in a credit error.

**Judged-call retry and credit policy** — the judged steps bypass the
provider fallback chain and use their section's own `max_retries` (default 3,
`0`–`10`, `0` = off) against their single endpoint, with a fresh HTTP-scoped
deadline per attempt. The runner retries only failures the classifier marks
`Retry`: transport and generic provider failures, empty responses, and deadline
expiry. `ReplyParseError`, `OutputCapError`, `IncompleteReplyError`,
`TokenLimitError`, `ContentTooLargeError` and `context.Canceled` are never
retried (an incomplete reply's omission is systematic, so a retry would
re-omit). Credit exhaustion never retries: it propagates out of the step so the
enricher's `creditPause` turns it into the batch pause (governed by
`pause_on_credit_error`), and the identity and pair loops abort immediately
instead of spending more calls on the dead account. Every other non-retryable
failure degrades per step — the affected tags are kept, born provisional or
deferred — with a WARN naming the candidates; an `IncompleteReplyError` instead
salvages the entries the reply did return and defers only the missing ones, with
a WARN naming them.

---

## 8. Token estimation

`estimateTokens` (`internal/llm/analyzer/text.go`) approximates token
counts without a tokenizer; it feeds the pre-flight `checkContentTooLarge` and
the enricher's shrink-and-retry loop (§10). Full mechanics and accuracy
caveats: `algorithms.md` §12.

---

## 9. The model catalog and registry

The provider and model catalogs live in the config directory as
`provider_catalog.json` and `model_catalog.json`; `internal/llm/registry.go`
reads them from there and nowhere else. The binary embeds one default copy of
each (`//go:embed`) and uses it only to seed a missing file: when a catalog
file does not exist yet, its default is validated together with the other
catalog and written to the config directory once the combined result loads,
so a failing load never creates files. An existing file is never overwritten
or replaced — user edits are authoritative. `provider_catalog.json` defines
providers — `provider`, `adapter`, `official_url`, optional `session_header`
— and `model_catalog.json` defines their models: `provider`, `model_id`,
`display_name`, the token limits, the capability flags
(`max_input_tokens`, `max_output_tokens`, `disable_reasoning`,
`reasoning_efforts`, `supports_structured_output`, `supports_temperature`,
`supports_prompt_caching`, `supports_vision`, `image_media_types` (the accepted
image media types, when a source publishes them), `uses_max_completion_tokens`
(the OpenAI GPT-5 family rejects `max_tokens`; the flag makes the adapters send
the output budget as `max_completion_tokens`), and `uses_responses_endpoint`
(the entry is served only over the Responses API)), and the optional vendor reasoning
shape (`reasoning_toggle`, `reasoning_effort_field`; see §5). Both files are
versioned wrapper objects (`{"version": 1, "providers": [...]}` /
`{"version": 1, "models": [...]}`) and may carry an ignored `_comment` hint
key; the seeded defaults point at
[models.dev/providers](https://models.dev/providers/) for provider and model
documentation. Eight providers ship in the default catalog: openai, deepseek,
mistral, anthropic, alibaba, zai, opencode-go, opencode. The legacy names
`qwen` and `zhipu` resolve to `alibaba` and `zai` when the catalog does not
define them, so configurations written against the old defaults keep working.
The provider catalog's `official_url` is how the adapters know the endpoint,
and providers that declare `session_header` receive the process-stable
`llm.SessionID()` in that header on every request (both adapters set it; the
opencode gateways ask for `x-opencode-session`, which they use for request
routing and prompt caching):

```go
key := modelKey(provider, modelID)
i, ok := r.index[key]
...
return entryToCapability(entry)
```

(`registry.go:523-533`). Loading validates each file's version (`1`, any
other or missing value fails before entry validation), the required fields
(`provider`, `adapter`, `official_url` for providers; `provider`,
`model_id` for models), and rejects a model whose provider is absent from
the provider catalog. Duplicate keys within one file follow array order (the
last entry wins). Lookups feed the API surface (`ModelsForProvider`,
`ProvidersForAdapter`) and the capability gating in both adapters. **Unknown
model → nil capabilities** → adapters degrade gracefully: no temperature, no
reasoning knob, no structured output, no token pre-check. `Reload`
re-resolves both catalogs — seeding any file that has since been deleted —
and swaps them in only on success; a failed reload keeps the previous
catalogs.

### 9.1 Mutating the catalog

`catalog_edit.go` adds the management layer on the same registry:
`AddProvider`/`SetProvider`/`RemoveProvider`/`AddModel`/`SetModel`/
`RemoveModel` mutate the catalog files and the in-memory state in one
operation, `ResetCatalogs` restores the embedded defaults for the selected
scope, and `Catalog()` returns a full snapshot (every provider including
model-less ones, every model entry) for the editing surfaces. Every edit
takes the cross-process catalog lock first — an exclusive `flock` on
`<config dir>/catalog.lock`, taken before the in-memory mutex so a wait on
another writer never blocks in-process readers — then re-reads both files
from disk, applies and validates the change against that fresh state, and
persists it. A single-file change is atomic (temp file + rename); a change
touching both files (`writeCatalogPair`, used by the cascade removal and the
full reset) stages both temp files before either rename so write errors
surface before a file is replaced, installs the model file first — which
keeps a pruning mutation's intermediate pair referentially valid — and rolls
the model file back from its previous bytes when the provider rename fails.
Each file's `_comment` hint survives rewrites, and the mode stays 0644.

Validation mirrors the loader's rules and tightens two: required fields
(`provider`/`adapter`/an absolute `http(s)` `official_url`;
`provider`/`model_id`), non-negative token limits, and — new — provider
names may not contain `.` or `/`, both catalog-key delimiters (the CLI keys
are `providers.<name>[.<field>]` and `models.<provider>/<model>[.<field>]`).
Removal carries two guards: a provider that still owns models is rejected
unless `cascade` deletes them together, and `llmInUse` rejects a provider or
model the enricher configuration names (the content analyzer, its fallbacks,
the tag adjudicator, the tag lexical gate, and the tag quality judge — enabled or
not; a nil config lifts the guard). `ResetCatalogFiles` is the package-level recovery path: it
works without a loadable registry (a mangled catalog cannot be loaded), each
partial scope validates its result against the catalog it leaves in place —
reading only that file, so it can repair its own mangled one — and the full
reset restores both files.

The surfaces on top: the API handler (`internal/api/handlers/llm.go`) maps
kinds to statuses (409 duplicate/guard, 404 unknown, 400 invalid) and answers
every mutation with the fresh `Catalog()`; its registry sits in an
`atomic.Pointer`, so reads answer 503 when the startup load failed and a
successful reset installs a fresh registry live. The `kushim llm` CLI verb
mirrors `kushim config`'s grammar (dump/get/set/`--unset`), and the settings
UI's AI providers & models page drives the same endpoints (its edits stage
locally and replay on Apply Changes). Consumer processes and the
queue's consume forks load the catalogs fresh per batch, so file edits reach
the pipeline without any restart.

### 9.2 Autofilling the catalog forms

`internal/llm/autofill` backs the settings editor's **Autofill** buttons
(`POST /api/v1/llm/catalog/autofill`, admin). `Client.Fill` merges three
sources and reports the origin of every field it fills:

- **models.dev** — the experimental v2 chat catalog, fetched lazily, cached in
  memory for 24 hours and served stale when a refresh fails. Provider matching
  tries an exact catalog name first, then URL equality, host, display name and
  a name prefix; an ambiguous match returns candidates for the editor to
  choose. It supplies token limits, the reasoning toggle and effort levels,
  cache, structured output, temperature, image-input modalities (the vision
  flag and accepted media types), the default protocol (`recommended_api`) and
  the `max_tokens` field mapping.
- **The provider's own `/models` endpoint** — probed with the adapter's auth
  scheme (Bearer, or `x-api-key` plus `anthropic-version`) and an optional
  token the editor asks for. The request never follows redirects and its body
  is size-capped. It supplies the model ids the configured host actually
  serves and, where the provider publishes them, display names, token limits,
  effort levels and image-input support (`capabilities.image_input.supported`,
  a boolean without a media-type list); endpoint values override models.dev's.
- **The embedded default catalog** — the vendor reasoning request shape, which
  neither external source publishes (`DefaultReasoningKnob`; `qwen` and
  `zhipu` resolve to their current entries).

Nothing is written: the editor applies the suggestions to the form and the
user saves through the staged catalog operations. An unavailable source is a
note, never an error, and the probe token is used only for that request — it
is never stored or logged.

Note: neither catalog nor `ModelCapability` models per-token costs —
`entryToCapability` (`registry.go:506-518`) maps only the capability flags
and limits.

---

## 10. The enricher pipeline

`Enricher.Enrich` (`internal/enrichment/enricher.go:113-641`) is the
orchestrator. Step by step:

1. **Reduce for the LLM** (`enricher.go:128-137`): `ReduceContent(text,
   targetWordCount)` — the chunk window is fixed (`textreducer.ReduceChunkSize`, 150),
   the target comes from `enricher.textreducer.target_words`, or a fraction of the
   document for negative config values (`matcher.TargetWordCount`,
   `internal/matcher/client.go:64`, floor 2000). Reduced texts are memoized per
   (text, target) in the `text_reduction` cache, so a re-enrichment reads instead of
   re-reducing and a reduction-target change refills the cache on demand. On reduction
   error, **falls back to raw text** — a broken reducer never blocks analysis.
2. **Reduce for the tag matcher** (`enricher.go:139-147`): same, target from
   `enricher.tagmatcher.reduce_target_words`.
3. **Load context** (`enricher.go:150-199`): document types, people types, all
   tags (unfiltered; the enricher splits the rows into the promoted trust set
   and the all-rows novel set).
4. **Tag matching** (`enricher.go:201-229`): `runner.MatchTags`; only matches
   at or above `tagmatcher.min_suggestion_similarity` are kept as suggestions
   (an empty list when none clear it), and on error or zero matches the
   fallback is the promoted tag-name list.
5. **Analyze with a 2-attempt loop** (`enricher.go:231-272`):

```go
for i := range 2 {
  // analyze...
  switch {
  case errors.As(err, &tooLarge), errors.As(err, &tokenLimit):
    ratio := float64(maxTokens)/float64(actualTokens) * tokenBudgetRatio   // 0.9
    newTarget := int(float64(llmContent.TargetWordCount) * ratio)
    // re-reduce and retry once
  case errors.As(err, &credErr):
    return nil, DocumentCounts{}, e.creditPause(logId, err)   // batch pause flag
  }
}
```

   - Too-large → **shrink the reduced text by the token ratio × 0.9 and
      retry once**; a second failure (or below `minTargetWords` = 100) errors
      with `"document too large for model %s/%s: %d tokens exceeds budget
      (max_input_tokens=%d)"` (`enricher.go:263`).
   - Credit error → `e.creditPause(logId, err)` builds the typed `task.Error`
      with `PauseBatch` from `contentanalyzer.pause_on_credit_error` — the
      task runner pauses the whole batch (§12 of the task-system guide). With
      a fallback configured, the batch pauses only when **both** primary and
      fallback failed with a credit error (the runner retries through the
      fallback first, §7); the reported provider in the error is the actual
      failing one (`credErr.Provider`, which may be the fallback).
6. **Empty-result retry** (`enricher.go:274-283`): if the analysis came back
   with every field empty (`isEmptyAnalysis`, `enricher.go:814`), one
   more `AnalyzeContent`; still empty → error.
7. **Doc-type refinement** (`enricher.go:285-306`): only when enabled and the
   text was actually reduced; head/tail sampled via
   `ExtractHeadTailWords(text, HeadWords, TailWords)` (600/400) with
   `DocMetadata`; `AnalyzeDocType` failure keeps the first-pass type (logged,
   not fatal).
8. **Normalize tags** (`enricher.go:309`): `NormalizeTags` — the
   normalization pipeline from `tagfilter.go:156-167`.
9. **Canonicalize people** (`enricher.go:311-318`): Latin names as-is;
   non-Latin names use `NameRomanized` or an **anyascii transliteration**
   (`canonicalPersonName`, `enricher.go:797`); `NormalizedName =
   textnorm.NormalizeForDB(canonical)`.
10. **Facet separation, time gate, and tag filtering** (`enricher.go:332-338`):
    `SeparateFacets` gates typed emissions by the model's own `category`:
    `form_genre` tags are dropped (they belong to `document_type`) and
    `person` tags are dropped; `place` and `work` tags are ordinary subject
    candidates and pass. A deterministic time-designation gate then drops a
    year, decade, month, month+year, or unseeded ordinal period unit the store
    does not hold (`reason=time_designation`). Every drop is logged as
    `tags[facet]: drop <term> (category=… reason=…)` with `reason` one of
    `matches_document_type`, `model_self_classification`, `people_facet`;
    `topic`/`other` and
    untyped emissions pass through. `FilterTags` (`tagfilter.go:121-132`) then
    drops whole-emission tags that are >3 words, overlap with LLM people names,
    are multi-token subsets of known normalized names, or overlap doc-type names,
    with no count cap; whole emissions and split components share the same
    rules. Before the split gate the language guard
    (`Adjudicator.ResolveLanguages`, `Runner.JudgeTagTranslations`, criteria
    pinned by `analyzer.TagTranslationVersion`) rewrites detected non-English
    emissions to their judged English canonical form (a value returned unchanged
    is already English; an uncertain translation is held for review by the
    admission gate with `reason=language_review`). `Adjudicator.DecomposeTags`
    (`adjudicator.go`) then replaces compound tags with their segments —
    LLM-adjudicated when the tag adjudicator is enabled, conjunction joints
    deterministically otherwise — except a seeded period
    (`tags.IsPeriodClass` over the house form) the store already holds, which is a
    store application that stays whole, is never judged, and never decomposes, while an unseeded
    time designation is dropped on the emission and parts paths. The fan is
    `tags.DeriveSegments` (content words plus contiguous bigrams); the segments are first
    fold-resolved through the
    attested seam fold (the generated WordNet pertainym table's adjective→noun
    pairs in sense order, or a pinned variant class the table does not cover, anchored only on
    **promoted** store values; a multi-base part folds only onto its primary-sense base and
    only while that base is live — a live sibling sense neither attracts nor blocks the fold,
    and the residue is the phrase-context fold judge's question; provisional births are never
    seam anchors) and
    then pass the hard per-document rules — length/word bounds, people,
    known-name, doc-type checks, and the unseeded time-designation gate. Compounds whose key already exists in the
    store (names and aliases) are applications and are skipped before
    judgment only once a current-version verdict decides them (a missing or
    degraded verdict re-enters judgment, and a decided keep applies its
    judged-dimensional parts alongside from the cache), and every judged
    compound records one `tag_composition_event`
    verdict row (split with its resolved parts, keep with the parts applied
    alongside pruned of rejected ones, or the reason it could
    not be judged — a split that lost every admitted part is a `part_rejected`
    drop that keeps the parts it resolved, and one that lost some but not all is a
    `partial_parts` keep that stands whole with its survivors applied alongside,
    with the re-kept compound judged by the quality gate before persist)
    with a matching `tag split[...]` log line. Under the shared
    judged-call policy (§7) a retryable split-judge failure is retried up to the
    section's `max_retries`, a credit exhaustion aborts the document so the batch
    pauses, and every other failure keeps the compound whole.
    `Adjudicator.ApplyDeletedTagPolicy` applies the deleted-tag blocklist after it.
11. **Identity** (`enricher.go`, `identity.go`): `Runner.RankTags` ranks LLM
    tags against canonical existing tags, then the identity pipeline applies
    house form, aliases, and key equality, and `tags.EvaluatePolicy` generates
    identity + gate subjects. Proposed folds are first screened by the **relation
    gate** (`Runner.JudgeTagRelations`): an unrelated pair is dropped and the
    candidate registers as its own value, while related pairs are confirmed by the
    **identity judge** and every remaining candidate neighbour is resolved by **tag
    adjudication** when `enricher.tag_adjudicator.enabled` is true
    (`Runner.JudgeTagIdentity` / `Runner.AdjudicateTags`: caches → evidence →
    batched LLM calls; `same_concept` with a separating canonical direction
    aliases the losing name, while `near_synonym`, `distinct`, and a
    `same_concept` tie register both, and an `uncertain` answer records nothing
    and leaves the claim pending). A partial reply decides the claims it returned and leaves
    only the missing ones pending; a disabled, failing, or ambiguous
    adjudication leaves the claim pending — the candidate registers
    provisionally; a credit-exhaustion failure pauses the batch instead.
12. **Tag admission decision** (`internal/tags/admission/quality.go`, `Adjudicator.ApplyTagQuality`): only when
    `enricher.tag_quality.enabled` is true. Novel tags — identity-planned outputs
    whose normalized names are absent from the vocabulary — are resolved by the
    pinned admission decision (`tags.DecideAdmission`) over their features: the
    rubric judge's answers (from the `tag_quality_event` cache or
    temperature-0 `JudgeTagQuality` calls over batches of up to 40 candidates
    per document) plus the emission's
    deterministic signals (a detail annotated `other`, and a best store
    similarity below the internal `no_anchor_similarity` 0.60 cut). The rubric
    asks `subject_matter`, `person_class`, `atomic` and
    `not_form_genre`, with `defer` as the judge's abstention, while the
    `dimension` verdict is the parts pass's (read from the shared parts cache,
    judged on a miss, and stamped onto the row; a missing or abstained verdict
    defers). A compound the composition gate decided to keep whole carries
    `composition_keep` and no `dimension` instead: the parts store is not read
    for it, its parts-pass abstention is not merged into the deferral, and the
    decision reads the dimension as satisfied. The decision defers on
    abstention, rejects a candidate judged neither subject matter nor a
    dimension as `no_dimension` (definition §3.6's
    drop leg), then resolves the person class — a documented individual rejects
    as `person_facet` independent of subject matter, while mythological,
    legendary, fictional and undecided readings defer as `person_review` — and
    only a tag naming no person reaches the corroborated rules, which reject two
    or more failing signals when at least one is judge-owned, defer on a failure
    set of deterministic signals alone or on exactly one failing signal (the gray
    band), and admit when nothing fails.
    Rejections drop the tag for that document — the registration and its pending
    identity evidence never reach the store — and log `tagquality[v9]: reject …
    (reason=corroborated_failures|no_dimension|person_facet source=judge|cache …)`; defers are
    kept and logged too, and admitted
    candidates journal at DEBUG. Works and places are judged by the ordinary
    dimension criteria, so neither is rejected for being that kind of tag; the person
    class is judged on the tag itself, store-globally, and does not depend on the document.
    Fresh verdicts
    record the judging model and the recorded outcome, cache-applied ones the
    cached verdict's model; cached rows re-run the decision over the stored rubric with the
    current emission's deterministic signals. A retryable judge failure (transport,
    generic provider, empty response or deadline expiry) is retried up to the
    section's `max_retries`; parse failures, incomplete replies, output-cap hits, credit
    exhaustion, token-limit, content-too-large and `context.Canceled` are never
    retried (§7). A reply that omits verdicts for some candidates salvages the
    entries it returned — each is decided and cached — and defers only the
    missing candidates with `judge_unavailable` (no verdict row; re-judged on
    re-emission). Every other non-credit failure keeps every novel tag with a
    defer decision, logged as a WARN naming the kept candidates — under the gate
    those births are **provisional** (no verdict row); a credit-exhaustion
    failure aborts the document so the batch pauses. A compound re-kept by the
    `partial_parts` degradation is judged by a second pass over the kept list
    after the split reconciliation: it runs under the same rubric, KB narrowing,
    caches, deterministic signals, and failure semantics, so an admit or defer
    writes the verdict row like any other birth, and a reject drops the re-kept
    registration before persist while the composition row keeps its
    `partial_parts` keep. Only a judge outage or interruption at birth leaves a
    provisional verdict-less.
13. **Persist metadata** (`enricher.go:456-463`): title truncated to the cap
    (`truncate`, see `algorithms.md` §11), doc type validated against the DB list (fallback
    `"undetermined"`), `UpdateDocumentMetadata`.
14. **OCR language auto-detect** (`enricher.go:465`,
    `ensureOCRLanguage` `enricher.go:818`): the detected 3-letter ISO
    code is added to `consumer.ocr.languages` and persisted via
    `config.SaveMap` — for the gosseract engine the tessdata download runs
    in a goroutine and config persists only on success.
15. **Tags to DB** (`enricher.go:470-553`): plan application
    `Tag.CreatePlannedTx` on the persist
    transaction (`quarantine = enricher.tag_quality.enabled`), tolerating
    conflicts; the plan carries the registrations, alias actions, and identity
    evidence from the identity step, and a rejected novel name is dropped from
    it before persist, so it is never stored. `ClearEnrichDocumentTags` +
    `AddDocumentTag` (`source = 'enrich'`)
    per tag, plus orphan-mark clearing, all commit or roll back together. With
    the layer off every created tag is promoted atomically with its insert and
    the batch's new names are added to the embedding store after the commit;
    with the layer on births land provisional, `promoteEligible` runs inside the
    transaction (the emission's admission decision, or the cached verdict row
    for provisionals already in the store, plus assignments that clear the
    promotion floor — `enricher.tag_reconcile.recurrence_floor` (default 10 live
    documents) → `PromoteTags`; trashed carriers do not count, and the same rule backs the
    reconciliation sweep), and only the promoted names are added to the store.
    Verdict-less provisionals — a judge outage or interruption at birth — are
    resolved later by the scheduled sweep or the review queue (see the
    [semantic matching promotion section](semantic-matching.md#promotion-out-of-quarantine)).
16. **People to DB** (`enricher.go:555-640`): dedupe by normalized name,
    `CreatePeople` with a race fallback (`sql.ErrNoRows` →
    `GetPeopleByNormalizedName` + `UpdatePeopleNative`), unknown LLM types →
    `"unknown"`, then `ClearDocumentPeople` + `AddDocumentPeople`.
17. **Return** the stats JSON (the task result).

---

## 11. Configuration knobs

Under `enricher` (`internal/config/config.go:366-377`):

| Key | Default | Meaning |
|---|---|---|
| `workers` | `1` | enrich pool size |
| `textreducer.engine` / `timeout` / `target_words` | `textrank` / `120` / `2000` | the reduction step |
| `contentanalyzer.enabled` | `false` | master switch (setup enables it) |
| `contentanalyzer.timeout` | `120` (s) | per-attempt HTTP budget (request build, response read) |
| `contentanalyzer.max_retries` | `3` | extra attempts per endpoint; `0` = off, max `10` |
| `contentanalyzer.prompt_template` | `""` | custom template (fallback on error) |
| `contentanalyzer.pause_on_credit_error` | `true` | pause the batch on credit exhaustion |
| `contentanalyzer.doc_type_refinement.enabled` | `true` | the second head/tail call |
| `contentanalyzer.doc_type_refinement.head_words` / `tail_words` | `600` / `400` | sampling window |
| `contentanalyzer.llm.adapter` | — | `anthropic` or anything → openai-compatible |
| `contentanalyzer.llm.provider` / `model` / `token` | — | endpoint + model + auth (token omitted from YAML on read) |
| `contentanalyzer.llm.temperature` | — | catalog-gated |
| `contentanalyzer.llm.request_delay` | `1` (s) | seconds to sleep after each LLM request; `0` = off, max `60` |
| `contentanalyzer.fallbacks` | `[]` | ordered list of `{enabled, llm.*}` fallbacks tried on provider errors; each enabled entry requires adapter/provider/model (with `request_delay` 0–60) |
| `tagmatcher.reduce_target_words` | `4000` | matcher reduction target |
| `tagmatcher.min_suggestion_similarity` | model-derived (`0.52` bge-m3) | injection bar: only matched tags at or above it reach the emission prompt; an explicit `0` reverts to the model default |
| `tagmatcher.hugot.*` | — | model/backend (§9 of the semantic-matching guide) |
| `tag_adjudicator.enabled` / `timeout` / `max_retries` / `llm.*` | `false` / `20` / `3` / analyzer llm | identity gate: fold confirmation and same-intent pair verdicts (semantic-matching guide) |
| `tag_lexical_gate.timeout` / `max_retries` / `llm.*` | `20` / `3` / adjudicator llm → analyzer llm | context-free gate: parts, compound reading, and language-guard translation; resolves its own stanza, then the adjudicator's, then the analyzer's |
| `tag_quality.enabled` / `timeout` / `max_retries` / `llm.*` | `false` / `60` / `3` / analyzer llm | rubric verdicts for novel tags and the coverage audit's applicability call; `no_anchor_similarity = 0.60` is an internal pinned constant, and the promotion floor is `enricher.tag_reconcile.recurrence_floor` (default 10 live documents) |

The judged sections' timeouts are their own values — `0` disables the deadline
on that section; there is no inheritance from `contentanalyzer`. Only the LLM
stanza (`provider`/`model`/`adapter`/pacing) inherits down the chain described
in the table.

Validation (`finalizeConfig`, `config.go:804-933`): when content analysis is
enabled, `adapter`, `provider`, and `model` are all **required** — three
separate errors, so setup can't silently half-configure. Every LLM section
validates `max_retries` in `0`–`10`, and the three judged sections also require
`timeout >= 0`. The adjudicator and the gate it carries are validated when the
adjudicator is enabled, and the quality judge when its own gate is enabled: a
stanza naming only one of `provider`/`model` is rejected (the all-or-nothing
resolver would otherwise silently fall back to the whole inherited LLM), the
resolved provider and model are required, and `request_delay` must be 0–60.
With only `tag_audit`/`tag_maintenance` enabled, the quality stanza gets the
same stanza and delay checks but may stay unconfigured; those schedules then
run without a judge and leave the flagged dimensions for review. The judged
`adapter` stays optional — the factory's default (anything non-`anthropic` →
OpenAI-compatible) applies, so a section that sets only provider/model keeps
loading. `Reasoning` is programmatic-only (`yaml:"-"`); the reasoning behavior
otherwise comes from the catalog's `disable_reasoning` flag and
`reasoning_efforts` list.

---

## 12. Gotchas

- **Output budgets are per call type, catalog-capped, and doubled for
  reasoning-by-default models** — the analysis family sends 4096, each judged
  step `512 + 128 × candidates`; a model that cannot disable reasoning
  (`RunsAtEffortLevel`) doubles the budget first because its reasoning tokens
  share the output bound, then the result is clamped to the catalog's
  `MaxOutputTokens`; an entry without one keeps the budget. Anthropic requires
  `max_tokens` on every call; OpenAI's GPT-5 family requires
  `max_completion_tokens` (the `uses_max_completion_tokens` catalog flag);
  Responses-dialect entries always send `max_output_tokens`.
- **Temperature is catalog-gated** — sending `temperature` to a model whose
  entry says `supports_temperature: false` breaks the request. When adding a
  model, set the flag correctly.
- **The adapters never retry** — the retry budgets live in the Runner: the
  analyzer walk retries each endpoint up to `contentanalyzer.max_retries`
  before failing over, and every judged step uses its section's `max_retries`.
  The enricher's 2-attempt shrink loop and its empty-result retry are separate,
  and the credit pause is the enricher's `creditPause`. Adding retry inside an
  adapter would fight that design.
- **`http.Client` has no timeout** — each LLM attempt installs its own deadline
  inside `doRequest` (`config.ToolConfig.Timeout`, from the section's `timeout`),
  covering the request build, `client.Do` and the body read; the caller's
  context still cancels everything. Parsing and the pacing sleep stay outside
  the per-attempt deadline, and a deadline hit is retryable. Don't add a client
  timeout without considering long models.
- **Structured output is catalog-gated** — models without
  `supports_structured_output` rely on prompt discipline alone; chat calls send
  `response_format: json_object` and Responses-dialect entries send
  `text.format`.
- **The prompt is the schema** — the "Return ONLY a json string with keys:
  ..." contract is enforced by parsing, not by a schema. Prompt changes are
  breaking changes for stored results; the `Prompt` field persists what was
  sent for debugging.
- **Custom templates fail silently to the default** — a typo in
  `prompt_template` means your carefully crafted prompt is *not* what runs;
  check the task logs for the persisted `Prompt`.
- **Empty results are retried once** (`isEmptyAnalysis`) — models that return
  empty JSON get one more chance before the task fails.
- **People names: the LLM's "name" field may be the document's romanization,
  not the person's native script** — the prompt says so explicitly
  ("only when you can independently determine it"), and `canonicalPersonName`
  falls back through `name_romanized` → anyascii.
- **Batch pausing is contagious by design** — one credit error pauses the
  whole batch (`PauseOnCreditError`), and paused batches refuse to run until
  explicitly resumed. Toggling it off makes credit errors fail per-task
  instead. With a fallback configured, a primary credit error alone does not
  pause the batch — the fallback is tried first, and only a fallback credit
  error (or a primary credit error with no fallback) pauses it.
- **`tokenBudgetRatio = 0.9` is a safety margin** — the shrink target is
  90% of the budget ratio, absorbing token-estimate error. Tightening it
  invites a second too-large failure.
- **String-shaped tag arrays bypass the facet gate** — older/weaker models and
  custom templates that return `"tags": ["…"]` parse fine, but every entry
  carries `category: other`, so no tag is dropped by `SeparateFacets`; the
  form/genre, person, work, and place gates only see object-shaped emissions.

---

*Last verified against the tree: 2026-10-05. If code and doc disagree, code wins.*
