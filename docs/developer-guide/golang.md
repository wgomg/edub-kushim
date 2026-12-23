# Developer Guide — The Go of edub-kushim

This guide explains how the Go in edub-kushim is structured and which idioms
the codebase actually uses, with real snippets and file references. It is aimed
at developers familiar with the language, new to this codebase, who need to get
productive fast — it does not teach Go itself.

It complements the other docs:

| Document | What it answers |
|---|---|
| `architecture.md` | How the system is designed (pipeline, processes, database model) |
| `manual/cli.md`, `manual/api.md` | CLI + API usage |
| `docs/project-tree.md` | Generated directory map of the whole repository (`make docs-tree`) |
| `frontend.md` | The SvelteKit/Svelte 5 side of this repository |
| `postgresql.md` | The PostgreSQL features behind the schema and queries |
| `semantic-matching.md`, `algorithms.md`, `cgo.md`, `ocr-pipeline.md`, `task-system.md`, `llm.md` | Topic deep dives (embeddings, TextRank, C wrappers, OCR, task semantics, LLM integration) |
| **`golang.md` (this)** | *How Go itself is used in this codebase* |

Everything here is a description of code that exists today. If a snippet looks
wrong, trust the code, not the doc.

---

## Table of contents

1. [Codebase map](#1-codebase-map)
2. [Functions and defer idioms](#2-functions-and-defer-idioms)
3. [Structs, methods, and receivers](#3-structs-methods-and-receivers)
4. [Interfaces: the adapter pattern](#4-interfaces-the-adapter-pattern)
5. [Embedding: composition over inheritance](#5-embedding-composition-over-inheritance)
6. [Error handling](#6-error-handling)
7. [`context.Context`](#7-contextcontext)
8. [Goroutines](#8-goroutines)
9. [Channels](#9-channels)
10. [The `sync` package](#10-the-sync-package)
11. [Timers and tickers](#11-timers-and-tickers)
12. [Processes, signals, and sockets](#12-processes-signals-and-sockets)
13. [Database access with sqlc](#13-database-access-with-sqlc)
14. [Configuration](#14-configuration)
15. [`//go:embed`](#15-goembed)
16. [Build tags and cgo](#16-build-tags-and-cgo)
17. [The HTTP layer](#17-the-http-layer)
18. [The CLI layer](#18-the-cli-layer)
19. [Logging](#19-logging)
20. [Testing](#20-testing)
21. [Generics](#21-generics)
22. [Feature → file quick reference](#22-feature--file-quick-reference)
23. [Idioms checklist and gotchas](#23-idioms-checklist-and-gotchas)

---

## 1. Codebase map

```
cmd/kushim/main.go          kushim binary: CLI entry, command dispatch, hidden subprocess entry points
cmd/edub/main.go            edub binary: REST API server (+ tiny command dispatch)
internal/
  api/                      HTTP server, middleware, permission gates
  api/handlers/             one struct per resource (Tag, Document, Task, ...) + the API DTOs
  api/wizard/               setup wizard server + embedded SPA
  auth/                     JWT, API keys, roles, context keys
  backup/                   backup/restore + scheduler + rsync mirror + their task handlers
  cgo/                      MuPDF CGo glue (real + !cgo stub twins)
  config/                   config structs, defaults, validation, polling watcher
  database/                 sqlc-generated queries + client + migrations + test harness
  documents/                document domain: consumption (consumer, scan + its task handlers),
                            storage, mime, and the document-processing adapters (ocr,
                            textextractor, converter, pdfoptimizer, thumbnail)
  enrichment/               async enrich step + its task handlers
  errs/                     the error-kind contract (see §6)
  llm/                      LLM model catalog registry
  llm/analyzer/             LLM content analyzer adapter
  matcher/                  tag matcher: Hugot engine, socket client, embedding cache
  ops/                      process layer: cli/ (kushim verbs), queue/ (daemon + LISTEN/NOTIFY),
                            consume/ (per-batch child), setup/, container/ (DI), flags/,
                            configtask/ (migration task handlers)
  search/                   full-text + structured search
  service/                  business logic over database queries (Batch, Tag, People, ...)
  service/crud.go           shared aggregate struct (CrudServices)
  static/                   embedded SvelteKit build
  tags/                     tag store, measurement, coverage audit, policy, reconciliation + the tagmeasure/tagidentity/tagaudit handlers
  task/                     task engine: registry, transactional enqueue, runner (claim → guarded complete/fail → settle), batch runner with per-type worker sets
  testutil/                 shared test helpers and mocks
  tools/                    the tool adapter layer + composition root (Runner)
  tools/textreducer/        TextRank-based text reduction adapter
  types/                    closed task-system vocabulary registry
  version/                  version string (injected via -ldflags)
```

Two binaries, same module:

- **`kushim`** — CLI, document processing, queue daemon, matcher daemon. Built
  with `CGO_ENABLED=1` (Tesseract, Leptonica, MuPDF, Hugot linked statically).
- **`edub`** — REST API + web UI. Built with `CGO_ENABLED=0`. Pure Go.

Always build through the Makefile — it sets `-tags "XLA,ORT"` (consumed by
 the Hugot/ORT dependency chain) and the CGo environment, e.g. `make build`
 after `make build-deps`. See `AGENTS.md` for the full build story.

Project stances to know before reading further:

- **The standard library is the framework.** No web, CLI, DI, or assert
  framework; `go.mod` is small (pgx, sqlc output, goose, viper-for-writes-only,
  lumberjack) and the project's idioms are hand-rolled and consistent.
- **Pointer receivers everywhere** — structs carrying `sync.Mutex`/`atomic`
  fields must never be copied (§3).
- **The batch workers poll the database; it is not a job queue** (§8).
- **No `errgroup`, no testify** — WaitGroup + channels + `sync.Once`, and
  hand-rolled mocks (§10, §20).

---

## 2. Functions and defer idioms

Constructors and services return `(value, error)`; the interesting part is how
`defer` is used. Three shapes recur:

**Panic → error** (`internal/task/execute.go:237`, `Runner.Next`) — a named
return lets the deferred closure convert a worker panic into an error so the
loop logs and continues instead of dying:

```go
func (r *Runner) Next(ctx context.Context, taskType types.TaskType) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			r.logger.Error("", "handler panic recovered: %v", rec)
			err = fmt.Errorf("handler panic: %v", rec)
		}
	}()
	// ...
}
```

**Rollback only on failure** (`internal/documents/consumption/consumer.go:292`) — the
deferred closure inspects the named `err`:

```go
defer func() {
	if err != nil {
		tx.Rollback()
		if file.StorageProcessedPath != nil {
			RemoveFile(*file.StorageProcessedPath)
		}
		// ...
	}
}()
```

**Timing log** (`internal/documents/consumption/consumer.go:116`):

```go
start := time.Now()
defer func() {
	elapsed := time.Since(start)
	c.logger.Info(documentID, "finished consumption %s in %s", ...)
}()
```

Dependency injection also travels as function values: `NewServer(...)`
receives closures like `getSecret func() string` and `validateAPIKey func(ctx,
rawKey) (*database.User, error)` (`internal/api/server.go:101-128`) so the
HTTP layer never touches config internals directly.

---

## 3. Structs, methods, and receivers

**Every method in this codebase uses a pointer receiver** (`*Tag`, `*Runner`,
`*Queries`), for two reasons: methods may mutate state, and structs
containing `sync.Mutex`/`sync.RWMutex`/`atomic` fields must never be copied —
`matcher.TagEmbeddingStore` and `log.Logger` are always used through `*T`.

Struct tags do triple duty in the config layer — YAML for the file,
`mapstructure` for the API's dot-key PATCH path, JSON for responses
(`internal/config/config.go:23`):

```go
type LoggingConfig struct {
	MaxSize    int  `mapstructure:"max_size" yaml:"max_size" json:"max_size"`
	MaxBackups int  `mapstructure:"max_backups" yaml:"max_backups" json:"max_backups"`
	MaxAge     int  `mapstructure:"max_age" yaml:"max_age" json:"max_age"`
	Compress   bool `mapstructure:"compress" yaml:"compress" json:"compress"`
}
```

`json:"-"` excludes a field from serialization (`internal/tools/runner.go:74`
marks `PassContext` so it never leaks to clients).

Constructors are exported `NewXxx` functions that validate inputs and return
`(*T, error)`; factories for pluggable capabilities return the *interface*
instead (`NewTextExtractor(...) (TextExtractor, error)`, §4):

```go
// internal/documents/textextractor/pdftotext.go:22 — validates at startup, with an install hint
func NewPDFToText(logger *log.Logger, cfg config.ToolConfig) (*PDFToText, error) {
	path, err := exec.LookPath("pdftotext")
	if err != nil {
		return nil, fmt.Errorf("pdftotext not found in PATH (install poppler-utils): %w", err)
	}
	// ...
}
```

Pointer conventions worth keeping in mind:

- `*string` / `*int64` in API types mean "optional / not present", distinct
  from zero (`""`, `0`); nil encodes as JSON `null` (`ContentAnalysisResult.Title
  string` vs `Stats *json.RawMessage`, `internal/tools/runner.go:66-75`).
- Aggregates hold pointers, not copies: `Consumer` holds `*config.Config`, so
  config hot-reload via `atomic.Pointer` is visible everywhere (§14).

---

## 4. Interfaces: the adapter pattern

The tool layer is built entirely on implicit interface satisfaction; this
section is the heart of the project's design.

### The adapter family

Each processing capability is one interface plus a factory that switches on the
configured engine:

```go
// internal/documents/textextractor/adapter.go:11
type TextExtractor interface {
	Extract(ctx context.Context, path string, mimeType string) (*string, error)
	CanHandle(mimeType string) bool
	Name() string
}
```

Implementations: `*PDFToText` (external `pdftotext` binary), `*MuPDF` (in-process
cgo), `*Docx`, `*Odt`, `*Gopdf` — plus `*CompositeExtractor`, which implements
the same interface by delegating to a slice of the same interface
(Chain-of-Responsibility):

```go
// internal/documents/textextractor/adapter.go:17
type CompositeExtractor struct {
	extractors []TextExtractor
}

func (c *CompositeExtractor) Extract(ctx context.Context, path string, mimeType string) (*string, error) {
	for _, ext := range c.extractors {
		if ext.CanHandle(mimeType) {
			return ext.Extract(ctx, path, mimeType)
		}
	}
	return nil, fmt.Errorf("composite: no extractor found for MIME type %s", mimeType)
}
```

The same pattern repeats for `ocr.OCR`, `converter.DocumentConverter`,
`pdfoptimizer.PdfOptimizer`, `textreducer.TextReducer`, `analyzer.Analyzer` /
`analyzer.TagAdjudicator` / `analyzer.TagQualityJudge`,
`matcher.Matcher` / `matcher.Embedder`.

Two styles of factory coexist, and the distinction is idiomatic:

- Concrete constructors return `(*T, error)` (`NewOcrMyPdf`, `NewPDFToText`,
  `NewGhostscript`, ...).
- Capability factories return the *interface* (`NewOCR(...) (OCR, error)`,
  `NewTextExtractor(...) (TextExtractor, error)`) — the caller doesn't care
  which engine was configured.

### The composition root: `tools.Runner`

`internal/tools/runner.go:28` is a plain struct holding one adapter per
capability — no interface wrapping it:

```go
type Runner struct {
	logger           *log.Logger
	config           *config.Config
	textExtractor    textextractor.TextExtractor
	ocr              ocr.OCR
	pdfOptimizer     pdfoptimizer.PdfOptimizer
	documentConverter converter.DocumentConverter
	tagMatcher       matcher.Matcher
	contentAnalyzer  analyzer.Analyzer
	tagAdjudicator   analyzer.TagAdjudicator
	tagQualityJudge  analyzer.TagQualityJudge
	textReducer      textreducer.TextReducer
}
```

`NewRunner` wires whichever engines the config selects. This is dependency
injection by constructor argument — no framework involved.

### Interface extraction for testability (consumer pays)

`internal/documents/consumption/consumer.go:40` defines a *small, private* interface
covering only the `Runner` methods the consumer uses, so tests can inject a
mock without mocking the whole tool stack:

```go
// runner is an interface covering the subset of *tools.Runner methods that
// Consumer.Process depends on. *tools.Runner satisfies it automatically.
type runner interface {
	ExtractText(ctx context.Context, path string, mimeType string) (*tools.TextExtractionResult, error)
	OCR(ctx context.Context, docId, path string) (*tools.OCRResult, error)
	OptimizePdf(ctx context.Context, docId, path string) (*tools.PdfOptimizationResult, error)
	ConvertToPdf(ctx context.Context, path string, mimeType string) (*string, error)
}

var _ runner = (*tools.Runner)(nil)
```

The `var _ runner = (*tools.Runner)(nil)` line is a **compile-time assertion**:
if `*tools.Runner` ever stops satisfying `runner`, the build fails. The project
uses this trick wherever correctness depends on an implicit relationship (also
in `internal/backup/backup_task.go:18` and `internal/enrichment/enrich.go`).

### Optional interface discovery

Interfaces can be *discovered* at runtime with a type assertion. A handler
retrieves a request-scoped bag from the context by asserting its type,
tolerating its absence:

```go
// internal/api/handlers/parambag.go:123
func GetParamBag(r *http.Request) *ParamBag {
	if pb, ok := r.Context().Value(paramBagKey).(*ParamBag); ok {
		return pb
	}
	return nil
}
```

The `ok` form of the assertion keeps a missing value a graceful no-op
instead of a panic; the same shape appears wherever an interface is optional.

### One interface, two worlds apart

`matcher.Matcher` has two implementations that are physically different
processes: `*Hugot` (in-process ONNX model, cgo build) and `*MatcherClient`
(HTTP over a Unix socket to the `kushim hugot` daemon). The rest of the system
cannot tell them apart — which is exactly how `edub` (pure Go, no cgo) still
gets embeddings: it uses the client implementation.

### Small dependency interfaces

The batch workers drive the *minimum* interface they need:

```go
// internal/task/execute.go:355 — what the worker sets poll
runner := NewRunner(deps.Store, deps.Registry, deps.Logger)
```
with `Runner.Next(ctx, taskType)` the single method the loop calls.

This is the "accept interfaces, return structs" rule in practice: consumers
name the two or three methods they actually need.

---

## 5. Embedding: composition over inheritance

Struct fields can be *embedded* anonymously (just a type name, no field name);
the embedded type's methods and fields are promoted to the outer type. Three
deliberate uses:

### 1. `database.Client` embeds sqlc's `*Queries`

```go
// internal/database/client.go:8
type Client struct {
	*Queries
	db *sql.DB
}

func NewClient(db *sql.DB) *Client {
	return &Client{Queries: New(db), db: db}
}

func (c *Client) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	return c.db.BeginTx(ctx, opts)
}
```

Every generated query method (`GetDocument`, `CreateTask`, ...) is promoted, so
`client.GetDocument(...)` works directly — while `Client` adds transaction
support on top. This is the "wrapper with promotions" idiom.

### 2. `handlers.BatchItem` embeds `BatchCounts` for reuse

```go
// internal/api/handlers/task.go
type BatchItem struct {
	BatchID   string `json:"batch_id"`
	Status    string `json:"status"`
	Origin    string `json:"origin"`
	Schedule  string `json:"schedule,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	BatchCounts
	OwnerPID   int64  `json:"owner_pid,omitempty"`
	DurationMs *int64 `json:"duration_ms,omitempty"`
}
```

`BatchCounts` (`internal/api/handlers/task.go`) holds the per-status task
histogram plus the owner's liveness; embedding promotes its fields into
`BatchItem`, so the batch list, the single-batch endpoint, the task list's
summary and the dashboard share one JSON shape without redeclaring the
counts.

### 3. `auth.Claims` embeds `jwt.RegisteredClaims`

```go
// internal/auth/claims.go:23
type Claims struct {
	UserID   int64  `json:"user_id"`
	Username string `json:"username"`
	Role     string `json:"role"`
	jwt.RegisteredClaims
}
```

The embedded type brings the standard JWT fields (`exp`, `iat`, ...) and all
their validation logic into the custom claims — the JWT library's parser walks
the promoted methods.

---

## 6. Error handling

Errors are wrapped with `%w` as they travel up; sentinels are tested with
`errors.Is`, typed errors extracted with `errors.As` (the `task.Error` type is
covered in `task-system.md` §4). The project-specific part is the
**`internal/errs` contract**.

`errs` defines four kinds and a `*Error` carrying `Kind`, `Op` (the operation),
and `Cause`, with `Unwrap` returning the cause (`internal/errs/errs.go:21`):

```go
type Kind int

const (
	KindNotFound Kind = iota
	KindConflict
	KindInvalid
	KindInternal
)
```

Services translate database errors into this contract at the boundary —
`errs.FromDB` maps `sql.ErrNoRows` → NotFound, unique violations → Conflict,
everything else → Internal (`internal/errs/errs.go:101`):

```go
func FromDB(err error, op string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ENotFound(op, err)
	}
	if IsConstraint(err) {
		return EConflict(op, err)
	}
	return EInternal(op, err)
}
```

PostgreSQL error codes are inspected through `errors.As` to a `*pgconn.PgError`
(`IsConstraint`, `IsForeignKey`, `IsBusy` — unique violations, FK violations,
deadlock/serialization). `IsConstraintOn` narrows a unique violation to one
constraint or index by name, for callers that skip work on one specific
conflict but abort on any other.

Handlers convert kinds to HTTP statuses (`internal/api/handlers/errors.go:14`):

```go
kind := errs.KindOf(err)
switch kind {
case errs.KindNotFound:
	http.Error(w, op+" not found", http.StatusNotFound)
case errs.KindConflict:
	// 409
case errs.KindInvalid:
	// 400
default:
	// 500, logged with the request ID
}
```

The takeaway: **wrap with `%w`, translate at the service boundary with
`errs.FromDB`, classify with `errs.KindOf`, and never leak raw DB errors to
handlers.**

**Deliberately ignored errors are explicit.** An error that is genuinely
unactionable — best-effort cleanup (`os.Remove`, read-only `Close`), a
fire-and-forget child wait, `slog.Handler.Handle` — is written as
`_ = call(...)` (or `_, _ =` when the callee also returns a value) so the
intent is visible at the call site. `revive`'s `unhandled-error` rule
allowlists the callees whose errors never carry information (the `fmt.Print*`
family, in-memory buffer writes, and `json.Encoder.Encode` response writes)
and excludes test files; every other bare call fails `make check`.

---

## 7. `context.Context`

`context.Context` is the first parameter of almost every function that touches
I/O; long-running components own a cancelable context and propagate it to all
their goroutines, and every goroutine checks `ctx.Done()` (§8). The
codebase-specific bits:

**Signals → cancellation** (`internal/ops/consume/consume.go:35` — a reusable
pattern):

```go
func watchSignals(ctx context.Context, cancel context.CancelFunc) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-ctx.Done():
		}
		signal.Stop(sigCh)
	}()
}
```

**Typed context keys.** HTTP middleware injects per-request values; keys are
typed to avoid collisions (`internal/auth/claims.go:30`), and handlers read
them back with the two-value type assertion (`api/permission.go:16`):

```go
type contextKey string

const UserIDKey contextKey = "userID"
const RoleKey contextKey = "role"
```

```go
role, _ := r.Context().Value(auth.RoleKey).(string)
```

The request ID rides a typed key as well: `log.WithReqID` stores it and
`log.ReqIDFrom` reads it back (`internal/log/logger.go:379-394`), so the
key type stays unexported and the accessors are the only way in or out.

The param bag rides the same mechanism (`internal/api/handlers/parambag.go:110`): a
private `contextKey` + `WithParamBag`/`GetParamBag` pair.

**Timeouts are enforced independently of adapter cooperation.** Because not
every adapter checks `ctx`, the runner wraps calls with the generic
`runWithTimeout` (§21), so the context wins even when the callee doesn't
select on it.

---

## 8. Goroutines

The project's goroutines always follow two rules: **listen for an explicit
stop channel AND `ctx.Done()`**, and **never share memory except through
channels or guarded fields**.

### The batch runner: `internal/task`

`task.RunBatch` spins up **worker sets** — one goroutine per task type,
sized by that type's declared concurrency — and each worker *polls* the
database on a ticker rather than receiving jobs from a channel. The DB
(`ClaimNextPending`) is the queue; the worker count just bounds concurrency
(`internal/task/execute.go:354`):

```go
for range workersForType {
	workers.Go(func() {
		for {
			select {
			case <-runCtx.Done():            // explicit stop + parent cancel
				return
			case <-time.After(batchClaimCadence):
			}
			if err := runner.Next(runCtx, taskType); err != nil {
				deps.Logger.Error("", "%s worker: %v", taskType, err)
			}
		}
	})
}
```

The loop is the canonical bounded-poll shape: an explicit stop
(`runCtx` cancellation, courtesy of `context.WithCancel` and the deferred
`stopWorkers()`), and the work tick. The handler is a pure function —
claiming, completing, failing and settling guard themselves against a racing
reaper (§4)

Workers crash-restart: a panic is converted to an error (§2), which makes
`Next` log and continue instead of dying (the handler panic recovery lives in
§4).

---

## 9. Channels

Four patterns recur; all solve a specific problem *here*.

**Unbuffered channel for backpressure** (`internal/documents/storage/orphaned.go:40`) —
the producer blocks until the consumer takes each item, so a slow consumer
throttles the disk scan naturally. A separate buffered `error` channel carries
the first walk error:

```go
func WalkStorageDir(storageDir string) (<-chan OrphanedFileInfo, <-chan error) {
	infos := make(chan OrphanedFileInfo)  // unbuffered — backpressure
	errs := make(chan error, 1)
	go func() {
		defer close(infos)
		defer close(errs)
		// walk...
	}()
	return infos, errs
}
```

**Non-blocking send (notification coalescing)** (`internal/ops/dispatch/notify.go:59-63`)
— Postgres NOTIFYs become wake-up hints; if the channel is full the
notification is *dropped* — the 30-second safety timer is the source of truth,
so dropping is safe:

```go
select {
case notifyCh <- struct{}{}:
default: // channel full -> drop; the safety poll re-checks anyway
}
```

**Buffered result channel (goroutine-leak prevention)** — `runWithTimeout`
(`internal/tools/runner.go:81`, shown in §21) uses a **capacity-1** buffer so
that even when the context wins the race, the goroutine's send completes and
it exits instead of blocking forever.

**`struct{}` as a signal** — channels that carry no data use `chan struct{}`:
zero bytes and impossible to misuse (`stopCh`, `notifyCh`, `done`).

The fullest producer/consumer example (buffered job channel, N workers ranging
over it, results collected by index so page order stays deterministic) is the
OCR page pipeline — see `ocr-pipeline.md` §5.

---

## 10. The `sync` package

The primitives are used in small, scoped guards; the applications worth
knowing:

**Read-heavy caches take `RWMutex` and return deep copies** so callers can't
race the lock (`internal/matcher/embedding_store.go:49`):

```go
func (e *EmbeddingStore) Entries() map[string][]float32 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make(map[string][]float32, len(e.entries))
	for k, v := range e.entries {
		out[k] = append([]float32(nil), v...)   // copy the slice
	}
	return out
}
```

**Bounded shutdown**: `RunBatch`'s `stopAndWait` races `workers.Wait()`
against a deadline context (`internal/task/execute.go:378`):

```go
stopAndWait := func(op string) {
	stopWorkers()
	done := make(chan struct{})
	go func() { workers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(batchShutdownTimeout):
		deps.Logger.Info("", "batch %s: %s worker shutdown timed out", batchID, op)
	}
}
```

The drain order is layered: the worker context is cancelled first
(`stopWorkers`), then the wait is bounded, so a stuck handler still loses the
shutdown race rather than hanging the child

**`sync.Once` for idempotent cleanup** — `Stop` can be called twice safely
(`internal/ops/queue/queue.go`, `stopNotify`); also the heartbeat stop (`task/heartbeat.go:15`)
and the tessdata download guard (`ocr/tessdata.go:15`):

```go
notifyOnce.Do(func() {
	close(stopCh)
	if cancel != nil {
		cancel()
	}
})
```

**`atomic.Pointer[T]` for lock-free config hot-reload.** The DI container
stores the live config this way (`internal/ops/container/container.go:29`):

```go
cfg atomic.Pointer[config.Config]
```

Every runtime config read outside the container goes through
`c.GetConfig()`; the polling watcher and the queue daemon publish reloads with
`c.SetConfig(newCfg)` (§14). Readers never block, and
there are no read locks in the hot path. The same pattern powers
`api/server.go:33` and `wizard/server.go:36`.

There is **no `errgroup`** in this codebase — `golang.org/x/sync` is not
imported. The idiomatic alternatives above (WaitGroup + channels, `sync.Once`)
fill the role.

---

## 11. Timers and tickers

Periodic work is a ticker with `defer Stop`, selected against `ctx.Done()` —
used by the heartbeat (`task/heartbeat.go:33`), config watcher
(`config/watcher.go:66`), trash purge (`service/trash.go:248`), task drain
(`database/migrate.go:36`), and queue housekeeping (`queue.go:142`):

```go
ticker := time.NewTicker(5 * time.Second)
defer ticker.Stop()
for {
	select {
	case <-ticker.C:
		// do periodic work
	case <-ctx.Done():
		return
	}
}
```

Resetting a `time.Timer` that already fired (or is about to) is the classic
trap. The queue daemon's 30-second safety net shows the drain-before-`Reset`
dance (`internal/ops/queue/queue.go:156-162`):

```go
safetyTimer := time.NewTimer(safetyInterval)
defer safetyTimer.Stop()

case <-notifyCh:
	// consume...
	if !safetyTimer.Stop() {          // Stop returned false -> it may have fired
		select {
		case <-safetyTimer.C:         // drain the stale value
		default:
		}
	}
	safetyTimer.Reset(safetyInterval)
```

Cancellable backoff selects on both the sleep and the context
(`task/execute.go:118`):

```go
select {
case <-time.After(backoff):
case <-ctx.Done():
	return ctx.Err()
}
```

Retries use exponential backoff (50 ms doubling, max 3 attempts) in
`task/execute.go:197` and `consumption/consumer.go:459`.

---

## 12. Processes, signals, and sockets

### Running external tools

`os/exec` with `CommandContext` — the context cancels the child on timeout or
shutdown. Constructors verify the binary exists at startup with `exec.LookPath`
(§3). Examples: `pdftotext`, `ocrmypdf`, `libreoffice --headless`,
`ghostscript`, `tesseract --list-langs`, and the project's own binaries.

The Gosseract OCR adapter doesn't call Tesseract in-process at all — it
**re-executes itself** with a hidden subcommand (`internal/documents/ocr/gosseract.go:56`):

```go
cmd := exec.CommandContext(ctx, os.Args[0], "internal-ocr",
	"--input", path,
	"--output", outPath,
	"--languages", langStr,
	"--datadir", o.dataDir,
	"--ocr-workers", strconv.Itoa(o.ocrWorkers),
)
cmd.Env = append(os.Environ(), "OMP_THREAD_LIMIT=1")
```

`os.Args[0]` is the running binary; `kushim main.go` special-cases
`internal-ocr` before normal command dispatch. The child's stdout is streamed
into the parent's log through a `bufio.Scanner` goroutine (gosseract.go:80), and
known-harmless stderr noise is filtered (gosseract.go:122).

### Daemonization and PID files

`kushim queue --bg` spawns `exec.Command(os.Args[0], "queue")` with stdio
detached (`internal/ops/queue/queue.go:59`). The daemon writes a PID file and
detects stale entries with a zero signal probe (`queue.go:72`):

```go
if data, err := os.ReadFile(pidFile); err == nil {
	pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data)))
	if parseErr == nil && syscall.Kill(pid, 0) == nil {
		return fmt.Errorf("queue daemon already running (PID %d)", pid)
	}
}
```

### Signals

`signal.Notify` + a buffered channel, blocking receive in `main`
(`cmd/edub/main.go:82`):

```go
quit := make(chan os.Signal, 1)
signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
...
sig := <-quit
ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
defer cancel()
if err := srv.Shutdown(ctx); err != nil { ... }
```

Or conversion to context cancellation via `watchSignals` (§7).

### Unix domain sockets

The tag matcher daemon listens on a Unix socket
(`internal/ops/cli/hugot.go:102`) — with stale-socket removal before listen,
`EADDRINUSE` detected via `errors.As` to `syscall.Errno`, and `os.Remove` after
shutdown. The client speaks plain HTTP over the socket by overriding the
transport's dialer (`internal/matcher/client.go:49`):

```go
client: &http.Client{
	Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return net.Dial("unix", socketPath)
		},
		MaxIdleConns:    1,
		IdleConnTimeout: 120 * time.Second,
	},
},
```

The client sets no `Timeout` of its own — the request context deadline
(`enricher.tagmatcher.timeout`, applied by the runner) is the sole bound.

All RPC calls funnel through one `do()` helper that wraps failures in
`ErrMatcherUnavailable` — which is what makes tag endpoints return 503 when the
matcher daemon is down.

---

## 13. Database access with sqlc

SQL is written by hand in `internal/database/sql/queries/`, and **sqlc** generates
type-safe Go from it (`sqlc generate`; see `sqlc.yaml`). Generated files live in
`internal/database/*.sql.go` and are marked `// Code generated by sqlc. DO NOT
EDIT.` — never edit them by hand, regenerate instead. The pgx driver is
registered by a blank import (`_ "github.com/jackc/pgx/v5/stdlib"`) in
`internal/database/connection.go`.

Every query becomes a method on `*Queries` taking a generated `Params` struct;
`:one` returns one row, `:many` returns `([]T, error)`, `:exec`/`:execrows`
return no rows (the latter reports rows affected). The generated engine is
`database/sql` (configured in `sqlc.yaml`), and the `DBTX` interface
(`internal/database/db.go:12`) is satisfied by both `*sql.DB` and `*sql.Tx`:

```go
type DBTX interface {
	ExecContext(context.Context, string, ...interface{}) (sql.Result, error)
	PrepareContext(context.Context, string) (*sql.Stmt, error)
	QueryContext(context.Context, string, ...interface{}) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...interface{}) *sql.Row
}

func New(db DBTX) *Queries { return &Queries{db: db} }

func (q *Queries) WithTx(tx *sql.Tx) *Queries { return &Queries{db: tx} }
```

`WithTx` re-binds the same query set to a transaction — a transaction is just a
`DBTX`.

### The client and transactions

`database.Client` (§5) embeds `*Queries` and adds `BeginTx`. The canonical
transaction shape (`internal/service/batch.go:400`):

```go
tx, err := s.client.BeginTx(ctx, nil)
if err != nil {
	return 0, errs.FromDB(err, "begin transaction for reset "+batchID)
}
defer tx.Rollback()                          // no-op after a successful Commit

txQ := s.client.Queries.WithTx(tx)           // queries bound to the tx

quarantined, err := txQ.QuarantineProcessingTasksByBatch(ctx, ...)
if err != nil { ... }

if err := tx.Commit(); err != nil {
	return 0, errs.FromDB(err, "commit transaction for reset "+batchID)
}
```

`defer tx.Rollback()` is the safety net: if anything returns early, the
transaction rolls back; after `Commit` the rollback is a harmless no-op.

### Nullables and `json.RawMessage`

Generated models use `sql.NullString` / `sql.NullTime` for nullable columns
(`internal/database/models.go`). Remember: `NullString{Valid: false}` scans as
`NULL`; a zero `NullString` does **not** write `NULL`. The task table's
`payload`/`result` columns are overridden in `sqlc.yaml` to
`*json.RawMessage` so handlers can pass through arbitrary JSON without parsing
it.

### Connection management

`internal/database/connection.go` uses `database/sql` with the pgx driver
(`sql.Open("pgx", dsn)`) and a caller-supplied open-connection ceiling:

```go
db.SetMaxOpenConns(maxOpen)
db.SetMaxIdleConns(min(5, maxOpen))
db.SetConnMaxLifetime(5 * time.Minute)
```

`Open(dsn, maxOpen)` is the connect-only entry: it opens an existing database
with the given ceiling and applies no schema — a forked batch executor connects
through it, with the ceiling sized to the batch it runs. `NewPostgresDB(dsn,
maxOpen)` additionally *creates the database if missing* by connecting to the
`postgres` admin DB and running `CREATE DATABASE` with a quoted, injection-safe
identifier, then opens through `Open`. Only a schema owner applies the schema
(`InitializeSchema`) after opening.

### Migrations and seeds

`internal/database/schema.go` embeds `sql/schema` (see §15) and runs goose
migrations, then executes idempotent seed SQL for tags, tag aliases, document
types, and people types — all from the embedded FS, so binaries are
self-contained.

### The test harness

`internal/database/dbtest.go` gives every test package an isolated database:
name derived from the calling package via `runtime.Caller`
(`edub_test_<pkg_dir>`), ref-counted, auto-dropped with
`DROP DATABASE ... WITH (FORCE)` on cleanup (§20).

---

## 14. Configuration

Config lives in `~/.config/edub-kushim/config.yaml`. The loading philosophy is
**defaults first, overlay the file, then validate**.

### Defaults-first loading (no viper)

`internal/config/config.go:420` reads the YAML with plain `yaml.v3` over a
fully-populated default struct — the file only overrides what it mentions:

```go
func Load(configDir string) (*Config, error) {
	cfg := DefaultConfig(configDir)

	data, err := os.ReadFile(filepath.Join(configDir, "config.yaml"))
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
	} else {
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("unmarshal config: %w", err)
		}
	}
	if err := finalizeConfig(cfg, configDir); err != nil {
		return nil, err
	}
	return cfg, nil
}
```

`finalizeConfig` is the validation pass: required fields, `~` expansion, absolute
path enforcement, and derived paths (e.g. the Hugot model dir). Its error
strings are matched by the CLI to print friendly advice
(`cmd/kushim/main.go:134` special-cases "ocr.languages is required").

Struct tags do triple duty — YAML for the file, `mapstructure` for the API's
dot-key PATCH path, JSON for responses (§3).

### viper: writes only

Viper is used exclusively to *write/edit* YAML with dot-notation keys and
permissions — never to load:

```go
// internal/config/setup.go:76
v := viper.New()
v.SetConfigType("yaml")
v.SetConfigPermissions(0600)
// ...
v.Set("consumer.ocr.languages", languages)
v.WriteConfigAs(configPath)
```

Config edits are atomic: write to a temp dir, *validate by loading*, then
`os.Rename` over the real file (`internal/ops/cli/config.go:194`).

### Hot reload

`config.Watcher` polls the file's `ModTime` on a ticker (`internal/config/watcher.go:66`)
and calls an `onReload` callback; the callback does `container.SetConfig(newCfg)`
(§10). Every consumer reads `c.GetConfig()`. No restart needed, no locks in the
read path.

---

## 15. `//go:embed`

`//go:embed` bakes files into the binary at compile time — this is how the
project ships self-contained binaries. Five sites:

| Directive | What's embedded | Consumed as |
|---|---|---|
| `internal/static/fs.go:11` `//go:embed build` | SvelteKit SPA build | `embed.FS` → `fs.Sub(buildFS, "build")` → `http.FileServer` |
| `internal/api/wizard/fs.go:8` `//go:embed static` | setup wizard SPA | same `fs.Sub` pattern |
| `internal/database/schema.go:11` `//go:embed sql/schema` | migrations + seeds | `goose.SetBaseFS(SchemaFS)` + `ReadFile` |
| `internal/llm/registry.go:20` `//go:embed provider_catalog.json` | default LLM provider catalog, seeded into the config dir on first load | `[]byte` |
| `internal/llm/registry.go:23` `//go:embed model_catalog.json` | default LLM model catalog, seeded into the config dir on first load | `[]byte` |
| `internal/documents/ocr/font_embed.go:11` `//go:embed kushim_font.ttf` | TrueType font for invisible OCR text layer | `[]byte` → `pdf.AddUTF8FontFromBytes` |

A directory embeds as an `embed.FS` (plus `fs.Sub` when the embed root is a
parent dir); a single file embeds as `[]byte` (single-file embeds need the
`_ "embed"` import). Because `//go:embed build` requires the SPA to exist at
compile time, the Makefile runs `make web-build` before `make build` (see
`AGENTS.md`; CI stages the build with `make stage-web`).

---

## 16. Build tags and cgo

The heavy C dependencies (MuPDF, Tesseract/Leptonica, Hugot) are only linked
into `kushim`; `edub` stays `CGO_ENABLED=0`. Code touching C is gated by the
implicit `cgo` build tag, and `edub` gets a stub or talks to `kushim` over the
Unix socket instead.

- **Stub twins**: `mupdf_wrapper.go` (`//go:build cgo`) and `mupdf_nocgo.go`
  (`//go:build !cgo`) declare the same API, including the `Pixmap` and
  `CleanOptions` handle types, and the stubs degrade gracefully
  (`countPages()` returns 0, so ingestion is not blocked).
- **`init()` factory swap**: the OCR factory's default fails with a clear
  message; the cgo build overrides `newGosseract` in `init()`. Full mechanics
  in `cgo.md` §7.
- The `-tags "XLA,ORT"` requirement comes from the Hugot dependency chain — no
  source file in this repo carries an `XLA`/`ORT` tag itself.

Everything about the preamble, the C helper layer, and memory discipline
across the boundary is in [`cgo.md`](cgo.md).

---

## 17. The HTTP layer

`edub` is a plain `net/http` server — no framework.

### Routing: Go 1.22 method patterns

Routes are registered with method + wildcard patterns; `{id}` captures a path
segment (`internal/api/server.go:223`):

```go
mux.Handle("GET /api/v1/documents", RequireRole(viewer...)(http.HandlerFunc(docHandler.ListDocuments)))
mux.Handle("GET /api/v1/documents/{id}", RequireRole(viewer...)(http.HandlerFunc(docHandler.GetDocument)))
mux.Handle("PUT /api/v1/documents/{id}", RequireRole(editor...)(http.HandlerFunc(docHandler.UpdateDocument)))
```

Handlers read the wildcard with `r.PathValue("id")` (e.g.
`internal/api/handlers/tag.go:146`). The SPA fallback route uses the catch-all
`GET /{path...}` (`internal/api/handlers/static.go:14`), serving the embedded build and falling back
to `/` for client-side routing.

### Handler structs

Each resource is a struct holding its dependencies; methods are the handlers
(`internal/api/handlers/tag.go:33`):

```go
type TagHandler struct {
	tag      *curation.Tag
	identity *curation.TagIdentity
	logger   *log.Logger
}
func (h *TagHandler) List(w http.ResponseWriter, r *http.Request) { ... }
```

Dependencies are shared through `service.CrudServices` (`internal/service/crud.go:8`),
a plain struct of service pointers for the non-tag services; the curation tag
services are passed directly to the handlers that use them — all assembled once
in `NewServer`.

### Middleware

Middleware is `func(http.Handler) http.Handler`. Role gating is a middleware
*factory* — `RequireRole(allowed ...auth.Role)` closes over the allowed roles
and returns the middleware (`internal/api/permission.go:9`). The chain is
built inside-out at the single call site (`internal/api/server.go:168`):

```go
handler := requestMiddleware(s.logger,
	AuthMiddleware(rateLimitMiddleware(s.rateLimiter, parambagMiddleware(mux)), s.rateLimiter,
		getSecret, getAuthEnabled, validateAPIKey, getUserByID))
```

`requestMiddleware` injects a request ID and logs each request
(`server.go:353`):

```go
reqID := uuid.New().String()
ctx := log.WithReqID(r.Context(), reqID)
logger.Info("", "%s %s REQID=%s", r.Method, r.URL.Path, reqID)
next.ServeHTTP(w, r.WithContext(ctx))
```

Auth middleware (Bearer token, `edub_token` cookie, or `ek_`-prefixed API key)
injects the identity into the context (§7), and the "auth disabled" mode injects
a synthetic admin — the whole server still works for local setups.

### Server lifecycle

`http.Server` with explicit timeouts (`ReadTimeout`, `WriteTimeout`,
`IdleTimeout`), started in a goroutine, shut down gracefully via
`server.Shutdown(ctx)` with a 30-second deadline and `srv.services.Close()` —
a nil-safe explicit list of the members that own resources, today only `Trash`,
whose `Close` stops the hourly purge (`internal/service/crud.go:23`); the
curation tag service (embedder) is closed explicitly first:

```go
func (s *CrudServices) Close() error {
	var errs []error
	if s.Trash != nil {
		errs = append(errs, s.Trash.Close())
	}
	return errors.Join(errs...)
}
```

A member that starts owning resources is added to the explicit list.

---

## 18. The CLI layer

There is no cobra/urfave: the CLI is hand-rolled and deliberately small.

A `Command` is a struct with a name, description, and handler
(`internal/ops/cli/commands.go:15`); commands are registered in a map per
command set (`"cli"` for `kushim`, `"server"` for `edub`) and dispatched by
first argument (`commands.go:109`). Errors bubble to `main`, which prints and
exits 1 (`cmd/kushim/main.go:158`). Subcommands (`kushim task list|status|retry`)
are plain `switch args[0]` dispatch (`internal/ops/cli/task.go:31`).

### The DI container

`container.Container` (`internal/ops/container/container.go`) is the CLI side of
the process: one lazily built dependency graph per invocation, so commands
share the same connection, clients and caches, and the hot-reload
`atomic.Pointer[config.Config]` lives here (§10). Task catalogs, enqueuers,
handler registries and pools are built at each command's own boundary, not
here.

### Flags: a tiny parser

`FlagParser` (`internal/ops/flags/flags.go:8`) walks `[]string`, tracks consumed
indices so positional args survive, and offers typed getters with range checks.
Usage looks like (`internal/ops/cli/search.go:16`):

```go
limit := 20
offset := 0
rebuild := false

if err := p.Int("--limit", &limit, 1, 100); err != nil {
	return err
}
if err := p.Int("--offset", &offset, 0, 1<<31); err != nil {
	return err
}
if err := p.Bool("--rebuild-index", &rebuild); err != nil {
	return err
}
args = p.Rest()
```

Unknown flags are rejected explicitly (`if rest := p.Rest(); len(rest) > 0 { ... }`).

### Hidden subprocess entry points

`internal-ocr`, `internal-mupdf-clean`, `internal-epub-convert`, `internal-normalize-pdf`,
`internal-thumbnail` and `internal-copy` are commands no human runs; they exist so the
process can re-execute itself for isolation (§12). `main` parses their arguments with a
raw `switch` loop before normal dispatch.

---

## 19. Logging

Logging is `log/slog` wrapped in a project logger (`internal/log/logger.go`).
No logrus/zap.

- **Custom level enum** mirrors syslog priorities (`LevelSilent` … `LevelDebug`,
  plus a `Fatal` at level 12 that also calls `os.Exit(1)`).
- **Two custom `slog.Handler` implementations**: a console handler that
  resolves the call site via `runtime.CallersFrames(record.PC)` and prints
  syslog-style lines (`<6>INFO  : 2006/01/02 15:04:05 file.go:42: message`),
  routing WARN+ to stderr and INFO- to stdout; and a file handler, mutex-guarded
  and without call sites.
- **Rotation** via lumberjack when `MaxSize > 0` (`SetLogFile`,
  logger.go:175).
- **Request IDs**: logging methods take a `reqID string`; a non-empty value
  is prepended to the message as `REQID=<id>`, while an empty string logs
  without the prefix. Callers pass the document id, or in HTTP paths the id
  stored by the middleware with `log.WithReqID` and read back with
  `log.ReqIDFrom`.
- **Test seams**: `NewDiscardLogger()` (slog's `DiscardHandler` at a level above
  Fatal) and `NewLoggerWithWriter(w)` are the standard test loggers.

Example call sites: `c.logger.Info(documentID, "starting consumption for file %s", ...)`,
`p.logger.Error("", "%s: %v", logPrefix, err)`.

---

## 20. Testing

All tests use the stdlib `testing` package — no testify, no gomock, no
testcontainers. The project rules:

**Helpers accept `testing.TB`.** Test helpers take `testing.TB` instead of
`*testing.T`, so `*testing.T` and `*testing.B` both satisfy them
(`internal/testutil/testutil.go:25`):

```go
func NewTestConfig(t testing.TB) (*config.Config, func()) {
	configDir, err := os.MkdirTemp("", "edub-kushim-test-*")
	if err != nil {
		t.Fatalf("create temp config dir: %v", err)
	}
	// ...
}
```

Helpers call `t.Helper()` so failure lines point at the caller. Table-driven
tests with subtests are the norm.

**Hand-rolled mocks** are structs implementing the real interfaces, often with
injectable function fields:

```go
// internal/tools/runner_test.go:17
type mockPdfOptimizer struct {
	optimizeFn func(ctx context.Context, docId, path string) (*string, error)
}

func (m *mockPdfOptimizer) Optimize(ctx context.Context, docId, path string) (*string, error) {
	if m.optimizeFn != nil {
		return m.optimizeFn(ctx, docId, path)
	}
	out := path + ".opt"
	return &out, nil
}
```

Shared test doubles live in `internal/testutil/` — including `MockEmbedder`, a
fake implementation of the real `matcher.Embedder` interface used by API
handler tests.

**HTTP handler tests** drive handler structs directly with `httptest.NewRequest`
+ `httptest.NewRecorder`, after wiring the param bag and request ID into the
request (`internal/api/handlers/handlers_test.go:132`).

**Isolated databases.** `database.NewTestDB(t)` (`internal/database/dbtest.go:16`)
skips the test when `TEST_DATABASE_URL` is unset, otherwise creates a per-package database
(`edub_test_<pkg_dir>`, named by walking `runtime.Caller`), seeds it from the
embedded schema, registers `t.Cleanup` to close and drop it (`DROP DATABASE ...
WITH (FORCE)`, so even live connections are killed). Tests in one package share
the database, and the suite runs without `t.Parallel()` on purpose.
`ResetTestDatabase` truncates tables in FK-safe order and re-seeds.

**Build-tagged tests.** Tests that need the C toolchain carry `//go:build cgo`
(`mupdf_wrapper_test.go`, `gosseract_test.go`, `hugot_test.go`) — they are
skipped by `make test` (which runs `CGO_ENABLED=0`).

The golden rule for new tests: stdlib only, table-driven where possible, mocks
by hand, `testutil` for shared fixtures.

---

## 21. Generics

Generics appear in exactly the places where they earn their keep — no
over-engineering:

### `runWithTimeout[T any]` — generic timeout wrapper

`internal/tools/runner.go:81`, used for every tool call regardless of return
type (instantiated with `*string`, `[]string`, `string`, `*AnalysisResult`, ...):

```go
func runWithTimeout[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	type result struct {
		val T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, e := fn()
		ch <- result{v, e}
	}()
	select {
	case <-ctx.Done():
		var zero T                      // zero-value idiom for any type T
		return zero, ctx.Err()
	case r := <-ch:
		return r.val, r.err
	}
}
```

### Generic result envelopes

`internal/types/result.go:3`:

```go
type CreateResult[T any] struct {
	Entity T
	Status CreateStatus
}
```

One type serves every resource instead of ten near-identical structs. Beyond
that, `atomic.Pointer[config.Config]` (§10) is the other flagship. There are no
custom type constraints (`constraints`/`~` are not imported) — the project
sticks to `any`.

---

## 22. Feature → file quick reference

| I want to see... | Go to |
|---|---|
| A goroutine + select loop | `internal/task/execute.go` (batch worker sets), `internal/ops/queue/queue.go` (daemon), `internal/task/heartbeat.go` |
| Channels (producer/consumer, fan-out) | `internal/documents/ocr/standalone.go`, `internal/documents/storage/orphaned.go` |
| `sync.Once` idempotent stop | `internal/ops/queue/queue.go` (`stopNotify`), `internal/task/heartbeat.go:15` |
| Non-blocking send | `internal/ops/dispatch/notify.go:59-63` |
| Non-blocking send | `internal/ops/dispatch/notify.go:59-63` |
| `sync.Once` idempotent stop | `internal/ops/queue/queue.go`/`wizard/server.go` (`stopNotify`), `internal/task/heartbeat.go:15` |
| `atomic.Pointer` hot reload | `internal/ops/container/container.go:29`, `internal/api/server.go:33`, `internal/config/watcher.go` |
| Timer drain/reset | `internal/ops/queue/queue.go:156-162` |
| Signals → cancellation | `internal/ops/consume/consume.go:35` (`watchSignals`), `cmd/edub/main.go:82` |
| `os/exec` + self-reexec | `internal/ops/queue/queue.go:59`, `internal/documents/ocr/gosseract.go:56` |
| Unix socket HTTP client/server | `internal/matcher/client.go:49`, `internal/ops/cli/hugot.go:102` |
| Interfaces + composite | `internal/documents/textextractor/adapter.go` |
| Interface extraction for tests | `internal/documents/consumption/consumer.go:40` |
| Optional interface discovery | `internal/task/registry.go:28` |
| Struct embedding | `internal/database/client.go`, `internal/matcher/embedding_store.go`, `internal/auth/claims.go` |
| Typed errors + `Unwrap` | `internal/errs/errs.go`, `internal/task/errors.go` |
| `errors.Is`/`errors.As` | `internal/api/handlers/tag.go:17`, `internal/task/execute.go:75` |
| Context values (typed keys) | `internal/auth/claims.go:30`, `internal/api/handlers/parambag.go:110`, `internal/api/server.go:357` |
| Transactions (defer rollback) | `internal/service/batch.go:400`, `internal/documents/consumption/consumer.go:292` |
| sqlc generated queries | `internal/database/document.sql.go`, `db.go`, `models.go` |
| Migrations/seeds via embed | `internal/database/schema.go` |
| Defaults-first config load | `internal/config/config.go:420` |
| Viper writes-only | `internal/config/setup.go:76` |
| Middleware chain | `internal/api/permission.go`, `internal/api/server.go:152` |
| Go 1.22 routing + `PathValue` | `internal/api/server.go:223`, handlers |
| `go:embed` assets | `internal/static/fs.go`, `internal/database/schema.go`, `internal/llm/registry.go`, `ocr/font_embed.go` |
| cgo preamble + `#cgo` flags | `internal/cgo/mupdf_wrapper.go`, `ocr/tesseract_link.go` |
| Stub twin (`!cgo`) | `internal/cgo/mupdf_nocgo.go` |
| `init()` factory swap | `internal/documents/ocr/adapter.go` + `gosseract.go:137` |
| CLI registry + flag parser | `internal/ops/cli/commands.go`, `internal/ops/flags/flags.go` |
| slog custom handlers | `internal/log/logger.go` |
| Table-driven tests | `internal/log/logger_test.go:13` |
| DB test harness | `internal/database/dbtest.go`, `internal/testutil/testutil.go` |
| Generics | `internal/tools/runner.go:135`, `internal/types/result.go` |

---

## 23. Idioms checklist and gotchas

### Do

- **Return `(value, error)` and wrap with `%w`.** Every `return nil, err` should
  add context: `fmt.Errorf("get tag: %w", err)`.
- **Translate at the boundary.** Services end with `errs.FromDB(err, op)`;
  handlers map kinds with `writeServiceError`.
- **Accept interfaces, return structs.** Declare the smallest interface you need
  (the tag-tools runner, the matching client) and add a `var _`
  compile-time assertion where it matters.
- **Pass `ctx` first** and select on `ctx.Done()` in every long-running
  goroutine.
- **Pointer receivers** for anything with mutable state or a mutex.
- **`defer` for cleanup** — rollback, ticker stop, file close.
- **`defer ticker.Stop()`** and the drain-before-`Reset` dance for `time.Timer`.
- **Guard shared state with `sync` primitives or channels** — never globals.
- **Regenerate after SQL edits**: `sqlc generate`; never hand-edit `*.sql.go`.
- **Format with `gofmt` and run `make check` before committing** — the gate is
  `go fix` + `go vet` + `revive -config revive.toml` over `./...`, and revive
  must reach zero findings (it must be on `PATH`). Build through the Makefile
  (`make build`), which sets `-tags "XLA,ORT"` and the CGo environment.

### Gotchas that bit people before

- **`sync.Mutex` doesn't move.** Copying a struct that contains one (e.g.
  returning it by value) silently breaks the lock. Use pointers.
- **`NullString` semantics**: `Valid: false` scans to `NULL`; a bare zero value
  does not write `NULL`. Check `Valid` before reading `.String`.
- **Map iteration order is random** — don't rely on it (the cache's `Entries()`
  deep-copy exists because of this).
- **`time.Timer` reset without drain** can fire immediately after `Reset`
  (`queue.go:156-162` shows the correct pattern).
- **Buffered channel capacity matters.** Capacity 1 in `runWithTimeout`
  prevents goroutine leaks; `errs` channel in `WalkStorageDir` has capacity 1 so
  the first error survives.
- **`errors.Is` vs `errors.As`**: `Is` compares against sentinels (or
  `Unwrap` chains), `As` extracts typed values (`*errs.Error`,
  `*pgconn.PgError`, `*exec.ExitError`).
- **Don't compare errors with `==`** unless you mean it — sentinels like
  `sql.ErrNoRows` are fine, wrapped errors are not.
- **`for range ch` blocks** until the channel is closed. The producer must
  `close(jobs)` or workers hang forever.
- **Build tags need a blank line** after the `//go:build` line.
- **`go:embed` paths are relative to the file** and can't use `..` or absolute
  paths; embed a directory and `fs.Sub` when needed.
- **The batch workers poll; it is not a job queue.** Concurrency is bounded by
  worker set size, work is claimed from the DB. Adding work to a channel would
  break the design.

---

*Last verified against the tree: 2026-08-03. If code and doc disagree, code wins.*
