// Package llm is the model catalog: the provider and model catalogs read from the config directory,
// seeded with the embedded defaults when a file is absent and edited through the mutation API, plus
// the process-stable session identifier that session-gated providers expect. The catalogs drive what
// the LLM adapters may send (reasoning, temperature, caching, structured output) and what the API and
// CLI display, and can be reset to their embedded defaults.
package llm

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/google/uuid"
)

//go:embed provider_catalog.json
var defaultProviderCatalog []byte

//go:embed model_catalog.json
var defaultModelCatalog []byte

const (
	providerCatalogFile = "provider_catalog.json"
	modelCatalogFile    = "model_catalog.json"

	// catalogVersion is the format version both catalog files must declare to load; the loader rejects any
	// other or missing value, so bump it only when a change would break files written for the previous
	// format — additive optional fields do not.
	catalogVersion = 1
)

var (
	sessionOnce sync.Once
	sessionID   string
)

// SessionID returns the process-stable identifier for providers whose catalog
// entry declares a session_header; gateways use it for request routing and
// prompt caching, so it must stay constant across requests.
func SessionID() string {
	sessionOnce.Do(func() { sessionID = uuid.NewString() })
	return sessionID
}

// ReasoningToggle names the request field that switches a model's reasoning on and off, as a dot-separated
// path, and the value each state takes; On and Off are a string or a boolean.
type ReasoningToggle struct {
	Field string `json:"field"`
	On    any    `json:"on"`
	Off   any    `json:"off"`
}

// ReasoningKnob is the request shape that carries a model's reasoning state: the optional toggle and
// the field that takes the effort level. A knob with neither a toggle nor an effort field leaves the
// OpenAI-compatible default, reasoning_effort.
type ReasoningKnob struct {
	Toggle *ReasoningToggle
	Effort string
}

// EffortField returns the request field that takes the effort level: Effort, reasoning_effort for a
// knob that names neither a toggle nor an effort field, and empty when a toggle carries the state alone.
func (k ReasoningKnob) EffortField() string {
	if k.Effort != "" {
		return k.Effort
	}
	if k.Toggle != nil {
		return ""
	}
	return "reasoning_effort"
}

// clone returns a copy whose toggle the caller cannot share with the catalog entry.
func (k ReasoningKnob) clone() ReasoningKnob {
	if k.Toggle != nil {
		t := *k.Toggle
		k.Toggle = &t
	}
	return k
}

// ModelCapability is what a cataloged model allows: reasoning control and
// effort levels, temperature, prompt caching, structured output, image input, the output bound's request
// field, the request dialect, and the context and output limits.
type ModelCapability struct {
	// CanDisableReasoning reports that the provider's request body accepts a
	// flag to disable thinking/reasoning; when false the adapters send the
	// lowest cataloged effort instead.
	CanDisableReasoning      bool
	ReasoningEffortLevels    []string
	SupportsTemperature      bool
	SupportsPromptCaching    bool
	SupportsStructuredOutput bool

	// SupportsVision reports that the model accepts image input; the vision contract refuses a model this flag
	// does not mark.
	SupportsVision bool

	// ImageMediaTypes lists the image media types the autofill sources declared (image/png, …); empty means no
	// source published formats, so the adapters skip the per-type check.
	ImageMediaTypes []string

	MaxInputTokens  int
	MaxOutputTokens int

	// UsesMaxCompletionTokens selects the Chat Completions output bound's
	// field: OpenAI's GPT-5 family rejects max_tokens and requires
	// max_completion_tokens; every other cataloged provider takes max_tokens.
	UsesMaxCompletionTokens bool

	// UsesResponsesEndpoint selects the Responses-API dialect (endpoint path,
	// request body, response shape) inside the OpenAI-compatible adapter.
	UsesResponsesEndpoint bool

	// ReasoningKnob is the request shape the OpenAI-compatible adapter sends for this model; a zero knob
	// is the OpenAI default of a bare reasoning_effort. It is not part of the API surface: the editor reads
	// the catalog fields.
	ReasoningKnob ReasoningKnob `json:"-"`
}

// RunsAtEffortLevel reports that a model with no disable flag falls back to a
// cataloged effort level: its reasoning tokens then share the output bound, so
// callers may widen the budget for them.
func (c *ModelCapability) RunsAtEffortLevel() bool {
	return c != nil && !c.CanDisableReasoning && len(c.ReasoningEffortLevels) > 0
}

var embeddedReasoningKnobs = sync.OnceValues(loadEmbeddedReasoningKnobs)

// loadEmbeddedReasoningKnobs parses the embedded default catalog and indexes its reasoning request shapes
// by provider; a corrupt embedded catalog returns an error instead of an empty index.
func loadEmbeddedReasoningKnobs() (map[string]ReasoningKnob, error) {
	var doc modelCatalogDoc
	if err := json.Unmarshal(defaultModelCatalog, &doc); err != nil {
		return nil, fmt.Errorf("parse embedded model catalog: %w", err)
	}
	knobs := make(map[string]ReasoningKnob)
	for _, e := range doc.Models {
		if e.ReasoningToggle == nil && e.ReasoningEffortField == "" {
			continue
		}
		if _, ok := knobs[e.Provider]; ok {
			continue
		}
		knobs[e.Provider] = ReasoningKnob{Toggle: e.ReasoningToggle, Effort: e.ReasoningEffortField}
	}
	return knobs, nil
}

// DefaultReasoningKnob returns the reasoning request shape the embedded default catalog declares for a
// provider and reports whether the provider has one, plus an error when the embedded catalog is corrupt.
// The first default entry of a provider that declares either field supplies the shape; a legacy provider
// name resolves through providerAliases. The catalog editor uses it for the fields models.dev and the
// provider's model list cannot describe.
func DefaultReasoningKnob(provider string) (ReasoningKnob, bool, error) {
	knobs, err := embeddedReasoningKnobs()
	if err != nil {
		return ReasoningKnob{}, false, err
	}
	knob, ok := knobs[provider]
	if !ok {
		if current, alias := providerAliases[provider]; alias {
			knob, ok = knobs[current]
		}
	}
	if !ok {
		return ReasoningKnob{}, false, nil
	}
	return knob.clone(), true, nil
}

// ProviderModel is one cataloged model of a provider, as exposed to the API surface.
type ProviderModel struct {
	ID           string          `json:"id"`
	DisplayName  string          `json:"display_name,omitempty"`
	Capabilities ModelCapability `json:"capabilities"`
}

type providerEntry struct {
	Provider      string `json:"provider"`
	Adapter       string `json:"adapter"`
	OfficialURL   string `json:"official_url"`
	SessionHeader string `json:"session_header,omitempty"`
}

type modelEntry struct {
	Provider                 string           `json:"provider"`
	ModelID                  string           `json:"model_id"`
	DisplayName              string           `json:"display_name"`
	MaxInputTokens           int              `json:"max_input_tokens"`
	MaxOutputTokens          int              `json:"max_output_tokens"`
	DisableReasoning         bool             `json:"disable_reasoning,omitempty"`
	ReasoningEfforts         []string         `json:"reasoning_efforts,omitempty"`
	SupportsStructuredOutput bool             `json:"supports_structured_output"`
	SupportsVision           bool             `json:"supports_vision,omitempty"`
	ImageMediaTypes          []string         `json:"image_media_types,omitempty"`
	SupportsTemperature      bool             `json:"supports_temperature"`
	SupportsPromptCaching    bool             `json:"supports_prompt_caching"`
	UsesMaxCompletionTokens  bool             `json:"uses_max_completion_tokens,omitempty"`
	UsesResponsesEndpoint    bool             `json:"uses_responses_endpoint,omitempty"`
	ReasoningToggle          *ReasoningToggle `json:"reasoning_toggle,omitempty"`
	ReasoningEffortField     string           `json:"reasoning_effort_field,omitempty"`
}

// providerCatalogDoc is the on-disk provider catalog: the format version, the provider entries, and
// the `_comment` hint key, preserved across rewrites.
type providerCatalogDoc struct {
	Comment   string          `json:"_comment,omitempty"`
	Version   int             `json:"version"`
	Providers []providerEntry `json:"providers"`
}

// modelCatalogDoc is the on-disk model catalog: the format version, the model entries, and the `_comment`
// hint key, preserved across rewrites.
type modelCatalogDoc struct {
	Comment string       `json:"_comment,omitempty"`
	Version int          `json:"version"`
	Models  []modelEntry `json:"models"`
}

// Registry is the loaded provider and model catalogs, with model entries indexed by provider/model. All
// methods are safe for concurrent use; Reload swaps both catalogs atomically.
type Registry struct {
	mu         sync.RWMutex
	catalogDir string
	providers  map[string]providerEntry
	models     []modelEntry
	index      map[string]int
	adapters   map[string][]string
}

// NewRegistry loads the provider and model catalogs from the config directory: a file that does not exist
// yet resolves from its embedded default and is seeded to disk only after the combined result validates,
// so a failing load never writes files, and an existing file is never overwritten, so the user's edits
// stay authoritative. Each file must declare version 1 and pass entry validation; duplicate keys inside
// one file follow array order, the array's last entry winning. A model must name a provider defined in
// the provider catalog. Unreadable, unparseable or invalid files are an error, as is an empty catalogDir.
// The catalog lock is held across the load, so a concurrent two-file write by another process is never
// observed half-applied.
func NewRegistry(catalogDir string) (*Registry, error) {
	if catalogDir == "" {
		return nil, fmt.Errorf("catalog directory is required")
	}
	r := &Registry{catalogDir: catalogDir}

	unlock, err := lockCatalogDir(catalogDir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if err := r.load(); err != nil {
		return nil, err
	}
	r.buildIndex()
	return r, nil
}

// readCatalog resolves both catalogs from catalogDir into one state — reading each file when present
// and falling back to its embedded default when it is missing — without writing anything. The caller
// holds the catalog lock.
func readCatalog(catalogDir string) (catalogState, error) {
	providers, providerComment, providerMissing, err := resolveProviders(catalogDir)
	if err != nil {
		return catalogState{}, err
	}
	models, modelComment, modelMissing, err := resolveModels(catalogDir, providers)
	if err != nil {
		return catalogState{}, err
	}
	return catalogState{
		providers:       providers,
		models:          models,
		providerComment: providerComment,
		modelComment:    modelComment,
		providerMissing: providerMissing,
		modelMissing:    modelMissing,
	}, nil
}

// load resolves both catalogs — reading each file when present and using its embedded default when the
// file is missing — validates them, seeds the defaults for missing files, and assigns the result, while
// leaving the registry untouched on failure. The caller holds the catalog lock.
func (r *Registry) load() error {
	st, err := readCatalog(r.catalogDir)
	if err != nil {
		return err
	}
	if st.providerMissing {
		if err := seedCatalog(r.catalogDir, providerCatalogFile, defaultProviderCatalog); err != nil {
			return err
		}
	}
	if st.modelMissing {
		if err := seedCatalog(r.catalogDir, modelCatalogFile, defaultModelCatalog); err != nil {
			return err
		}
	}
	r.providers = indexProviders(st.providers)
	r.models = st.models
	return nil
}

// catalogSource returns the catalog file's bytes with the file name as the error label, falling back
// to the embedded default labeled "default <name>" when the file does not exist yet; missing reports
// that the fallback was used.
func catalogSource(catalogDir, name string, def []byte) ([]byte, string, bool, error) {
	data, err := os.ReadFile(filepath.Join(catalogDir, name))
	if err == nil {
		return data, name, false, nil
	}
	if !os.IsNotExist(err) {
		return nil, "", false, fmt.Errorf("read %s: %w", name, err)
	}
	return def, "default " + name, true, nil
}

// seedCatalog creates name in catalogDir from the embedded default when it does not exist yet.
// Creation is exclusive (O_CREATE|O_EXCL), so an existing file — or a symlink at the path — is never
// overwritten or followed, even when it appeared since the read that loaded the catalog.
func seedCatalog(catalogDir, name string, def []byte) error {
	path := filepath.Join(catalogDir, name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if os.IsExist(err) {
			return nil
		}
		return fmt.Errorf("seed %s: %w", name, err)
	}
	// a partial file would be adopted as user content on the next load (existing files are never
	// overwritten), so roll this create back before reporting the failure
	if _, err := f.Write(def); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return fmt.Errorf("seed %s: %w", name, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("seed %s: %w", name, err)
	}
	return nil
}

// resolveProviders resolves the provider catalog from catalogDir and validates its entries, collapsing
// the duplicate provider keys with the last entry winning; missing reports that the file does not exist
// yet and its embedded default was used. The returned comment is the file's `_comment` hint.
func resolveProviders(catalogDir string) ([]providerEntry, string, bool, error) {
	data, source, missing, err := catalogSource(catalogDir, providerCatalogFile, defaultProviderCatalog)
	if err != nil {
		return nil, "", false, err
	}
	var doc providerCatalogDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, "", false, fmt.Errorf("parse %s: expected an object with version and providers fields: %w", source, err)
	}
	if doc.Version != catalogVersion {
		return nil, "", false, fmt.Errorf("%s: unsupported catalog version %d, want %d", source, doc.Version, catalogVersion)
	}
	for i, e := range doc.Providers {
		if e.Provider == "" || e.Adapter == "" || e.OfficialURL == "" {
			return nil, "", false, fmt.Errorf("%s: entry %d: provider, adapter and official_url are required", source, i)
		}
	}
	return dedupeProviders(doc.Providers), doc.Comment, missing, nil
}

// parseModels resolves the model catalog's entries and comment from catalogDir, validating the file's
// shape and its entries without cross-checking providers; missing reports that the file does not exist
// yet and its embedded default was used.
func parseModels(catalogDir string) ([]modelEntry, string, bool, error) {
	data, source, missing, err := catalogSource(catalogDir, modelCatalogFile, defaultModelCatalog)
	if err != nil {
		return nil, "", false, err
	}
	var doc modelCatalogDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, "", false, fmt.Errorf("parse %s: expected an object with version and models fields: %w", source, err)
	}
	if doc.Version != catalogVersion {
		return nil, "", false, fmt.Errorf("%s: unsupported catalog version %d, want %d", source, doc.Version, catalogVersion)
	}
	for i, e := range doc.Models {
		if e.Provider == "" || e.ModelID == "" {
			return nil, "", false, fmt.Errorf("%s: entry %d: provider and model_id are required", source, i)
		}
	}
	return dedupeModels(doc.Models), doc.Comment, missing, nil
}

// resolveModels resolves the model catalog from catalogDir, validating its entries against the provider
// keys and collapsing the duplicate provider/model keys with the last entry winning; missing reports
// that the file does not exist yet and its embedded default was used. The returned comment is the file's
// `_comment` hint.
func resolveModels(catalogDir string, providers []providerEntry) ([]modelEntry, string, bool, error) {
	models, comment, missing, err := parseModels(catalogDir)
	if err != nil {
		return nil, "", false, err
	}
	if p := missingProvider(providers, models); p != "" {
		return nil, "", false, fmt.Errorf("%s: a model names provider %q, which is not defined in %s",
			modelCatalogFile, p, providerCatalogFile)
	}
	return models, comment, missing, nil
}

// missingProvider returns the first model entry's provider that the provider list does not define, or ""
// when every model resolves.
func missingProvider(providers []providerEntry, models []modelEntry) string {
	known := make(map[string]bool, len(providers))
	for _, p := range providers {
		known[p.Provider] = true
	}
	for _, m := range models {
		if !known[m.Provider] {
			return m.Provider
		}
	}
	return ""
}

// dedupeProviders collapses duplicate provider keys, the last entry winning, so the indexed catalog
// never resolves a key twice.
func dedupeProviders(entries []providerEntry) []providerEntry {
	out := make([]providerEntry, 0, len(entries))
	index := make(map[string]int, len(entries))
	for _, e := range entries {
		if i, ok := index[e.Provider]; ok {
			out[i] = e
			continue
		}
		index[e.Provider] = len(out)
		out = append(out, e)
	}
	return out
}

// dedupeModels collapses duplicate provider/model keys, the last entry winning, so the indexed catalog
// never resolves a key twice.
func dedupeModels(entries []modelEntry) []modelEntry {
	out := make([]modelEntry, 0, len(entries))
	index := make(map[string]int, len(entries))
	for _, e := range entries {
		key := modelKey(e.Provider, e.ModelID)
		if i, ok := index[key]; ok {
			out[i] = e
			continue
		}
		index[key] = len(out)
		out = append(out, e)
	}
	return out
}

func indexProviders(entries []providerEntry) map[string]providerEntry {
	providers := make(map[string]providerEntry, len(entries))
	for _, e := range entries {
		providers[e.Provider] = e
	}
	return providers
}

func modelKey(provider, modelID string) string {
	return provider + "/" + modelID
}

// Reload re-reads both catalogs — seeding any missing file — and rebuilds the indexes; a failure leaves
// the previous catalogs in place. The catalog lock is taken first, matching the mutation order, so a
// concurrent two-file write is never observed half-applied.
func (r *Registry) Reload() error {
	unlock, err := lockCatalogDir(r.catalogDir)
	if err != nil {
		return err
	}
	defer unlock()

	r.mu.Lock()
	defer r.mu.Unlock()

	if err := r.load(); err != nil {
		return err
	}
	r.buildIndex()
	return nil
}

func (r *Registry) buildIndex() {
	r.index = make(map[string]int, len(r.models))
	for i, e := range r.models {
		r.index[modelKey(e.Provider, e.ModelID)] = i
	}

	adapterProviders := make(map[string][]string)
	seen := make(map[string]bool)
	for _, e := range r.models {
		p := r.providers[e.Provider]
		pk := p.Adapter + ":" + e.Provider
		if seen[pk] {
			continue
		}
		seen[pk] = true
		adapterProviders[p.Adapter] = append(adapterProviders[p.Adapter], e.Provider)
	}

	r.adapters = make(map[string][]string, len(adapterProviders))
	for adapter := range adapterProviders {
		provs := adapterProviders[adapter]
		slices.Sort(provs)
		r.adapters[adapter] = provs
	}
}

func entryToCapability(e *modelEntry) *ModelCapability {
	return &ModelCapability{
		CanDisableReasoning:      e.DisableReasoning,
		ReasoningEffortLevels:    e.ReasoningEfforts,
		SupportsTemperature:      e.SupportsTemperature,
		SupportsPromptCaching:    e.SupportsPromptCaching,
		SupportsStructuredOutput: e.SupportsStructuredOutput,
		SupportsVision:           e.SupportsVision,
		ImageMediaTypes:          e.ImageMediaTypes,
		MaxInputTokens:           e.MaxInputTokens,
		MaxOutputTokens:          e.MaxOutputTokens,
		UsesMaxCompletionTokens:  e.UsesMaxCompletionTokens,
		UsesResponsesEndpoint:    e.UsesResponsesEndpoint,
		ReasoningKnob:            ReasoningKnob{Toggle: e.ReasoningToggle, Effort: e.ReasoningEffortField}.clone(),
	}
}

// Lookup returns the capability of a provider/model pair, nil when the pair is not cataloged. A provider
// the catalog does not define under its current name resolves through providerAliases.
func (r *Registry) Lookup(provider, modelID string) *ModelCapability {
	r.mu.RLock()
	defer r.mu.RUnlock()

	i, ok := r.index[modelKey(r.resolveProvider(provider), modelID)]
	if !ok {
		return nil
	}
	return entryToCapability(&r.models[i])
}

// providerAliases maps the provider names older default catalogs used to the names models.dev gives the
// same providers, so configurations written against those defaults keep resolving after a catalog reset.
var providerAliases = map[string]string{
	"qwen":  "alibaba",
	"zhipu": "zai",
}

// resolveProvider returns the provider itself when the catalog defines it, else the current name of a
// legacy alias, else the provider unchanged. Callers hold the read lock.
func (r *Registry) resolveProvider(provider string) string {
	if _, ok := r.providers[provider]; ok {
		return provider
	}
	if current, ok := providerAliases[provider]; ok {
		return current
	}
	return provider
}

// Adapters lists the distinct adapter keys in the catalog, sorted.
func (r *Registry) Adapters() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	result := make([]string, 0, len(r.adapters))
	for a := range r.adapters {
		result = append(result, a)
	}
	slices.Sort(result)
	return result
}

// ProvidersForAdapter lists the providers an adapter serves, sorted;
// empty for an unknown adapter.
func (r *Registry) ProvidersForAdapter(adapter string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	provs := r.adapters[adapter]
	if provs == nil {
		return []string{}
	}
	return provs
}

// ModelsForProvider lists a provider's catalog models with their
// capabilities, ordered by model id.
func (r *Registry) ModelsForProvider(provider string) []ProviderModel {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var result []ProviderModel
	for i := range r.models {
		e := &r.models[i]
		if e.Provider != provider {
			continue
		}
		result = append(result, ProviderModel{
			ID:           e.ModelID,
			DisplayName:  e.DisplayName,
			Capabilities: *entryToCapability(e),
		})
	}
	slices.SortFunc(result, func(a, b ProviderModel) int {
		return strings.Compare(a.ID, b.ID)
	})
	return result
}

// ProviderDefaultURL returns the provider's official URL from the provider catalog, empty when unknown.
func (r *Registry) ProviderDefaultURL(provider string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.providers[r.resolveProvider(provider)].OfficialURL
}

// ProviderSessionHeader returns the header a provider expects its client
// session identifier in, or "" when the provider does not ask for one.
func (r *Registry) ProviderSessionHeader(provider string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.providers[r.resolveProvider(provider)].SessionHeader
}

// ProviderAdapter returns the provider's adapter kind, custom when the provider catalog does not name one.
func (r *Registry) ProviderAdapter(provider string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[r.resolveProvider(provider)]
	if !ok {
		return "custom"
	}
	return p.Adapter
}
