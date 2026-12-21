# edub-kushim — Web UI Guide

The web UI is the SvelteKit single-page app `edub` serves at its root (`http://localhost:3000`
by default). This guide walks the screens the way a user meets them; the equivalent REST
workflows are in [api.md](api.md), and configuration keys are explained in
[configuration.md](configuration.md).

Screenshots are illustrative, taken from a running instance; the UI itself is authoritative.

## Access and roles

**Sign-in.** With authentication enabled, every page except the login screen redirects to
`/login`, a username/password form. A successful sign-in stores the session in the browser;
an expired or invalid one clears it and returns you to the login screen. Sessions last 24
hours (the `edub_token` cookie), after which you sign in again. With
`server.auth_enabled: false` there is no login screen at all and every visitor acts as an
administrator.

![The sign-in screen: a centered card with username and password fields](images/login.png)

**Roles.** Three roles gate what is visible — the full permission matrix lives in the
generated API reference's [Authentication intro](../api.md#authentication); in the UI it
appears as three rules:

| Role | What the UI shows |
|---|---|
| `viewer` | Everything read-only. Mutation controls are hidden, and the Trash and Orphaned pages show *"You do not have permission to view this page."* |
| `editor` | All mutations: uploads, document edits, batch actions, trash restore/purge, orphaned-file handling, tag/people/type moderation, saved-search management |
| `admin` | Everything, plus the **Logs** and **Settings** nav items (both denied page-level for lower roles) and user management under Settings → Access |

Passwords are set at user creation (Settings → Access, or `kushim user create`) with a
12-character minimum including uppercase, lowercase, digit and special character.

## Navigation

The left sidebar lists, in order, with their role condition:

| Item | Route | Visible to |
|---|---|---|
| Dashboard | `/` | everyone |
| Documents | `/documents` | everyone |
| Orphaned & Errored | `/documents/orphaned` | editor+ |
| Duplicates | `/documents/duplicates` | editor+ |
| Trash | `/trash` | editor+ |
| Tasks | `/tasks` | everyone |
| Tags | `/tags` | everyone |
| People | `/people` | everyone |
| Document Types | `/document-types` | everyone |
| API Docs | `/docs` | everyone |
| Logs | `/logs` | admin |
| Settings | `/settings` | admin |
| Profile | `/profile` | signed-in users (only when auth is enabled) |

The top bar carries the signed-in username with **Profile** and **Logout**, and — for editors —
an **Upload** button that opens the upload dialog from any page. When required external tools
are missing, an amber banner (*"N required tool(s) not installed — document consumption is
paused"*) appears under the top bar and links to Settings → Processing.

## Pages

### Dashboard

The landing page, available to everyone, with a last-updated timestamp, a manual **Refresh** button
and an **Auto-refresh · 10s** toggle. Auto-refresh fetches immediately when enabled and pauses while
the tab is hidden. While the first load is in progress the panels show skeletons; a failed load shows
an error panel with **Try again**, and a failed background refresh keeps the last loaded data.

- **Needs attention** — a strip of non-zero items grouped into Pipeline (missing tools, orphaned
  batches, failed tasks in the last seven days, matcher offline), Review queues (duplicate pairs,
  provisional tags, orphaned and errored files, trash) and Metadata gaps (missing language, missing
  type, untagged). Each item links to its filtered view; editor- and admin-only destinations appear
  as locked rows for lower roles, and the editor-only counts are zeroed server-side for viewers. The
  strip becomes an "All clear" banner when nothing needs attention.
- **Live operations** — Active tasks (processing first, with a compact empty state), Task status
  (the waiting/pending/processing counts link to filtered task views, followed by the seven-day
  success rate and average duration; an empty window shows `—`), and Recent batches (five rows by
  default with a "Show all" toggle, each with its batch status, a task-breakdown bar that includes
  waiting tasks, and its owner state).
- **Library at a glance** — documents, inbox files, originals and processed sizes with the savings
  delta, average size, pages and words.
- **Recent documents** — the eight newest documents as a list with type, size and relative date.
- **Services** — matcher reachability (admins only) and whether document consumption is active or
  paused by missing tools.
- **Storage** — collapsible; original-type breakdown plus a trend with 30d/90d/365d ranges, a
  cumulative/daily toggle, hover details and a data table.
- **Library insights** — collapsible; the top five tags, languages and document types, each with a
  "Show all" toggle and links to filtered documents.

Every batch, task and document shown links to its detail or filtered view.

### Documents

The library view: a structured search bar, a collapsible filter panel, saved searches, sort
and pagination over a table or a grid of lazily-loaded thumbnails.

![The documents screen: search bar, views and the document table](images/documents.png)

**Search syntax** — the search bar accepts `field:value` tokens alongside free text:

| Token | Meaning |
|---|---|
| `tag:finance` | Carries that tag (repeat for AND) |
| `type:invoice` | Document type |
| `lang:eng` | Language |
| `person:"John Doe"` | Person, any relationship type |
| `author:John` | Person with that relationship type (any configured person type works as a field) |
| `created:2026-01-01..2026-03-31` | Date range (`..`); same for `modified:` |
| `size:>=1MB` | Size bound — `>`, `>=`, `<`, `<=` or plain value, units `b`/`kb`/`mb`/`gb` |
| `missing:lang` | Also `missing:type`, `missing:tags` (untagged) |

Quote values containing spaces (`tag:"annual report"`). The query is mirrored into the URL,
so a filtered view can be bookmarked and shared.

**Filter panel** — the same fields as point-and-click controls: Tags (searchable), People
(type + name), Document type, Language, Date Created / Date Modified (from/to), File size
(min/max, e.g. `1MB`), and the Missing Language / Missing Type / Untagged checkboxes.

![The open filter panel above the document table](images/documents-filters.png)

**Saved searches** — *Save* stores the current query and filters under a name; the list
applies or (for editors) deletes entries.

**Batch actions** — select rows with the checkboxes, then for everyone: *Download selected*
(zip). Editors additionally get batch *Delete* (moves to trash), a tag picker (add/replace
across the selection) and a document-type picker.

Editors mutate inline elsewhere too; viewers simply never see those controls. Opening a row
leads to the document detail page.

### Document detail

Two panes: the document itself and its metadata.

![A document detail page: PDF viewer and metadata panes](images/document-detail.png)

- **Viewer** — a self-hosted pdf.js viewer: continuous scrolling with lazy rendering, zoom,
  page jump, and find-in-document, over a per-page canvas with a selectable text layer.
- **Metadata** (editors) — title, document type and language, plus tag chips (add/remove with
  autocomplete) and people entries with their relationship types. Everyone sees the same
  panel read-only; *Download* is always available, *Delete* (soft — moves to trash) is not.

### Orphaned files

`/documents/orphaned` — editor-only — manages files found in the storage tree without a
document row, in two tabs (`?tab=orphaned` / `?tab=errored`):

- **Scan** runs detection and quarantine (the count comes back in a toast).
- Per file: **Restore** (creates a consume task that re-ingests it), **Move to inbox**,
  **Delete**; plus **Delete all** behind a confirmation for the pending list.
- The *Errored* tab lists files whose processing failed (quarantine), with their reason.

The same seven actions exist on the CLI — see
[`kushim storage orphans`](cli.md#kushim-storage-orphans-action).

### Duplicates

`/documents/duplicates` — editor-only — reviews document pairs whose extracted text looks alike. No
document is removed without an explicit keep decision.

- **Pair cards** — each pair shows a content-similarity percentage, *Identical file* / *Identical text*
  badges when checksums or extracted text match, and supporting title and author signals. Each of the two
  document panels carries a thumbnail when available, type, page count, size, added date and a link to the
  document detail page.
- **Related copies** — pairs sharing documents appear under one heading with the group's document and pair
  counts, computed over the whole filtered queue; a group spanning pages keeps those counts on every page.
- **Filters** — title substring, a content-similarity minimum starting at the configured threshold, and an
  *Exact Matches Only* chip. Filters, page and page size are mirrored into the URL, so a review view can be
  bookmarked and shared.
- **Decisions** — *Keep This Copy* confirms which document survives and names the copy moved to Trash
  (restorable from the Trash page); *Not a Duplicate* keeps both and hides the pair until either document's
  text changes. A help slide-over explains the scores and badges.
- **Scan strip** — the last completed scan and the configured review threshold, plus *Run Scan* to queue a
  full-corpus pass; while a sweep is queued or running the strip links to its task on the Tasks page.

The scan schedule and threshold are configured under
[Settings → Duplicates](configuration.md#duplicates); the REST contract is in the
[generated API reference](../api.md).

### Trash

Editor-only. Lists soft-deleted documents (newest deletions first) with **Restore** per row
and a **Purge** action that permanently deletes everything older than
`storage.trash.retention_days` (default 30 days; the same purge runs hourly in the
background). A purged document is gone for good; a restored one returns to the library with
its files. Trashed documents are excluded from search, counts and duplicate detection.

### Tasks

Monitoring for batches and their tasks.

- **Batch table** — status, origin badge, per-status task counts, lease owner. Editors get
  per-row actions: **Retry** (failed batches in a resumable status), **Resume**, and
  **Cancel** (confirmation required). Resumable statuses are the ones the API accepts:
  `failed`, `completed`, `cancelled`, `paused`.
- **Task table** — reached by filtering with `?status=<batch-status>` or `?batch=<id>`;
  columns are type, payload, status, created/started/completed. Clicking a task opens
  `/tasks/{id}`, its detail page with the error text when it failed.
- `?task_status=<task-status>` narrows the list, and the choice is kept in the URL.

A `paused` batch means an LLM credit/balance error — fix billing, then resume
([api.md](api.md#ingest-and-monitor)).

![The tasks screen: batches with origins, counts and owner state](images/tasks.png)

### Tags

The vocabulary workspace with six tabs, deep-linkable by hash (`/tags#provisional`):

![The tags workspace on the Vocabulary tab](images/tags.png)

| Tab | Contents |
|---|---|
| **Vocabulary** | All tags with counts, creation date and standing; editors can create, rename, fold, split and demote from here and remove or promote a tag's alias chips; an amber pill marks a standing an editor granted when the current criteria disagree; `?q=` matches names and aliases |
| **New tags** (provisional) | The review queue: rubric verdicts, identity/composition holds, promote, reject, accept a deferral, restore a rule-driven demotion, fold a tag into any other live value, split any tag into components, and the contextual hold actions; filters by name, rubric criteria and review state, with quick views and live per-state counts in the state menu |
| **Deleted** | The blocklist of rejected names, restorable |
| **Split rules** | Every recorded manual split — the name with the components future emissions apply in its place; editors can revert a rule, which leaves components and the documents already on them untouched |
| **Coverage** | Open coverage flags from the audit pass, one collapsible card per flagged document showing its current tags and proposed flags; titles link to the documents, tag names open the definition panel, and editors can apply or dismiss individual flags or all gray flags at once, or register a missing name |
| **Overlap** (siblings) | Near-containment pairs from the latest measurement; `gray` marks the review band |

The Split rules and Overlap tabs each carry a name filter above its table: typing narrows
the rows to tag names containing the text, case-insensitively, and clearing the field restores the
full list. Coverage has the same name filter above its cards, plus class (`gray`, `missing`) and
source (`trigger`, `lexical`) chips; its **Help** button explains the classes, sources and bulk actions.

Moderation actions require the editor role; the queue and reports are readable by viewers.
What the badges mean, what each action does, and how tags move between provisional and promoted
standing are explained in [tags.md](tags.md); the queue's **Help** button opens the same reference
in-app. Review decisions are described in the [tag review workflow](api.md#tag-review).

Clicking a tag name (magnifier icon in the queue, proposed name in Coverage) opens a definition panel
drawn from Wikipedia, Wiktionary and the Free Dictionary, so an unfamiliar compound can be judged
without leaving the review surface. Lookups run only on click; when no source has an entry, the panel
says so.

Clicking a queue entry's document count (document icon) opens a panel listing the documents that
carry the tag — each row shows the document's title and its current tags and links to the document's
detail page. The list loads in pages of one hundred.

![The New tags tab: the provisional review queue with rubric verdicts](images/tags-provisional.png)

### People and Document Types

Two administration tables. **People** lists persons with document counts and a search box;
**Person Types** manages the relationship types (`author`, `sender`, …) with descriptions.
**Document Types** lists types with document counts. Editors get create/edit/delete on both;
deleting a type that documents still use is refused with a conflict the dialog surfaces.

### Logs

Admin-only. Four tabs — **Kushim**, **Edub**, **Hugot**, **Queue** — one per process log
file, with a line-count control (default 500), an auto-refresh toggle, and expandable lines
for the full message. The selected tab and line count live in the URL (`?tab=&lines=`). If
logs are empty, the corresponding daemon has not run yet on this installation.

![The logs screen with the Edub tab selected, showing request log lines](images/logs.png)

### Profile

The signed-in user's own page: account details and **API key** management — *Generate*, then
*Rotate* or *Revoke*, each behind a confirmation dialog. The raw key is displayed once after
generation or rotation; only its prefix is ever shown again. Use it as the
`Authorization: Bearer` header from scripts ([api.md](api.md#use-a-personal-api-key)).

### API Docs

`/docs` renders the server's own OpenAPI specification with Scalar — the live, always-current
endpoint reference. Any authenticated user can open it; the prose reference is
[docs/api.md](../api.md).

## Settings

Admin-only (`/settings`; non-admins get the permission message). Configuration is organized
as a **hub** plus one focused page per area:

| Page | Path | Covers |
|---|---|---|
| Intake | `/settings/intake` | uploads & server, watched inbox, accepted file types, office converter |
| Processing | `/settings/processing` | OCR, text extraction, PDF optimizer, thumbnails, throughput & recovery |
| Enrichment | `/settings/enrichment` | content analyzer, tag matcher, knowledge base, adjudicator, lexical gate, quality, reconciliation, measurement, workers |
| AI providers & models | `/settings/models` | the provider/model catalog (master–detail editor with form autofill) |
| Storage | `/settings/storage` | directories, trash retention, database connection |
| Duplicates | `/settings/duplicates` | duplicate-scan schedule and review threshold |
| Safety | `/settings/safety` | backups (per-mode schedules), mirror |
| Access | `/settings/access` | sign-in toggle, user management |
| System | `/settings/system` | logging and rotation |

Legacy links still land correctly: old section hashes (`#intake` … `#system`) and
`?tab=Users` redirect to their page.

![The AI providers & models page: provider list and model table](images/settings-models.png)

### The hub

`/settings` opens with a health summary, the toolchain overview (every external tool the
pipeline calls, with availability badges, install hints, and an *N of M* counter), and the
pipeline map — *How a Document Moves*: Intake → Processing → Enrichment → Storage → Duplicates, each with
a status and click-through. Destination rows are grouped into **The pipeline**, **Catalog**
(providers · models) and **Operations** (safety and system), and each area shows a pending
badge while it has staged changes.

![The settings hub: counters, pipeline map and destination rows](images/settings-hub.png)

### The settings header

Every settings page shares a pinned header: a breadcrumb back to the hub, the
**Essentials/Advanced** toggle (persisted per browser — Advanced reveals expert controls
such as request tuning, the prompt template, the tessdata directory, polling windows,
thumbnail backfill and the database container name), the staged-changes pill, and the
command palette (`/` or `Ctrl+K`) for jumping between pages and settings. `Esc` closes the
palette.

![The command palette open over the settings hub](images/command-palette.png)

### Staged apply: review tray → Apply Changes

Nothing reaches the server while you edit — every change is staged locally first:

1. **Stage** — edits (and catalog add/edit/remove operations) accumulate; the header pill
   and the hub's per-area badges show the pending count.
2. **Review** opens the changes tray: changes grouped by page with previous and new values.
   Secret keys (`*.token`) are never shown in clear — only that their value changed.
   Individual configuration entries can be discarded one by one; catalog operations are
   listed in replay order.
3. **Apply Changes** saves the configuration first, then replays the catalog operations in
   order. A catalog operation that fails keeps its entry staged with the server's reason
   (*"Some catalog changes could not be applied: … They remain staged."*); the rest still
   applies.
4. **Discard All** (confirmation dialog) restores the last saved configuration and reloads
   the catalog from the server.

![The review tray showing a staged Processing change](images/settings-review-tray.png)

Database-connection and storage-directory changes are deferred instead of written directly:
the save queues a migration task, a toast reports *"Migration queued — settings apply once it
completes"*, and the page polls the config status until it settles — *'Migration applied.'*
on success, or *"Migration failed: … — settings kept their previous values."* with the
previous values restored. Leaving the site with staged changes triggers the browser's
unsaved-changes warning.

Applying also starts direct config updates for any missing tessdata, Hugot model or
knowledge base artifact files, with a spinner and pending-work counter, and (for API
clients) the same flow lives at [`PUT /wizard/config`](api.md#settings-apply).

### Tool-status warnings

Beneath each engine selector, an inline warning appears when the selected external tool is
missing from `PATH`. With the `ocrmypdf` engine, advisory blocks list the system tesseract
language packs for the configured languages and the status of the companion tools
(`tesseract`, `unpaper` required; `pngquant` optional) with install hints. The top-of-app
amber banner is the same signal at global scope.

### Field highlights per page

- **Intake** — uploads & server (host, port, size/count limits, max concurrent batches),
  watched inbox (polling toggle, interval, active windows), accepted file types (PDF always
  on), office converter (DOCX/ODT toggle, binary, timeout).
- **Processing** — OCR (engine with availability badge, timeout, language chips, tessdata
  directory, workers), text extraction, PDF optimizer (engine, fallback, timeout), thumbnails
  (enabled, engine, DPI, max width, quality, timeout, workers, backfill interval/time),
  throughput & recovery (consumer workers, max files per batch, auto-resume, max retries,
  stale task).
- **Enrichment** — content analyzer (enabled, timeout, max retries, min/max tags,
  adapter → provider → model cascading selectors, token with show/hide, temperature,
  pause-on-credit-error, request delay, prompt template, doc-type refinement, fallback
  LLMs with reorder), text reducer, tag matcher (timeout, reduce target words, chunk size,
  model, backend), tag adjudicator and tag lexical gate (timeout and max retries each;
  each inherits the adjudicator's model, then the analyzer's) and tag quality (timeout and
  max retries; can inherit the analyzer's model), knowledge base (ConceptNet opt-in
  toggle with the active-source list), the tag reconciliation schedule and measurement
  retention, enrichment workers. An at-a-glance strip links to the catalog page.
- **Models** — master–detail: filterable provider pane (`?provider=` deep-link), model table
  with capability chips and a *Used by* column; add/edit/remove side panels stage catalog
  operations (they apply with **Apply Changes**, not immediately). The provider and model
  forms carry an **Autofill** button: it proposes the endpoint, adapter, token limits,
  capability flags and the vendor reasoning request shape from models.dev and, when you give
  it an optional API token for the call (never saved), from the provider's own model list;
  whatever it cannot find stays yours to fill in. The model form offers the endpoint's model
  ids as suggestions and exposes the reasoning request fields under *Capabilities*.
  *Restore Default Catalogs* sits in a danger section and replaces both catalog files after a
  confirmation.
- **Storage** — directories (consumption, storage, migration mode with a warning for `move`),
  trash retention, database connection (host/port/user/name/ssl mode, runtime with
  container name).
- **Safety** — backup schedules per mode (interval, preferred time, keep count, optional
  path), mirror (destination local or `[user@]host:path`, interval, rsync warning).
- **Access** — sign-in toggle; the users table with create/edit/delete (password policy
  enforced) and pagination.
- **System** — log level, rotation (max size, backups, age, compression).

## Setup wizard

Before the main UI exists, `kushim setup` serves a standalone wizard at
`http://0.0.0.0:8420` (or the terminal with `--cli`). Its six steps: config directory →
consumer settings (OCR engine, languages, workers, file types, converter) → enricher settings
(provider/model, matcher, reducer; this step claims the database and applies the schema) →
asset downloads (tessdata, Hugot model, knowledge base sources, with progress) → optional
admin user → done, ready to start `edub`. The same bootstrap API backs it; see
[api.md](api.md#settings-apply).

## Related documents

- [api.md](api.md) — the same workflows over REST
- [cli.md](cli.md) — terminal equivalents (`kushim batch`, `kushim storage orphans`, logs)
- [configuration.md](configuration.md) — every key the settings pages edit
- [docs/frontend.md](../frontend.md) — route and key-file map for developers
