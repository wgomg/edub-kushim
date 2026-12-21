# SvelteKit Frontend

## Structure

`web/` builds through `nvm use && npm ci && npm run build`; the output is copied into
`internal/static/build/` by `make web-build` for static embedding (`//go:embed`). `vite.config.js`
sets `output.hashCharacters: 'base36'` because SvelteKit names client chunks with a bare content
hash and Go's embed pattern skips names starting with `_` (the base64url default alphabet includes
`_` and `-`; base36 is alphanumeric only).

Every route below is a SvelteKit `+page.svelte` under `web/src/routes/`.

## Routes

| Route | Description |
| ----- | ----------- |
| `/` | Dashboard: attention strip, live operations (active tasks, task status, recent batches), library overview, services, storage trend and library insights, with manual refresh and 10-second auto-refresh. |
| `/documents` | Document list: structured search bar, filters, saved searches, sort and pagination, batch actions; mutations hidden for viewer. |
| `/documents/[id]` | Document detail: self-hosted PDF viewer plus editable metadata (title, type, language, tags, people). |
| `/settings` | Settings hub: health summary, pipeline map, destination rows, staged-changes tray and command palette, behind the admin guard. |
| `/tags` | Tag workspace: vocabulary, new tags, coverage, overlap and deleted tabs, deep-linkable by hash. |
| `/people` | People and person-type management with search, document counts and CRUD. |
| `/document-types` | Document type CRUD with document counts and conflict handling. |
| `/tasks` | Batch and task monitoring with per-batch actions (retry, resume, cancel); `?status=` switches to the task table. |
| `/documents/orphaned` | Orphaned and errored file management: scan, delete, restore, move to inbox; editor-only. |
| `/trash` | Soft-deleted documents: restore, permanent delete and purge; editor-only. |
| `/profile` | Self-service profile and API key management (generate, rotate, revoke). |
| `/logs` | Log viewer with per-daemon tabs, line-count control, auto-refresh and expandable lines. |
| `/docs` | API reference rendered by Scalar from the server's OpenAPI spec; any authenticated user. |

## Key files

- **`src/lib/api.js`** — the API client. `request()` returns data or null and handles 401 by
  clearing the session and redirecting to `/login`; `requestRaw()` returns `{ok, status, data}`;
  `requestText()` returns the raw response body (used by the API docs page).
  Every `api.*` group (auth, config, documents, tags, tasks, autocomplete, logs) lives here.
- **`src/lib/stores/authStore.svelte.js`** — the single source of auth state: token and user in
  `localStorage`, the `authResolved` gate that keeps permission checks from flashing on a hard
  refresh, and the role helpers used by the page guards.
- **`src/lib/stores/settingsStore.svelte.js`** — settings state: loads and snapshots the admin
  config, exposes the flattened diff (token values redacted), stages catalog operations, and runs
  apply/discard including the deferred migration watch.
- **`src/lib/list/listQuery.svelte.js`** — the list-state module. `createListQuery` turns a
  route codec into a list controller (fetching, request ordering, clamping, selection, paging
  resets); `writeRouteParams` is the only writer of list search params. `effectiveUrl()` reads
  `page.shallow?.url ?? page.url` because a shallow `goto` updates the address bar without
  touching `page.url`. `queryDraft.svelte.js` holds the debounced free-text input used by the
  list pages.
- **`src/routes/*/query.js`**, **`src/lib/components/settings/usersQuery.js`**,
  **`src/lib/components/tags/provisionalQuery.js`** — one codec per list slice: `parse`,
  `serialize` and `defaults` for the route's URL parameters. The documents codec also builds
  the search request body, normalizes saved-search payloads and reads the legacy `q` DSL.
- **`src/lib/stores/confirmStore.svelte.js`**, **`src/lib/stores/toastStore.svelte.js`** —
  imperative promise-based confirm dialogs (one pending at a time) and the global toast stack.
- **`src/lib/components/ListTable.svelte`**, **`src/lib/components/ListGrid.svelte`** —
  presentational list views: snippet cells, sort/paging events, selection and loading/empty
  states. **`Icon.svelte`** renders the app's stroke-icon catalogue by name.
- **`src/lib/components/Suggest.svelte`** — the shared paged suggestion combobox behind every
  tag/people autocomplete (search bar, filter panel, document tag/people pickers, batch tag
  picker, fold dialog): debounced search, offset-append load-more footer, stale-response
  invalidation, keyboard navigation and the listbox ARIA wiring.
- **`src/lib/components/SearchBar.svelte`**, **`src/lib/components/FilterPanel.svelte`** —
  controlled search input with chips, autocomplete and keyboard navigation; collapsible panel
  over every filter field. Both emit partial filter patches to their route.
- **`src/lib/components/PdfViewer.svelte`**, **`src/lib/components/PdfPage.svelte`** — self-hosted
  pdf.js viewer: continuous scroll with lazy dual-IntersectionObserver rendering, zoom, page jump
  and find-in-PDF, on a per-page canvas plus selectable text layer.
- **`src/lib/components/StoragePanel.svelte`**, **`StorageTrendChart.svelte`**,
  **`BatchOverviewPanel.svelte`**, **`ActiveTasksStrip.svelte`**, **`TaskStatusPanel.svelte`**,
  **`AttentionPanel.svelte`**, **`LibraryStatsPanel.svelte`**, **`RecentDocumentsPanel.svelte`**,
  **`ServicesPanel.svelte`**, **`DocumentAnalyticsPanel.svelte`** — the dashboard panels;
  **`CollapseToggle.svelte`** is shared by the two collapsible sections.
- **`src/lib/components/Modal.svelte`**, **`ConfirmDialog.svelte`**, **`Toast.svelte`**,
  **`UploadModal.svelte`**, **`SlideOver.svelte`**, **`MenuPopover.svelte`**,
  **`Icon.svelte`** — shared UI primitives.
- **`src/lib/components/settings/`** — the settings section components plus `ChangesTray.svelte`
  and `SettingsPalette.svelte` (the `/`/`Ctrl+K` command palette).
- **`src/lib/components/tags/`** — the tag review surfaces: `ProvisionalReview.svelte` with its
  filter bar in `ProvisionalFilters.svelte` (search, review-state menu with facet counts, rubric
  menu, chips, quick views), `TagReviewHelp.svelte` (the in-app guide the queue's Help button
  opens), `TagDefinitionPanel.svelte` (the definition panel a queue tag name or a Coverage proposal
  opens, fed by `termLookup.js`), `TagDocumentsPanel.svelte` (the paged list of a tag's documents the queue's
  document-count control opens, backed by the structured search endpoint), `FoldTagModal.svelte`
  and `SplitTagModal.svelte` (the shared fold and split dialogs both the queue and the
  Vocabulary table open), `CoverageReview.svelte`, `DeletedTags.svelte`, `SiblingReview.svelte`
  and `TagReconcileStrip.svelte`.
- **`src/lib/components/TagReconcileReport.svelte`** — the full reconciliation report rendered on
  `tagreconcile` task pages.
- **`src/lib/pdf/`** — the pdf.js loader singleton, the worker wrapper with its polyfills, and the
  shared `Promise.withResolvers` shim. The viewer's WASM decoders, CMaps, standard fonts and ICC
  profiles are served from `static/pdfjs/`, a gitignored copy of the `pdfjs-dist` package
  directories regenerated by `npm run sync:pdfjs` on install and build.
- **`src/lib/utils/`** — `html.js` (size/number/duration/date/relative formatting),
  `searchSyntax.js` (size and date filter syntax), `statusChip.js` (status to chip classes),
  `tagReconcile.js` (report phrase maps and totals) and `termLookup.js` (definition lookup
  across Wikipedia, Wiktionary and the Free Dictionary API with its session cache).

Tests live beside their sources as `*.test.js`; the web test tiers are documented in
[tests.md](tests.md).

## Build System

```bash
make web-build      # build the SPA and copy it to internal/static/build
make wizard-build   # build the setup wizard and copy it to internal/api/wizard/static
make stage-web      # copy existing web/build and web-wizard/build into the embed dirs
make check-web      # format then lint both SPAs (npm run format && npm run lint)
```

Both SPAs build under the Node version pinned in `.nvmrc`, and the make targets source nvm; run
`nvm use && node -v` first for any manual npm command. The C dependency chain, build tags,
containerized builds and the release workflow are documented in `AGENTS.md`.

# Setup Wizard (`web-wizard/`)

A standalone SvelteKit SPA for initial configuration, embedded into the `kushim` binary at
`internal/api/wizard/static/`. `kushim setup` launches it by default; `--cli` selects terminal
mode.

## Routes

| Route | Description |
| ----- | ----------- |
| `/` | Six-step flow: config directory, consumer settings, enricher settings, progress, admin user, done. |

The layout uses the same design system as the main UI (clay/gold/lapis/parchment palette) via
Tailwind CSS.

## API client

**`src/lib/api.js`** — the `configApi` helpers over `/wizard/bootstrap` (public),
`/wizard/config` (admin) and `/wizard/admin-user`.

## Build

```bash
make wizard-build   # npm ci && npm run build, copied to internal/api/wizard/static
```

## See Also

- [API](api.md) — generated REST API reference (OpenAPI)
- [Project Tree](project-tree.md) — where the frontend files live
