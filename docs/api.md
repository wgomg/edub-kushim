# edub API

This reference is generated: the specification is derived from the Go source by `make api-spec`,
and this file is rendered from the specification by `make api-docs`. Do not edit either one by
hand; change the code and regenerate.

- API version: `4.11.0`
- Specification: [`internal/api/spec/openapi.yaml`](../internal/api/spec/openapi.yaml)

REST API of the edub document server: library browsing, search, tags, people, document types, trash, ingestion, task and batch monitoring, users, logs and the settings surface the web UI drives.

## Overview

Base URL: `http://localhost:3000` (Local edub server (default port; server.port in the config)). Every endpoint below is relative to it; the port comes from `server.port` in the config.

### Authentication

Every endpoint authenticates through the `Authorization` header, either with a session JWT minted by
`POST /api/v1/auth/login` or with a personal API key (`ek_` prefix) managed through the `/api/v1/me/api-key`
endpoints. Browser sessions also authenticate through the `edub_token` HttpOnly cookie, which the web UI
sets on login and clears on logout. `GET /health`, `POST /api/v1/auth/login`, `POST /api/v1/auth/logout`
and `GET /wizard/bootstrap` are public; everything else needs a credential. With `auth_enabled: false`
every request passes as an administrator.

Roles gate the operations:

- `viewer` — read-only access: documents, search, tags, people, document types, tasks, batches,
  the dashboard, the trash listing, the provisional tag queue and reconciliation report, audit flags
  and the sibling worklist.
- `editor` — everything a viewer sees, plus the mutations: document edits and deletion, tag, people
  and document-type changes, uploads and ingestion, trash restore and purge, orphaned and errored file
  handling, batch resume and cancel, re-enrichment, tag promotion and audit decisions.
- `admin` — everything an editor does, plus user management, API keys, LLM catalogs, logs and the
  settings surface (`/wizard/*`).

### Errors

Failure responses carry a JSON object with a single `error` field:

```json
{"error": "document not found"}
```

Some handlers answer through Go's `http.Error`, which writes the message as `text/plain`. The status
codes of each endpoint are listed below; `404` means the addressed row does not exist, `409` a
conflict with the current state, `503` an unavailable dependency (the tag matcher, a task handler).

### Pagination

Listing endpoints take `limit` and `offset`; each endpoint's parameter table states its defaults.
The `q` parameter, where present, matches anywhere in the name it filters.

### Array query parameters

Array-typed query parameters accept both encodings: repeated keys
(`?criteria=atomic:fail&criteria=defer:pass`, the OpenAPI form default) and one comma-separated
value (`?criteria=atomic:fail,defer:pass`); both yield the same entries, in order. The provisional
queue's `criteria` entries are `key:state` pairs — `pass`, `fail` or `absent` for the boolean keys
and a `person_class` value or `absent` for `person_class` — and its `state` parameter takes the
review states listed in the response's `state_values`. Unknown entries answer `400`.

## Endpoints

### Documents

#### `GET /api/v1/documents`

ListDocuments serves the paged document listing.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `limit` | query | integer | no | `50` |
| `offset` | query | integer | no | `0` |
| `sort_by` | query | string | no | `created_at` |
| `sort_order` | query | string | no | `desc` |

| Status | Body |
|---|---|
| 200 | array of [DocumentResponse](#documentresponse) |
| 500 | string |

#### `POST /api/v1/documents/batch-delete`

BatchDeleteDocuments soft-deletes many documents at once, reporting per-document failures.

Request body (required) (`application/json`): [BatchDeleteRequest](#batchdeleterequest)

| Status | Body |
|---|---|
| 400 | object |
| default | [BatchDeleteResult](#batchdeleteresult) |

#### `POST /api/v1/documents/batch-tags`

BatchAssignTags adds or removes tags over many documents, reporting per-document failures.

Request body (required) (`application/json`): [BatchTagRequest](#batchtagrequest)

| Status | Body |
|---|---|
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |
| default | [BatchTagResult](#batchtagresult) |

#### `POST /api/v1/documents/batch-type`

BatchSetDocumentType sets one document type over many documents.

Request body (required) (`application/json`): [BatchDocumentTypeRequest](#batchdocumenttyperequest)

| Status | Body |
|---|---|
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |
| default | [BatchDocumentTypeResult](#batchdocumenttyperesult) |

#### `POST /api/v1/documents/download`

DownloadDocuments streams one document's file or a zip of several.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `Content-Type` | header | string | no | — |
| `document_ids` | query | string | no | — |

Request body (required) (`application/json`): [DocumentDownloadRequest](#documentdownloadrequest)

| Status | Body |
|---|---|
| 200 | string (binary) |
| 400 | object |
| 404 | string |
| 500 | object |

#### `GET /api/v1/documents/search`

SearchDocuments serves the free-text full-text search.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `q` | query | string | no | "" |
| `limit` | query | integer | no | `50` |
| `offset` | query | integer | no | `0` |

| Status | Body |
|---|---|
| 200 | array of [FTSDocumentResponse](#ftsdocumentresponse) |
| 400 | string |
| 500 | string |

#### `POST /api/v1/documents/search`

SearchDocumentsStructured serves the filter search with total count.

Request body (required) (`application/json`): [Filter](#filter)

| Status | Body |
|---|---|
| 200 | [SearchResponse](#searchresponse) |
| 400 | string |
| 500 | string |

#### `GET /api/v1/documents/{id}`

GetDocument serves one document's full view.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | [DocumentResponse](#documentresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `PUT /api/v1/documents/{id}`

UpdateDocument updates a document's title, type, language and optional corrected text.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

Request body (required) (`application/json`): [DocumentUpdateRequest](#documentupdaterequest)

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `DELETE /api/v1/documents/{id}`

DeleteDocument soft-deletes one document into the trash.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `GET /api/v1/documents/{id}/file`

GetDocumentFile streams the stored file with its content type.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |
| `download` | query | string | no | — |

| Status | Body |
|---|---|
| 200 | string (binary) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/documents/{id}/people`

AddDocumentPeople attaches one person to a document with a role.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

Request body (required) (`application/json`): [AddDocumentPeopleRequest](#adddocumentpeoplerequest)

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `DELETE /api/v1/documents/{id}/people`

RemoveDocumentPeople detaches one person role from a document.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

Request body (required) (`application/json`): [RemoveDocumentPeopleRequest](#removedocumentpeoplerequest)

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/documents/{id}/reenrich`

ReEnrich enqueues one document's re-enrichment.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 202 | object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/documents/{id}/tags`

AddDocumentTag attaches one tag to a document.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

Request body (required) (`application/json`): [AddDocumentTagRequest](#adddocumenttagrequest)

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `DELETE /api/v1/documents/{id}/tags`

RemoveDocumentTag detaches one tag from a document.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

Request body (required) (`application/json`): [RemoveDocumentTagRequest](#removedocumenttagrequest)

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `GET /api/v1/documents/{id}/thumbnail`

GetDocumentThumbnail serves the document's thumbnail, 404 when there is none.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | string (binary) |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `POST /api/v1/documents/{id}/thumbnail`

RegenerateThumbnail enqueues one document's thumbnail generation, overwriting any existing file when the task runs.

It answers 202 with the new batch, 404 for an unknown document and 409 when a live task already holds the document's thumbnail dedup key.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 202 | object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `GET /api/v1/filter-languages`

FilterLanguages serves the distinct stored languages.

| Status | Body |
|---|---|
| 200 | array of string |
| 500 | string |

#### `GET /api/v1/supported-mime-types`

SupportedMimeTypes serves the formats the pipeline ingests.

| Status | Body |
|---|---|
| 200 | array of [MimeInfo](#mimeinfo) |

### Tags

#### `GET /api/v1/tags`

List serves the paged tag listing with a name search and document counts.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `q` | query | string | no | "" |
| `limit` | query | integer | no | `50` |
| `offset` | query | integer | no | `0` |

| Status | Body |
|---|---|
| 200 | [TagListResponse](#taglistresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags`

Create registers the JSON body's name through the operator creation path.

A name carrying a recorded operator split rule is replaced by its parts before it is planned, so the response carries one outcome per name the store registered, resolved, or refused.

Request body (required) (`application/json`): [CreateTagRequest](#createtagrequest)

| Status | Body |
|---|---|
| 200 | [TagCreateResponse](#tagcreateresponse) |
| 201 | [TagCreateResponse](#tagcreateresponse) |
| 400 | [TagCreateResponse](#tagcreateresponse) |
| 404 | no body |
| 409 | [TagCreateResponse](#tagcreateresponse) |
| 500 | string |
| 503 | object |

#### `DELETE /api/v1/tags/aliases/{name}`

RemoveAlias deletes one recorded alias, so the alias name stops resolving to its canonical tag.

The canonical tag keeps its documents untouched; seeded aliases are refused, because the startup seeder would restore them.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `name` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags/aliases/{name}/promote`

PromoteAlias turns one recorded alias into a live tag and answers with the created tag.

A name carrying a recorded operator split rule is refused with 409 and the rule's parts, since a ruled name must never become a tag. The canonical keeps its documents, so the promoted name starts empty.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `name` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | object |
| 201 | [TagResponse](#tagresponse) |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |
| 503 | object |

#### `GET /api/v1/tags/audit/flags`

ListAuditFlags serves one page of flagged documents, newest matching flag first, each card carrying the document's current tags and its open coverage flags.

The optional q narrows to tag names containing the text; class and source narrow to those exact values; pagination pages documents.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `q` | query | string | no | "" |
| `class` | query | string | no | "" |
| `source` | query | string | no | "" |
| `limit` | query | integer | no | `50` |
| `offset` | query | integer | no | `0` |

| Status | Body |
|---|---|
| 200 | [CoverageCardListResponse](#coveragecardlistresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags/audit/flags/apply`

ApplyAuditFlag confirms a coverage flag, attaching the dimension to the document.

Request body (required) (`application/json`): [CoverageFlagActionRequest](#coverageflagactionrequest)

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags/audit/flags/create-value`

CreateAuditValue registers a missing flagged dimension through the normal tag-creation path: the value is born provisionally with pending identity evidence, and the fill lands on a later audit pass.

Request body (required) (`application/json`): [CreateAuditValueRequest](#createauditvaluerequest)

| Status | Body |
|---|---|
| 200 | object |
| 204 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |
| 503 | object |

#### `POST /api/v1/tags/audit/flags/dismiss`

DismissAuditFlag records the operator's not-applies outcome for a coverage flag.

Request body (required) (`application/json`): [CoverageFlagActionRequest](#coverageflagactionrequest)

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags/audit/reevaluate`

ReevaluateAudit enqueues a fresh completeness audit for the vocabulary.

| Status | Body |
|---|---|
| 202 | object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `GET /api/v1/tags/deleted`

ListDeleted serves the paged deleted-tag records.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `q` | query | string | no | "" |
| `limit` | query | integer | no | `50` |
| `offset` | query | integer | no | `0` |

| Status | Body |
|---|---|
| 200 | [DeletedTagListResponse](#deletedtaglistresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `DELETE /api/v1/tags/deleted/{name}`

RestoreDeleted unblocks one deleted tag name.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `name` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |
| 503 | object |

#### `POST /api/v1/tags/fold`

FoldTag folds one tag name onto another at an operator's request, the manual counterpart to an identity fold: the alias name's documents move onto the canonical value and the alias name leaves the store.

Seeded values cannot be folded away, since the startup seeder would re-create them.

Request body (required) (`application/json`): [FoldTagRequest](#foldtagrequest)

| Status | Body |
|---|---|
| 200 | object |
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags/identity/reevaluate`

ReevaluateIdentity enqueues a fresh identity sweep for the vocabulary.

| Status | Body |
|---|---|
| 202 | object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `GET /api/v1/tags/provisional`

ListProvisional serves the paged provisional tag list with its quality verdicts, pending identity counts, identity holds and each name's latest decided same-intent pair, plus the review-state filter and, when requested, the optional per-state facet counts kept under the same name and rubric constraints.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `q` | query | string | no | "" |
| `criteria` | query | array of string | no | — |
| `verdict` | query | string | no | "" |
| `sort` | query | string | no | "" |
| `state` | query | array of string | no | — |
| `limit` | query | integer | no | `50` |
| `offset` | query | integer | no | `0` |
| `facets` | query | boolean | no | — |

| Status | Body |
|---|---|
| 200 | [ProvisionalTagListResponse](#provisionaltaglistresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `GET /api/v1/tags/provisional/counts`

ListProvisionalCounts answers the review queue's total and per-state facet counts without building a page: the Review state menu and the New tags badge read it instead of the list endpoint.

It takes the same name, criteria, verdict, review-state and facets parameters as the list and ignores paging; the facet counts cover the name and rubric base set and ignore the selected states by design.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `q` | query | string | no | "" |
| `criteria` | query | array of string | no | — |
| `verdict` | query | string | no | "" |
| `sort` | query | string | no | "" |
| `state` | query | array of string | no | — |
| `facets` | query | boolean | no | — |

| Status | Body |
|---|---|
| 200 | [ProvisionalTagCountsResponse](#provisionaltagcountsresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `GET /api/v1/tags/reconciliation/report`

GetTagReconcileReport serves the latest completed reconcile task's report.

| Status | Body |
|---|---|
| 200 | [TagReconcileReportResponse](#tagreconcilereportresponse) |
| 404 | string |
| 500 | string |

#### `POST /api/v1/tags/restore-verdict-demoted`

RestoreVerdictDemoted restores one bounded page of rule-driven demotions and enqueues their fresh re-judges in one batch, returning how many were restored and how many matching values remain for a follow-up call.

| Status | Body |
|---|---|
| 200 | object |
| 202 | object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `GET /api/v1/tags/siblings`

ListSiblings serves the latest measurement run's near-contained tag pairs for review.

The optional q narrows the pairs whose names contain it. Containment carries no automatic action, so the endpoint is read-only: nothing merges, holds, or demotes from these readings.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `q` | query | string | no | "" |
| `limit` | query | integer | no | `50` |
| `offset` | query | integer | no | `0` |

| Status | Body |
|---|---|
| 200 | [SiblingListResponse](#siblinglistresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags/split`

SplitTag replaces the named live tag with the parts an editor names: the parts are created, the tag's documents are re-pointed onto them, and the tag is deleted.

Seeded values are refused because the startup seeder would re-create them; promoted values are split in place.

Request body (required) (`application/json`): [SplitTagRequest](#splittagrequest)

| Status | Body |
|---|---|
| 200 | object |
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `GET /api/v1/tags/split-rules`

ListSplitRules lists one page of the standing operator split rules the emission gate applies, filtered by compound name through the optional q.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `q` | query | string | no | "" |
| `limit` | query | integer | no | `50` |
| `offset` | query | integer | no | `0` |

| Status | Body |
|---|---|
| 200 | [SplitRuleListResponse](#splitrulelistresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `DELETE /api/v1/tags/split-rules/{name}`

RevertSplitRule removes one recorded operator split rule, so future emissions of the compound are judged again instead of being replaced by the recorded parts.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `name` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `PUT /api/v1/tags/{id}`

Update renames one tag.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

Request body (required) (`application/json`): [UpdateTagRequest](#updatetagrequest)

| Status | Body |
|---|---|
| 200 | [TagResponse](#tagresponse) or object |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |
| 503 | object |

#### `DELETE /api/v1/tags/{id}`

Delete removes a tag and blocks its name.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | object |
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |
| 503 | object |

#### `POST /api/v1/tags/{id}/accept`

AcceptTag waives one provisional tag's review deferral so the ordinary promotion floor decides it.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags/{id}/composition`

CompositionDecision applies an operator's split or keep decision over one provisional compound.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

Request body (required) (`application/json`): [CompositionDecisionRequest](#compositiondecisionrequest)

| Status | Body |
|---|---|
| 200 | object |
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags/{id}/demote`

DemoteTag withdraws a tag's standing at an operator's request.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | object |
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags/{id}/keep-demoted`

KeepDemotedTag records the operator's decision to keep one demoted value demoted, withdrawing the floor-recovery prompt and removing the row from the automatic promotion worklist.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags/{id}/promote`

PromoteTag promotes one provisional tag, recording the reason.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | object |
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags/{id}/rejudge`

RejudgeTag enqueues one on-demand re-judge of a tag's quality verdict or its composition verdict.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

Request body (required) (`application/json`): [RejudgeTagRequest](#rejudgetagrequest)

| Status | Body |
|---|---|
| 202 | object |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags/{id}/restore`

RestoreTag clears one verdict-driven demotion and enqueues the fresh re-judge that decides the value under the current rules, returning the batch that carries it.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 202 | object |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags/{id}/retire`

RetireTag removes one provisional tag without blocklisting its name.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | object |
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `POST /api/v1/tags/{id}/separate`

SeparateTag records the operator's decision that one identity-held provisional tag names its own value, clearing the hold so the ordinary review and promotion rules decide it.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

### People

#### `GET /api/v1/people`

List serves the paged people listing with document counts.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `q` | query | string | no | "" |
| `limit` | query | integer | no | `50` |
| `offset` | query | integer | no | `0` |

| Status | Body |
|---|---|
| 200 | [PersonListResponse](#personlistresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/people`

Create creates one person from the JSON body.

Request body (required) (`application/json`): [CreatePersonRequest](#createpersonrequest)

| Status | Body |
|---|---|
| 201 | [PersonResponse](#personresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `GET /api/v1/people-types`

ListPeopleTypes serves the people-type taxonomy with paging.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `q` | query | string | no | "" |
| `limit` | query | integer | no | `50` |
| `offset` | query | integer | no | `0` |

| Status | Body |
|---|---|
| 200 | array of [PeopleTypeResponse](#peopletyperesponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/people-types`

CreatePeopleType creates one people type from the JSON body.

Request body (required) (`application/json`): [CreatePeopleTypeRequest](#createpeopletyperequest)

| Status | Body |
|---|---|
| 201 | [PeopleTypeResponse](#peopletyperesponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `PUT /api/v1/people-types/{id}`

UpdatePeopleType renames one people type.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

Request body (required) (`application/json`): [UpdatePeopleTypeRequest](#updatepeopletyperequest)

| Status | Body |
|---|---|
| 200 | [PeopleTypeResponse](#peopletyperesponse) |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `DELETE /api/v1/people-types/{id}`

DeletePeopleType removes one people type.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `PUT /api/v1/people/{id}`

Update renames one person.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

Request body (required) (`application/json`): [UpdatePersonRequest](#updatepersonrequest)

| Status | Body |
|---|---|
| 200 | [PersonResponse](#personresponse) |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `DELETE /api/v1/people/{id}`

Delete removes one person.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

### Document types

#### `GET /api/v1/document-types`

List serves the paged document types with document counts.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `q` | query | string | no | "" |
| `limit` | query | integer | no | `50` |

| Status | Body |
|---|---|
| 200 | array of [DocumentTypeResponse](#documenttyperesponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/document-types`

Create creates one document type from the JSON body.

Request body (required) (`application/json`): [CreateDocumentTypeRequest](#createdocumenttyperequest)

| Status | Body |
|---|---|
| 201 | [DocumentTypeResponse](#documenttyperesponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `PUT /api/v1/document-types/{id}`

Update renames one document type.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

Request body (required) (`application/json`): [UpdateDocumentTypeRequest](#updatedocumenttyperequest)

| Status | Body |
|---|---|
| 200 | [DocumentTypeResponse](#documenttyperesponse) |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `DELETE /api/v1/document-types/{id}`

Delete removes one document type.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

### Ingestion

#### `POST /api/v1/consume`

Consume scans the consumption directory and enqueues one batch: one consume task per new file with its waiting enrich (and thumbnail) children, deduplicating by MD5 content.

Unprocessable when the required tools are missing; an empty inbox reports no batch.

| Status | Body |
|---|---|
| 200 | object |
| 202 | object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 422 | object |
| 500 | object |

#### `POST /api/v1/consume/upload`

Upload writes an uploaded file into the consumption directory and returns its served name.

Request body (`multipart/form-data`): object

| Status | Body |
|---|---|
| 202 | object |
| 400 | string |
| 413 | object |
| 422 | object |
| 500 | object |

### Tasks

#### `GET /api/v1/dashboard`

GetDashboard serves the dashboard payload: recent batches, running tasks, review queues, processing health, admin-only matcher health, analytics and storage usage.

| Status | Body |
|---|---|
| 200 | [DashboardResponse](#dashboardresponse) |

#### `GET /api/v1/tasks`

ListTasks serves a batch's tasks, or with no batch filter the global task list.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `batch` | query | string | no | "" |
| `status` | query | string | no | "" |
| `limit` | query | integer | no | `20` |
| `offset` | query | integer | no | `0` |

| Status | Body |
|---|---|
| 200 | [ListTasksResponse](#listtasksresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `GET /api/v1/tasks/{id}`

GetTask serves one task's row with its progress.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | [TaskResponse](#taskresponse) |
| 404 | string |
| 500 | string |

### Batches

#### `GET /api/v1/batches`

ListBatches serves one page of batch overviews, optionally filtered by batch status and by the presence of at least one task in a given task status; an invalid task_status is a client error.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `status` | query | string | no | "" |
| `task_status` | query | string | no | "" |
| `limit` | query | integer | no | `20` |
| `offset` | query | integer | no | `0` |

| Status | Body |
|---|---|
| 200 | [ListBatchesResponse](#listbatchesresponse) |
| 400 | string |
| 500 | string |

#### `GET /api/v1/batches/{id}`

GetBatchSummary serves one batch's aggregate row.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | [BatchItem](#batchitem) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/batches/{id}/cancel`

CancelBatch cancels a batch through the single cancel operation: pending, waiting and processing tasks cancel, a live executor is signalled, and the lease and locks are released.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | object |
| 500 | string |
| default | object |

#### `POST /api/v1/batches/{id}/resume`

ResumeBatch requeues a settled or paused batch, optionally retrying its failed tasks; the retry intent is the retry_failed query parameter.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |
| `retry_failed` | query | boolean | no | — |

| Status | Body |
|---|---|
| 200 | object |
| 202 | object |
| 500 | string |
| 503 | string |
| default | object |

### Trash

#### `GET /api/v1/trash`

ListTrash serves the paged trash listing.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `limit` | query | integer | no | `50` |
| `offset` | query | integer | no | `0` |

| Status | Body |
|---|---|
| 200 | [TrashListResponse](#trashlistresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/trash/batch-delete`

BatchPermanentlyDelete permanently deletes many trashed documents, reporting per-document failures.

Request body (required) (`application/json`): [BatchDeleteRequest](#batchdeleterequest)

| Status | Body |
|---|---|
| 400 | object |
| default | [BatchDeleteResult](#batchdeleteresult) |

#### `POST /api/v1/trash/batch-restore`

BatchRestore restores many trashed documents, reporting per-document failures.

Request body (required) (`application/json`): [BatchDeleteRequest](#batchdeleterequest)

| Status | Body |
|---|---|
| 400 | object |
| default | [TrashRestoreResponse](#trashrestoreresponse) |

#### `POST /api/v1/trash/purge`

PurgeExpired purges the trash rows past their retention.

| Status | Body |
|---|---|
| 200 | object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `GET /api/v1/trash/{id}`

GetTrashDocument serves one trashed document.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `DELETE /api/v1/trash/{id}`

PermanentlyDeleteDocument removes one trashed document for good.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/trash/{id}/restore`

RestoreDocument moves one document back out of the trash.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

### Orphaned & errored

#### `GET /api/v1/errored`

ListErrored serves the errors-directory listing.

| Status | Body |
|---|---|
| 200 | array of object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `DELETE /api/v1/errored`

DeleteErrored removes one errored file.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `subdir` | query | string | no | — |
| `file` | query | string | no | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/errored/delete-all`

DeleteAllErrored clears the whole errors directory.

| Status | Body |
|---|---|
| 200 | object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `GET /api/v1/errored/download`

DownloadErrored streams one errored original for inspection.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `subdir` | query | string | no | — |
| `file` | query | string | no | — |

| Status | Body |
|---|---|
| 200 | string (binary) |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `GET /api/v1/orphaned`

ListOrphaned serves the quarantined files.

| Status | Body |
|---|---|
| 200 | array of object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/orphaned/delete-all`

DeleteAllOrphaned removes every quarantined file.

| Status | Body |
|---|---|
| 200 | object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/orphaned/move-to-inbox-all`

MoveAllToInbox moves every quarantined file back into the consumption directory.

| Status | Body |
|---|---|
| 200 | object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/orphaned/scan`

ScanOrphaned runs one scan-and-quarantine sweep.

| Status | Body |
|---|---|
| 200 | object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `DELETE /api/v1/orphaned/{id}`

DeleteOrphaned removes one quarantined file.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/orphaned/{id}/move-to-inbox`

MoveToInbox copies one quarantined file back into the consumption directory.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 202 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/orphaned/{id}/restore`

RestoreOrphaned re-consumes one quarantined file.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 202 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

### Saved searches

#### `GET /api/v1/saved-searches`

List serves the saved searches of the requesting user.

| Status | Body |
|---|---|
| 200 | array of [SavedSearchResponse](#savedsearchresponse) |
| 500 | string |

#### `POST /api/v1/saved-searches`

Create stores one named structured filter.

Request body (required) (`application/json`): [CreateSavedSearchRequest](#createsavedsearchrequest)

| Status | Body |
|---|---|
| 201 | object |
| 400 | string |
| 500 | string |

#### `DELETE /api/v1/saved-searches/{id}`

Delete removes one saved search.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | string |
| 500 | string |

### LLM catalogs

#### `GET /api/v1/llm/catalog`

GetCatalog serves the full editable catalog: every provider and model with all their fields.

| Status | Body |
|---|---|
| 200 | [Catalog](#catalog) |
| 503 | object |

#### `POST /api/v1/llm/catalog/autofill`

Autofill proposes catalog values for the provider and model forms from models.dev and the provider's model-list endpoint.

It is read-only: the editor still saves through the catalog mutations, so the token in the body is used for the probe and never stored.

Request body (required) (`application/json`): [AutofillRequest](#autofillrequest)

| Status | Body |
|---|---|
| 200 | [AutofillResponse](#autofillresponse) |
| 400 | string |
| 500 | string |

#### `GET /api/v1/llm/models`

ListModels serves the catalog's adapters, providers and models.

| Status | Body |
|---|---|
| 200 | [LlmModelsResponse](#llmmodelsresponse) |
| 503 | object |

#### `POST /api/v1/llm/models`

AddModel creates one model from the submitted fields.

Request body (required) (`application/json`): [ModelInput](#modelinput)

| Status | Body |
|---|---|
| 200 | [Catalog](#catalog) |
| 400 | string |
| 503 | object |

#### `PUT /api/v1/llm/models/{provider}/{model}`

SetModel rewrites a model's display name, limits and capability flags; its key is immutable.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `provider` | path | string | yes | — |
| `model` | path | string | yes | — |

Request body (required) (`application/json`): [ModelInput](#modelinput)

| Status | Body |
|---|---|
| 200 | [Catalog](#catalog) |
| 400 | string |
| 503 | object |

#### `DELETE /api/v1/llm/models/{provider}/{model}`

RemoveModel drops a model that no enricher configuration references.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `provider` | path | string | yes | — |
| `model` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | [Catalog](#catalog) |
| 503 | object |

#### `POST /api/v1/llm/providers`

AddProvider creates one provider from the submitted fields.

Request body (required) (`application/json`): [ProviderInput](#providerinput)

| Status | Body |
|---|---|
| 200 | [Catalog](#catalog) |
| 400 | string |
| 503 | object |

#### `PUT /api/v1/llm/providers/{name}`

SetProvider rewrites a provider's adapter, URL and session header; the name is its immutable key.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `name` | path | string | yes | — |

Request body (required) (`application/json`): [ProviderInput](#providerinput)

| Status | Body |
|---|---|
| 200 | [Catalog](#catalog) |
| 400 | string |
| 503 | object |

#### `DELETE /api/v1/llm/providers/{name}`

RemoveProvider drops a provider; the cascade query parameter also deletes its models.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `cascade` | query | string | no | — |
| `name` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | [Catalog](#catalog) |
| 400 | string |
| 503 | object |

#### `POST /api/v1/llm/reset`

ResetCatalogs restores the embedded defaults for the catalogs named in the request body.

It is the recovery path when the registry failed to load: it rewrites the files, loads a fresh registry and installs it, so every catalog endpoint serves again without a restart.

Request body (required) (`application/json`): object

| Status | Body |
|---|---|
| 200 | [Catalog](#catalog) |
| 400 | string |
| default | object |

### Users

#### `GET /api/v1/users`

List serves the paged user listing.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `limit` | query | integer | no | `50` |
| `offset` | query | integer | no | `0` |

| Status | Body |
|---|---|
| 200 | [UserListResponse](#userlistresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/users`

Create creates one user from the JSON body.

Request body (required) (`application/json`): [CreateUserRequest](#createuserrequest)

| Status | Body |
|---|---|
| 201 | [UserResponse](#userresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `GET /api/v1/users/{id}`

Get serves one user without the hash.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | [UserResponse](#userresponse) |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `PUT /api/v1/users/{id}`

Update changes one user's username, password and role.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

Request body (required) (`application/json`): [UpdateUserRequest](#updateuserrequest)

| Status | Body |
|---|---|
| 200 | [UserResponse](#userresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `DELETE /api/v1/users/{id}`

Delete removes one user.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | string |
| 409 | object |
| 500 | string |

#### `GET /api/v1/users/{id}/api-key`

GetKeyStatus reports a user's key status without secrets.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | [APIKeyStatusResponse](#apikeystatusresponse) |
| 400 | object |
| 403 | string |
| 404 | string |
| 409 | object |
| 500 | string |

#### `POST /api/v1/users/{id}/api-key`

GenerateKey mints an API key for the path's user id.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 201 | [CreateAPIKeyResponse](#createapikeyresponse) |
| 400 | object |
| 403 | string |
| 404 | string |
| 409 | object |
| 500 | string |

#### `PUT /api/v1/users/{id}/api-key`

RotateKey replaces a user's API key atomically.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 200 | [CreateAPIKeyResponse](#createapikeyresponse) |
| 400 | object |
| 403 | string |
| 404 | string |
| 409 | object |
| 500 | string |

#### `DELETE /api/v1/users/{id}/api-key`

RevokeKey clears a user's API key.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `id` | path | string | yes | — |

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 403 | string |
| 404 | string |
| 409 | object |
| 500 | string |

### Session

#### `POST /api/v1/auth/login`

Login verifies the credentials and sets the session cookie.

Request body (required) (`application/json`): [loginRequest](#loginrequest)

| Status | Body |
|---|---|
| 200 | [loginResponse](#loginresponse) |
| 400 | string |
| 401 | object |
| 500 | string |

#### `POST /api/v1/auth/logout`

Logout clears the session cookie.

| Status | Body |
|---|---|
| 204 | no body |

### Me

#### `GET /api/v1/me`

MeHandler serves the authenticated user's identity.

| Status | Body |
|---|---|
| 200 | [UserResponse](#userresponse) |
| 400 | object |
| 401 | string |
| 404 | string |
| 409 | object |
| 500 | string |

#### `GET /api/v1/me/api-key`

MeGetKeyStatus reports the calling user's key status.

| Status | Body |
|---|---|
| 200 | [APIKeyStatusResponse](#apikeystatusresponse) |
| 400 | object |
| 401 | string |
| 404 | string |
| 409 | object |
| 500 | string |

#### `POST /api/v1/me/api-key`

MeGenerateKey mints the calling user's own API key.

| Status | Body |
|---|---|
| 201 | [CreateAPIKeyResponse](#createapikeyresponse) |
| 400 | object |
| 401 | string |
| 404 | string |
| 409 | object |
| 500 | string |

#### `PUT /api/v1/me/api-key`

MeRotateKey rotates the calling user's API key.

| Status | Body |
|---|---|
| 200 | [CreateAPIKeyResponse](#createapikeyresponse) |
| 400 | object |
| 401 | string |
| 404 | string |
| 409 | object |
| 500 | string |

#### `DELETE /api/v1/me/api-key`

MeRevokeKey revokes the calling user's API key.

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 401 | string |
| 404 | string |
| 409 | object |
| 500 | string |

### Logs

#### `GET /api/v1/logs/{name}`

ListLogs tails one process log, clamped between 100 and 5000 lines.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `name` | path | string | yes | — |
| `lines` | query | string | no | — |

| Status | Body |
|---|---|
| 200 | object |
| 404 | object |
| 500 | object |

### Wizard & settings

#### `GET /wizard/bootstrap`

Bootstrap is the only /wizard/* route left reachable without authentication.

It exists because the SPA needs to know whether auth is enabled (and which tools are missing) before it can decide whether to show the login screen — so it must expose only non-sensitive fields. Anything else (LLM tokens, DB connection details, full status) belongs behind GetConfig/ConfigStatus. Bootstrap runs the environment bootstrap and switches the wizard into its post-bootstrap state.

| Status | Body |
|---|---|
| 200 | [BootstrapResponse](#bootstrapresponse) |

#### `GET /wizard/config`

GetConfig serves the sanitized configuration view.

| Status | Body |
|---|---|
| 200 | [ConfigResponse](#configresponse) |

#### `PUT /wizard/config`

PutConfig validates and saves the submitted configuration.

Request body (required) (`application/json`): object

| Status | Body |
|---|---|
| 200 | [DatabaseConfig](#databaseconfig) |
| 201 | object |
| 202 | object |
| 400 | string |
| 409 | object |
| 500 | object |
| 503 | string |

#### `POST /wizard/config/retry`

RetryFailedConfig retries the environment's failed work: it resumes the batches of failed migration tasks and re-triggers asset downloads for missing or failed assets.

| Status | Body |
|---|---|
| 200 | object |
| 400 | string |
| 500 | string |
| 503 | string |

#### `GET /wizard/config/status`

ConfigStatus serves the environment status the setup wizard polls: readiness, tool failures, pending or failed migration tasks and the direct asset downloads.

Until the database is bound—setup has not reached the schema step—nothing counts as configured or pending: asset downloads only start with the settings save, so the wizard keeps the operator on the settings step instead of polling work that was never started.

| Status | Body |
|---|---|
| 200 | [ConfigStatusResponse](#configstatusresponse) |

### Meta

#### `GET /api/v1/openapi.yaml`

ServeOpenAPISpec writes the embedded OpenAPI document to the response as YAML, under the same path the document itself lists.

The bytes are generated, not authored: never edit them by hand.

| Status | Body |
|---|---|
| 200 | string (binary) |

#### `GET /health`

| Status | Body |
|---|---|
| 200 | [HealthResponse](#healthresponse) |
| 500 | string |

### Other

#### `GET /api/v1/duplicates`

List serves one page of open candidate duplicate pairs ordered by exact Jaccard descending, together with the sweep status block and the configured fuzzy-match threshold.

The optional q narrows to pairs where either document's title contains the text, min_score drops pairs below that exact Jaccard, exact_only keeps pairs whose checksums or extracted text match, and limit/offset page the result: limit defaults to 50, and limit or offset values outside 1..100 and 0..1000000 fall back to their defaults.

| Parameter | In | Type | Required | Default |
|---|---|---|---|---|
| `min_score` | query | string | no | "" |
| `q` | query | string | no | "" |
| `exact_only` | query | boolean | no | — |
| `limit` | query | integer | no | `50` |
| `offset` | query | integer | no | `0` |

| Status | Body |
|---|---|
| 200 | [DuplicatePairListResponse](#duplicatepairlistresponse) |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/duplicates/decision`

Decide records the operator's review outcome for one open candidate pair and answers 204.

Unknown actions and malformed bodies answer 400, a pair that is not an open candidate 404, and a pair already decided against unchanged text 409.

Request body (required) (`application/json`): [DuplicateDecisionRequest](#duplicatedecisionrequest)

| Status | Body |
|---|---|
| 204 | no body |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

#### `POST /api/v1/duplicates/scan`

Scan queues one on-demand duplicate sweep and answers 202 with its batch id; a sweep already queued or running holds the constant dedup key and answers 409.

| Status | Body |
|---|---|
| 202 | object |
| 400 | object |
| 404 | no body |
| 409 | object |
| 500 | string |

## Schemas

### APIKeyStatusResponse

APIKeyStatusResponse says whether a user has an API key and its non-secret metadata.

| Field | Type | Required |
|---|---|---|
| `api_key_created_at` | string | no |
| `api_key_prefix` | string | no |
| `has_api_key` | boolean | yes |

### AddDocumentPeopleRequest

AddDocumentPeopleRequest attaches one person to a document with a role type.

| Field | Type | Required |
|---|---|---|
| `people_id` | integer | yes |
| `people_type_id` | integer | yes |

### AddDocumentTagRequest

AddDocumentTagRequest adds one tag by id.

| Field | Type | Required |
|---|---|---|
| `tag_id` | integer | yes |

### AppConfigResponse

AppConfigResponse is the app section's API view.

| Field | Type | Required |
|---|---|---|
| `initialized` | boolean | yes |
| `log_level` | string | yes |
| `logging` | [LoggingConfigResponse](#loggingconfigresponse) | yes |

### AutofillRequest

AutofillRequest is one autofill lookup: the provider form's current values, the model being edited when the model form asks, an optional models.dev provider id picked from an earlier response's candidates, and the optional provider token used only for the model-list probe.

| Field | Type | Required |
|---|---|---|
| `adapter` | string | no |
| `model_id` | string | no |
| `models_dev_provider` | string | no |
| `official_url` | string | no |
| `provider` | string | no |
| `token` | string | no |

### AutofillResponse

AutofillResponse is what the lookup found. An absent field means the sources had nothing for it, so the editor leaves the form value untouched; the notes explain every source that failed or disagreed.

| Field | Type | Required |
|---|---|---|
| `endpoint` | [EndpointStatus](#endpointstatus) | no |
| `filled` | array of [FilledField](#filledfield) | no |
| `model` | [ModelFields](#modelfields) | no |
| `models` | array of [ModelRef](#modelref) | no |
| `notes` | array of string | no |
| `provider` | [ProviderSuggestion](#providersuggestion) | no |
| `provider_candidates` | array of [ProviderCandidate](#providercandidate) | no |

### AvailableFileType

AvailableFileType is one ingest format the UI can offer.

| Field | Type | Required |
|---|---|---|
| `extensions` | array of string (nullable) | yes |
| `label` | string | yes |
| `mime_type` | string | yes |
| `required` | boolean | yes |

### BackupConfigResponse

BackupConfigResponse is the backup section's API view.

| Field | Type | Required |
|---|---|---|
| `enabled` | boolean | yes |
| `path` | string | yes |
| `schedules` | array of [BackupScheduleResponse](#backupscheduleresponse) (nullable) | yes |

### BackupScheduleResponse

BackupScheduleResponse is one backup schedule's API view.

| Field | Type | Required |
|---|---|---|
| `interval` | number | yes |
| `keep` | integer | yes |
| `mode` | string | yes |
| `path` | string | yes |
| `time` | string | yes |

### BatchDeleteError

BatchDeleteError is one document that could not be deleted.

| Field | Type | Required |
|---|---|---|
| `error` | string | yes |
| `id` | string | yes |

### BatchDeleteRequest

BatchDeleteRequest is the bulk soft-delete request.

| Field | Type | Required |
|---|---|---|
| `document_ids` | array of string (nullable) | yes |

### BatchDeleteResult

BatchDeleteResult reports the bulk soft delete: how many went through and the per-document failures.

| Field | Type | Required |
|---|---|---|
| `deleted` | integer | yes |
| `failed` | array of [BatchDeleteError](#batchdeleteerror) | no |

### BatchDocumentTypeError

BatchDocumentTypeError is one document whose type change failed.

| Field | Type | Required |
|---|---|---|
| `error` | string | yes |
| `id` | string | yes |

### BatchDocumentTypeRequest

BatchDocumentTypeRequest sets one document type over many documents.

| Field | Type | Required |
|---|---|---|
| `document_ids` | array of string (nullable) | yes |
| `document_type_id` | integer | yes |

### BatchDocumentTypeResult

BatchDocumentTypeResult reports the bulk type change outcome.

| Field | Type | Required |
|---|---|---|
| `failed` | array of [BatchDocumentTypeError](#batchdocumenttypeerror) | no |
| `updated` | integer | yes |

### BatchItem

BatchItem is one batch as every surface shows it: identity, status, origin, schedule, the per-status counts, the owner's liveness and the run duration once terminal.

| Field | Type | Required |
|---|---|---|
| `batch_id` | string | yes |
| `cancelled` | integer | yes |
| `completed` | integer | yes |
| `created_at` | string | no |
| `discarded` | integer | yes |
| `duration_ms` | integer | no |
| `failed` | integer | yes |
| `origin` | string | yes |
| `orphaned` | boolean | yes |
| `owner_pid` | integer | no |
| `owner_state` | string | no |
| `pending` | integer | yes |
| `processing` | integer | yes |
| `schedule` | string | no |
| `status` | string | yes |
| `total` | integer | yes |
| `waiting` | integer | yes |

### BatchTagError

BatchTagError is one document whose tag change failed.

| Field | Type | Required |
|---|---|---|
| `error` | string | yes |
| `id` | string | yes |

### BatchTagRequest

BatchTagRequest is a bulk tag change: documents, tags, and the mode (add or remove).

| Field | Type | Required |
|---|---|---|
| `document_ids` | array of string (nullable) | yes |
| `mode` | string | yes |
| `tag_ids` | array of integer (nullable) | yes |

### BatchTagResult

BatchTagResult reports the bulk tag change outcome.

| Field | Type | Required |
|---|---|---|
| `assigned` | integer | yes |
| `failed` | array of [BatchTagError](#batchtagerror) | no |

### BootstrapResponse

BootstrapResponse reports the bootstrap outcome: whether the server now authenticates and which tools are still missing.

| Field | Type | Required |
|---|---|---|
| `auth_enabled` | boolean | yes |
| `missing_tools` | array of [ExternalTool](#externaltool) (nullable) | yes |

### Catalog

Catalog is the full editable catalog: every provider, including the ones with no models, and every model entry, both ordered by name.

| Field | Type | Required |
|---|---|---|
| `models` | array of [ModelInput](#modelinput) (nullable) | yes |
| `providers` | array of [ProviderInput](#providerinput) (nullable) | yes |

### CompanionTool

CompanionTool is a binary an engine wraps (ocrmypdf needs tesseract and unpaper): whether it is present and whether its absence blocks the engine.

| Field | Type | Required |
|---|---|---|
| `available` | boolean | yes |
| `command` | string | yes |
| `install_hints` | object (nullable) | yes |
| `purpose` | string | yes |
| `required` | boolean | yes |

### CompositionDecisionRequest

CompositionDecisionRequest is the body of POST /api/v1/tags/{id}/composition: the disposition and, for a split or an apply-alongside keep, the parts.

| Field | Type | Required |
|---|---|---|
| `disposition` | string | yes |
| `parts` | array of string (nullable) | yes |

### ConfigResponse

ConfigResponse is the full configuration as the API shows it: every section view plus the engines and file types the UI offers.

| Field | Type | Required |
|---|---|---|
| `app` | [AppConfigResponse](#appconfigresponse) | yes |
| `available_engines` | object (nullable) | yes |
| `available_file_types` | array of [AvailableFileType](#availablefiletype) (nullable) | yes |
| `backup` | [BackupConfigResponse](#backupconfigresponse) | yes |
| `consumer` | [ConsumerConfigResponse](#consumerconfigresponse) | yes |
| `database` | [DatabaseConfigResponse](#databaseconfigresponse) | yes |
| `duplicates` | [DuplicatesConfigResponse](#duplicatesconfigresponse) | yes |
| `enricher` | [EnricherConfigResponse](#enricherconfigresponse) | yes |
| `knowledgebase` | [KnowledgeBaseConfigResponse](#knowledgebaseconfigresponse) | yes |
| `mirror` | [MirrorConfigResponse](#mirrorconfigresponse) | yes |
| `server` | [ServerConfigResponse](#serverconfigresponse) | yes |
| `storage` | [StorageConfigResponse](#storageconfigresponse) | yes |

### ConfigStatusResponse

ConfigStatusResponse is the environment status the wizard polls.

| Field | Type | Required |
|---|---|---|
| `configured` | boolean | yes |
| `errors` | array of string (nullable) | yes |
| `failed_tasks` | array of [FailedTaskSummary](#failedtasksummary) | no |
| `missing_tools` | array of [ExternalTool](#externaltool) (nullable) | yes |
| `pending_tasks` | integer | yes |
| `tools` | array of [ExternalTool](#externaltool) (nullable) | yes |

### ConsumerConfigResponse

ConsumerConfigResponse is the consumer section's API view.

| Field | Type | Required |
|---|---|---|
| `converter` | [DocxOdtConverterResponse](#docxodtconverterresponse) | yes |
| `max_files_per_batch` | integer | yes |
| `ocr` | [OCRResponse](#ocrresponse) | yes |
| `pdfoptimizer` | [PdfOptimizerResponse](#pdfoptimizerresponse) | yes |
| `polling` | [PollingConfigResponse](#pollingconfigresponse) | yes |
| `reclaim` | [ReclaimConfigResponse](#reclaimconfigresponse) | yes |
| `supported_files` | array of string (nullable) | yes |
| `textextractor` | [TextExtractorResponse](#textextractorresponse) | yes |
| `thumbnail` | [ThumbnailConfigResponse](#thumbnailconfigresponse) | yes |
| `workers` | integer | yes |

### ContentAnalyzerResponse

ContentAnalyzerResponse is the analyzer section's API view.

| Field | Type | Required |
|---|---|---|
| `doc_type_refinement` | [DocTypeRefinementResponse](#doctyperefinementresponse) | yes |
| `enabled` | boolean | yes |
| `fallbacks` | array of [FallbackConfigResponse](#fallbackconfigresponse) | no |
| `llm` | [LlmConfigResponse](#llmconfigresponse) | yes |
| `max_retries` | integer | yes |
| `min_tags` | integer | yes |
| `pause_on_credit_error` | boolean | yes |
| `prompt_template` | string | no |
| `timeout` | integer | yes |

### CoverageCardListResponse

CoverageCardListResponse is one page of flagged documents: results carries the cards, total the flagged- document count across all pages, and total_flags the open-flag count under the same filters.

| Field | Type | Required |
|---|---|---|
| `results` | array of [CoverageCardResponse](#coveragecardresponse) (nullable) | yes |
| `total` | integer | yes |
| `total_flags` | integer | yes |

### CoverageCardResponse

CoverageCardResponse is one flagged document as the API shows it: its identity, the newest matching flag's time, the tags the document already carries, and its open coverage flags.

| Field | Type | Required |
|---|---|---|
| `current_tags` | array of string (nullable) | yes |
| `document_id` | integer | yes |
| `document_title` | string | yes |
| `document_uuid` | string | yes |
| `flagged_at` | string (date-time) | yes |
| `flags` | array of [CoverageFlagResponse](#coverageflagresponse) (nullable) | yes |

### CoverageFlagActionRequest

CoverageFlagActionRequest is the body of the coverage flag apply and dismiss actions.

| Field | Type | Required |
|---|---|---|
| `document_id` | integer | yes |
| `tag_name` | string | yes |

### CoverageFlagResponse

CoverageFlagResponse is one open coverage flag as the API shows it: the proposed tag with its coverage class, source and flag time.

| Field | Type | Required |
|---|---|---|
| `class` | string | yes |
| `created_at` | string (date-time) | yes |
| `id` | integer | yes |
| `source` | string | yes |
| `tag_name` | string | yes |

### CreateAPIKeyResponse

CreateAPIKeyResponse returns the freshly minted API key, which the client must store because only its hash is kept server-side.

| Field | Type | Required |
|---|---|---|
| `api_key` | string | yes |
| `message` | string | yes |
| `prefix` | string | yes |

### CreateAuditValueRequest

CreateAuditValueRequest is the body of the coverage create-value action: it names the missing dimension to register and carries no document, since the value is a vocabulary addition.

| Field | Type | Required |
|---|---|---|
| `tag_name` | string | yes |

### CreateDocumentTypeRequest

CreateDocumentTypeRequest is the body of a document type create.

| Field | Type | Required |
|---|---|---|
| `description` | string | yes |
| `name` | string | yes |

### CreatePeopleTypeRequest

CreatePeopleTypeRequest is the body of a people type create.

| Field | Type | Required |
|---|---|---|
| `description` | string | yes |
| `name` | string | yes |

### CreatePersonRequest

CreatePersonRequest is the body of a person create: romanized name and the optional native-script name.

| Field | Type | Required |
|---|---|---|
| `name` | string | yes |
| `name_native` | string | yes |

### CreateSavedSearchRequest

CreateSavedSearchRequest is the body of a saved-search create: a name and the structured filter as raw JSON.

| Field | Type | Required |
|---|---|---|
| `filter` | any JSON | yes |
| `name` | string | yes |

### CreateTagRequest

CreateTagRequest is the body of POST /api/v1/tags.

| Field | Type | Required |
|---|---|---|
| `name` | string | yes |

### CreateUserRequest

CreateUserRequest is the body of POST /api/v1/users; an empty role defaults to viewer.

| Field | Type | Required |
|---|---|---|
| `password` | string | yes |
| `role` | string | no |
| `username` | string | yes |

### DashboardResponse

DashboardResponse is everything the dashboard needs in one payload.

| Field | Type | Required |
|---|---|---|
| `analytics` | [DocumentAnalytics](#documentanalytics) | no |
| `avg_file_size_bytes` | integer | yes |
| `cancelled` | integer | yes |
| `completed` | integer | yes |
| `discarded` | integer | yes |
| `failed` | integer | yes |
| `inbox_files` | integer | yes |
| `matcher_online` | boolean | no |
| `original_type_breakdown` | array of [OriginalTypeStat](#originaltypestat) (nullable) | yes |
| `originals_size_bytes` | integer | yes |
| `pending` | integer | yes |
| `processed_size_bytes` | integer | yes |
| `processing` | integer | yes |
| `processing_health` | [ProcessingHealth](#processinghealth) | no |
| `recent_batches` | array of [BatchItem](#batchitem) (nullable) | yes |
| `review_queues` | [ReviewQueues](#reviewqueues) | no |
| `running_tasks` | [RunningTasksResponse](#runningtasksresponse) | yes |
| `storage_trend` | array of [StorageTrendPoint](#storagetrendpoint) (nullable) | yes |
| `total_files` | integer | yes |
| `total_pages` | integer | yes |
| `total_words` | integer | yes |
| `waiting` | integer | yes |

### DatabaseConfig

DatabaseConfig is the PostgreSQL section: a discrete connection or a full DSN, the container runtime used by the database-backed tests, and the idempotent seeders to apply.

| Field | Type | Required |
|---|---|---|
| `container` | string | yes |
| `database` | string | yes |
| `dsn` | string | yes |
| `host` | string | yes |
| `password` | string | yes |
| `port` | integer | yes |
| `runtime` | string | yes |
| `seeders` | array of string (nullable) | yes |
| `sslmode` | string | yes |
| `user` | string | yes |

### DatabaseConfigResponse

DatabaseConfigResponse is the database section's API view, without the password.

| Field | Type | Required |
|---|---|---|
| `container` | string | yes |
| `database` | string | yes |
| `host` | string | yes |
| `port` | integer | yes |
| `runtime` | string | yes |
| `sslmode` | string | yes |
| `user` | string | yes |

### DateRange

DateRange is one date bound pair, each side optional.

| Field | Type | Required |
|---|---|---|
| `from` | string (nullable) | yes |
| `to` | string (nullable) | yes |

### DeletedTagListResponse

DeletedTagListResponse is one page of deleted-tag records.

| Field | Type | Required |
|---|---|---|
| `results` | array of [DeletedTagResponse](#deletedtagresponse) (nullable) | yes |
| `total` | integer | yes |

### DeletedTagResponse

DeletedTagResponse is one deleted-tag record as the API shows it: the name, its kind (an operator block), and when.

| Field | Type | Required |
|---|---|---|
| `deleted_at` | string (date-time) | yes |
| `kind` | string | yes |
| `name` | string | yes |

### DistributionItem

DistributionItem is one labeled bucket of a distribution chart.

| Field | Type | Required |
|---|---|---|
| `count` | integer | yes |
| `label` | string | yes |

### DocTypeRefinementResponse

DocTypeRefinementResponse is the type-refinement section's API view.

| Field | Type | Required |
|---|---|---|
| `enabled` | boolean | yes |
| `head_words` | integer | yes |
| `tail_words` | integer | yes |

### DocumentAnalytics

DocumentAnalytics is the dashboard's document analytics: language, type and tag distributions plus the missing-state counts.

| Field | Type | Required |
|---|---|---|
| `document_type_distribution` | array of [DistributionItem](#distributionitem) (nullable) | yes |
| `language_distribution` | array of [DistributionItem](#distributionitem) (nullable) | yes |
| `missing_language_count` | integer | yes |
| `missing_tags_count` | integer | yes |
| `missing_type_count` | integer | yes |
| `tag_frequency` | array of [DistributionItem](#distributionitem) (nullable) | yes |

### DocumentDownloadRequest

DocumentDownloadRequest lists the documents a download should cover.

| Field | Type | Required |
|---|---|---|
| `document_ids` | array of string (nullable) | yes |

### DocumentResponse

DocumentResponse is the stored document as the API shows it: identity, counts, type, attached tags and people.

| Field | Type | Required |
|---|---|---|
| `char_count` | integer | yes |
| `created_at` | string | yes |
| `document_type_id` | integer | no |
| `document_type_name` | string | no |
| `file_size` | integer | yes |
| `has_thumbnail` | boolean | yes |
| `id` | string | yes |
| `language` | string | yes |
| `md5_checksum` | string | yes |
| `modified_at` | string | yes |
| `original_type` | string | yes |
| `page_count` | integer | yes |
| `people` | array of [PersonResponse](#personresponse) | no |
| `sha512_checksum` | string | yes |
| `tags` | array of [TagResponse](#tagresponse) | no |
| `title` | string | yes |
| `word_count` | integer | yes |

### DocumentTypeResponse

DocumentTypeResponse is a document type as the API shows it, with the documents carrying it.

| Field | Type | Required |
|---|---|---|
| `description` | string | yes |
| `document_count` | integer | yes |
| `id` | integer | yes |
| `name` | string | yes |

### DocumentUpdateRequest

DocumentUpdateRequest is the body of a document update: title, type, language, and optionally the corrected text.

| Field | Type | Required |
|---|---|---|
| `document_type_id` | integer | yes |
| `language` | string | yes |
| `text_content` | string | no |
| `title` | string | yes |

### DocxOdtConverterResponse

DocxOdtConverterResponse is the converter section's API view.

| Field | Type | Required |
|---|---|---|
| `binary` | string | yes |
| `enabled` | boolean | yes |
| `timeout` | integer | yes |

### DuplicateDecisionRequest

DuplicateDecisionRequest is the body of a review decision: the pair's internal document ids in either order and the action, keep_a, keep_b or not_duplicate.

| Field | Type | Required |
|---|---|---|
| `action` | string | yes |
| `doc_a_id` | integer | yes |
| `doc_b_id` | integer | yes |

### DuplicatePairListResponse

DuplicatePairListResponse is one page of open candidate pairs: results carries the pairs ordered by exact Jaccard descending, total the open-pair count across all pages under the same filters, scan the latest sweep status and threshold the configured fuzzy-match minimum.

| Field | Type | Required |
|---|---|---|
| `results` | array of [DuplicatePairResponse](#duplicatepairresponse) (nullable) | yes |
| `scan` | [DuplicateScanStatusResponse](#duplicatescanstatusresponse) | yes |
| `threshold` | number | yes |
| `total` | integer | yes |

### DuplicatePairResponse

DuplicatePairResponse is one open candidate duplicate pair as the API shows it: both documents' identity and metadata, the per-signal scores, the exact-identity tier flags, and the review group the pair belongs to across the whole filtered open queue. AuthorJaccard is null when either document carries no author data; CreatedAt is null when the document row carries no creation time.

| Field | Type | Required |
|---|---|---|
| `author_jaccard` | number (nullable) | yes |
| `containment` | number | yes |
| `detector_fingerprint` | string | yes |
| `doc_a_created_at` | string (date-time) (nullable) | yes |
| `doc_a_file_size` | integer | yes |
| `doc_a_has_thumbnail` | boolean | yes |
| `doc_a_id` | integer | yes |
| `doc_a_original_type` | string | yes |
| `doc_a_page_count` | integer | yes |
| `doc_a_title` | string | yes |
| `doc_a_uuid` | string | yes |
| `doc_b_created_at` | string (date-time) (nullable) | yes |
| `doc_b_file_size` | integer | yes |
| `doc_b_has_thumbnail` | boolean | yes |
| `doc_b_id` | integer | yes |
| `doc_b_original_type` | string | yes |
| `doc_b_page_count` | integer | yes |
| `doc_b_title` | string | yes |
| `doc_b_uuid` | string | yes |
| `first_seen_at` | string (date-time) | yes |
| `group_docs` | integer | yes |
| `group_id` | integer | yes |
| `group_pairs` | integer | yes |
| `id` | integer | yes |
| `jaccard` | number | yes |
| `last_seen_at` | string (date-time) | yes |
| `same_md5` | boolean | yes |
| `same_sha512` | boolean | yes |
| `same_text_hash` | boolean | yes |
| `title_jaccard` | number | yes |

### DuplicateScanStatusResponse

DuplicateScanStatusResponse is the sweep status block of the pair list: idle when no sweep is live, queued or running otherwise, with the live batch id (empty when idle) and the completion time of the latest completed sweep (null when none completed yet).

| Field | Type | Required |
|---|---|---|
| `batch_id` | string | yes |
| `last_completed_at` | string (date-time) (nullable) | yes |
| `state` | string | yes |

### DuplicatesConfigResponse

DuplicatesConfigResponse is the duplicates section's API view.

| Field | Type | Required |
|---|---|---|
| `enabled` | boolean | yes |
| `interval` | number | yes |
| `threshold` | number | yes |
| `time` | string | yes |

### EndpointStatus

EndpointStatus reports how the provider's model-list probe ended: URL is the probed address, Status one of ok, unauthorized, not_found, redirected, unreachable or invalid_response, and Detail a short classification that never carries the response body.

| Field | Type | Required |
|---|---|---|
| `detail` | string | no |
| `status` | string | yes |
| `url` | string | yes |

### EngineEntry

EngineEntry is one selectable engine for the setup UI: its value and display label.

| Field | Type | Required |
|---|---|---|
| `label` | string | yes |
| `value` | string | yes |

### EnricherConfigResponse

EnricherConfigResponse is the enricher section's API view.

| Field | Type | Required |
|---|---|---|
| `contentanalyzer` | [ContentAnalyzerResponse](#contentanalyzerresponse) | yes |
| `tag_adjudicator` | [TagAdjudicatorConfigResponse](#tagadjudicatorconfigresponse) | yes |
| `tag_audit` | [TagAuditConfigResponse](#tagauditconfigresponse) | yes |
| `tag_lexical_gate` | [TagLexicalGateConfigResponse](#taglexicalgateconfigresponse) | yes |
| `tag_maintenance` | [TagMaintenanceConfigResponse](#tagmaintenanceconfigresponse) | yes |
| `tag_measure` | [TagMeasureConfigResponse](#tagmeasureconfigresponse) | yes |
| `tag_quality` | [TagQualityConfigResponse](#tagqualityconfigresponse) | yes |
| `tag_reconcile` | [TagReconcileConfigResponse](#tagreconcileconfigresponse) | yes |
| `tagmatcher` | [TagMatcherResponse](#tagmatcherresponse) | yes |
| `textreducer` | [TextReducerResponse](#textreducerresponse) | yes |
| `workers` | integer | yes |

### ExternalTool

ExternalTool is one external capability's readiness report for the UI: the engine, its category, the command looked up, whether it is on PATH, and the install hints per platform. OCR engines carry their configured languages with per-language hints and their companion binaries.

| Field | Type | Required |
|---|---|---|
| `available` | boolean | yes |
| `category` | string | yes |
| `command` | string | yes |
| `companions` | array of [CompanionTool](#companiontool) | no |
| `engine` | string | yes |
| `install_hints` | object (nullable) | yes |
| `lang_hints` | array of [LangHint](#langhint) | no |
| `languages` | array of string | no |
| `purpose` | string | no |

### FTSDocumentResponse

FTSDocumentResponse is a full-text search hit: the document view plus the tsvector rank, snippet and the stored text.

| Field | Type | Required |
|---|---|---|
| `char_count` | integer | yes |
| `created_at` | string | yes |
| `document_type_id` | integer | no |
| `document_type_name` | string | no |
| `file_size` | integer | yes |
| `has_thumbnail` | boolean | yes |
| `id` | string | yes |
| `language` | string | yes |
| `md5_checksum` | string | yes |
| `modified_at` | string | yes |
| `page_count` | integer | yes |
| `people` | array of [PersonResponse](#personresponse) | no |
| `rank` | number | yes |
| `sha512_checksum` | string | yes |
| `snippet` | string | yes |
| `tags` | array of [TagResponse](#tagresponse) | no |
| `text_content` | string | yes |
| `title` | string | yes |
| `word_count` | integer | yes |

### FailedTaskSummary

FailedTaskSummary is one failed environment unit: a migration task, or a direct asset download that carries no task id.

| Field | Type | Required |
|---|---|---|
| `error` | string | yes |
| `lang` | string | no |
| `op` | string | yes |
| `task_id` | string | yes |

### FallbackConfigResponse

FallbackConfigResponse is one fallback's API view.

| Field | Type | Required |
|---|---|---|
| `enabled` | boolean | yes |
| `llm` | [LlmConfigResponse](#llmconfigresponse) | yes |

### FileSizeRange

FileSizeRange is one size bound pair in bytes, each side optional.

| Field | Type | Required |
|---|---|---|
| `max` | integer (nullable) | yes |
| `min` | integer (nullable) | yes |

### FilledField

FilledField names one field the lookup filled and the source that supplied it.

| Field | Type | Required |
|---|---|---|
| `field` | string | yes |
| `source` | string | yes |

### Filter

Filter is the structured search request: the optional free-text query, tag and people filters, document type and language, date and size bounds, sorting and paging, and the missing-state flags (documents with no language, no type, or no tags at all).

| Field | Type | Required |
|---|---|---|
| `date_created` | [DateRange](#daterange) (nullable) | yes |
| `date_modified` | [DateRange](#daterange) (nullable) | yes |
| `document_type` | string | yes |
| `file_size` | [FileSizeRange](#filesizerange) (nullable) | yes |
| `language` | string | yes |
| `limit` | integer | yes |
| `missing_language` | boolean | yes |
| `missing_type` | boolean | yes |
| `offset` | integer | yes |
| `people` | array of [PersonFilter](#personfilter) (nullable) | yes |
| `query` | string | yes |
| `sort_by` | string | yes |
| `sort_order` | string | yes |
| `tags` | array of string (nullable) | yes |
| `untagged` | boolean | yes |

### FoldTagRequest

FoldTagRequest is the body of POST /api/v1/tags/fold: the name that folds away and the canonical value it folds onto.

| Field | Type | Required |
|---|---|---|
| `alias` | string | yes |
| `canonical` | string | yes |

### HealthResponse

HealthResponse is the liveness probe payload.

| Field | Type | Required |
|---|---|---|
| `status` | string | yes |
| `time` | string | yes |
| `version` | string | yes |

### HugotResponse

HugotResponse is the embedding-model section's API view.

| Field | Type | Required |
|---|---|---|
| `backend` | string | yes |
| `intra_op_threads` | integer | yes |
| `model` | string | yes |

### KnowledgeBaseConfigResponse

KnowledgeBaseConfigResponse is the knowledge base section's API view.

| Field | Type | Required |
|---|---|---|
| `sources` | array of string (nullable) | yes |

### LangHint

LangHint is one OCR language's install hints per platform.

| Field | Type | Required |
|---|---|---|
| `install_hints` | object (nullable) | yes |
| `language` | string | yes |

### LanguageDetectionConfigResponse

LanguageDetectionConfigResponse is the pre-OCR vision language detection section's API view; the llm model must be cataloged with image input, or every detection fails and OCR falls back to the full list.

| Field | Type | Required |
|---|---|---|
| `enabled` | boolean | yes |
| `llm` | [LlmEndpointResponse](#llmendpointresponse) | yes |
| `max_retries` | integer | yes |
| `timeout` | integer | yes |

### ListBatchesResponse

ListBatchesResponse wraps the batch items.

| Field | Type | Required |
|---|---|---|
| `batches` | array of [BatchItem](#batchitem) (nullable) | yes |

### ListTasksResponse

ListTasksResponse is one batch's task list, optionally with its overview.

| Field | Type | Required |
|---|---|---|
| `batch_id` | string | no |
| `summary` | [BatchItem](#batchitem) | no |
| `tasks` | array of [TaskResponse](#taskresponse) (nullable) | yes |

### LlmConfigResponse

LlmConfigResponse is one LLM endpoint's API view, without the token.

| Field | Type | Required |
|---|---|---|
| `adapter` | string | yes |
| `model` | string | yes |
| `provider` | string | yes |
| `reasoning` | boolean | yes |
| `request_delay` | number | yes |
| `temperature` | number | yes |
| `token` | string | no |

### LlmEndpointResponse

LlmEndpointResponse is the reduced LLM endpoint view the judged roles and language detection share: adapter, provider, model, token and request delay, without the analyzer's temperature and reasoning.

| Field | Type | Required |
|---|---|---|
| `adapter` | string | yes |
| `model` | string | yes |
| `provider` | string | yes |
| `request_delay` | number | yes |
| `token` | string | no |

### LlmModelEntry

LlmModelEntry is one model in the UI's model catalog view.

| Field | Type | Required |
|---|---|---|
| `capabilities` | object | yes |
| `id` | string | yes |

### LlmModelsResponse

LlmModelsResponse is the model catalog as the config UI shows it.

| Field | Type | Required |
|---|---|---|
| `adapters` | object (nullable) | yes |
| `providers` | object (nullable) | yes |

### LoggingConfigResponse

LoggingConfigResponse is the API view of the log rotation.

| Field | Type | Required |
|---|---|---|
| `compress` | boolean | yes |
| `max_age` | integer | yes |
| `max_backups` | integer | yes |
| `max_size` | integer | yes |

### MimeInfo

MimeInfo describes one supported format: its canonical MIME type, the canonical file extension, and the short label shown in the UI.

| Field | Type | Required |
|---|---|---|
| `extension` | string | yes |
| `label` | string | yes |
| `mime_type` | string | yes |

### MirrorConfigResponse

MirrorConfigResponse is the mirror section's API view.

| Field | Type | Required |
|---|---|---|
| `enabled` | boolean | yes |
| `interval` | number | yes |
| `path` | string | yes |
| `time` | string | yes |

### ModelFields

ModelFields is the model form's suggestion set: every key is the ModelInput JSON name of the same field, and a present key means a source reported it. The two reasoning request fields come from the embedded default catalog only.

| Field | Type | Required |
|---|---|---|
| `disable_reasoning` | boolean | no |
| `display_name` | string | no |
| `image_media_types` | array of string | no |
| `max_input_tokens` | integer | no |
| `max_output_tokens` | integer | no |
| `reasoning_effort_field` | string | no |
| `reasoning_efforts` | array of string | no |
| `reasoning_toggle` | [ReasoningToggle](#reasoningtoggle) | no |
| `supports_prompt_caching` | boolean | no |
| `supports_structured_output` | boolean | no |
| `supports_temperature` | boolean | no |
| `supports_vision` | boolean | no |
| `uses_max_completion_tokens` | boolean | no |
| `uses_responses_endpoint` | boolean | no |

### ModelInput

ModelInput is a model's editable catalog fields, mirroring the on-disk entry: its key (provider and model id), display name, token limits, capability flags, and the optional vendor reasoning request shape.

| Field | Type | Required |
|---|---|---|
| `disable_reasoning` | boolean | no |
| `display_name` | string | no |
| `image_media_types` | array of string | no |
| `max_input_tokens` | integer | no |
| `max_output_tokens` | integer | no |
| `model_id` | string | yes |
| `provider` | string | yes |
| `reasoning_effort_field` | string | no |
| `reasoning_efforts` | array of string | no |
| `reasoning_toggle` | [ReasoningToggle](#reasoningtoggle) | no |
| `supports_prompt_caching` | boolean | no |
| `supports_structured_output` | boolean | no |
| `supports_temperature` | boolean | no |
| `supports_vision` | boolean | no |
| `uses_max_completion_tokens` | boolean | no |
| `uses_responses_endpoint` | boolean | no |

### ModelRef

ModelRef is one model id the provider's endpoint listed, with its display name when the endpoint does publish one.

| Field | Type | Required |
|---|---|---|
| `display_name` | string | no |
| `id` | string | yes |

### OCRResponse

OCRResponse is the OCR section's API view.

| Field | Type | Required |
|---|---|---|
| `data_dir` | string | yes |
| `engine` | string | yes |
| `language_detection` | [LanguageDetectionConfigResponse](#languagedetectionconfigresponse) | yes |
| `languages` | array of string (nullable) | yes |
| `ocr_workers` | integer | yes |
| `timeout` | integer | yes |

### OriginalTypeStat

OriginalTypeStat is one file-type bucket of the storage usage.

| Field | Type | Required |
|---|---|---|
| `count` | integer | yes |
| `original_type` | string | yes |
| `total_bytes` | integer | yes |

### PdfOptimizerResponse

PdfOptimizerResponse is the optimizer section's API view.

| Field | Type | Required |
|---|---|---|
| `engine` | string | yes |
| `fallback` | string | yes |
| `timeout` | integer | yes |

### PeopleTypeResponse

PeopleTypeResponse is a people type as the API shows it.

| Field | Type | Required |
|---|---|---|
| `description` | string | yes |
| `id` | integer | yes |
| `name` | string | yes |

### PersonFilter

PersonFilter is one person clause: a name and, optionally, the person type.

| Field | Type | Required |
|---|---|---|
| `name` | string | yes |
| `type` | string | yes |

### PersonListResponse

PersonListResponse is one page of people.

| Field | Type | Required |
|---|---|---|
| `results` | array of [PersonResponse](#personresponse) (nullable) | yes |
| `total` | integer | yes |

### PersonResponse

PersonResponse is a person as attached to a document, including the type's display fields.

| Field | Type | Required |
|---|---|---|
| `document_count` | integer | yes |
| `id` | integer | yes |
| `name` | string | yes |
| `name_native` | string | no |
| `person_type_description` | string | yes |
| `person_type_id` | integer | yes |
| `person_type_name` | string | yes |

### PollingConfigResponse

PollingConfigResponse is the polling section's API view.

| Field | Type | Required |
|---|---|---|
| `enabled` | boolean | yes |
| `interval` | integer | yes |
| `windows` | array of [PollingWindowResponse](#pollingwindowresponse) (nullable) | yes |

### PollingWindowResponse

PollingWindowResponse is one polling window.

| Field | Type | Required |
|---|---|---|
| `end` | string | yes |
| `start` | string | yes |

### ProcessingHealth

ProcessingHealth is the dashboard's processing health: last-week counts, average duration, and the batch and tool health.

| Field | Type | Required |
|---|---|---|
| `avg_duration_ms` | integer | yes |
| `completed_last_7d` | integer | yes |
| `failed_last_7d` | integer | yes |
| `missing_tools` | integer | yes |
| `orphaned_batches` | integer | yes |

### ProviderCandidate

ProviderCandidate is one plausible models.dev provider when the request matched several; the editor repeats the lookup with ModelsDevProvider set to the chosen id.

| Field | Type | Required |
|---|---|---|
| `models_dev_provider` | string | yes |
| `name` | string | yes |

### ProviderInput

ProviderInput is a provider's editable catalog fields: the name (its key), the adapter kind, the endpoint base URL, and the optional session header the provider expects its client session identifier in.

| Field | Type | Required |
|---|---|---|
| `adapter` | string | yes |
| `official_url` | string | yes |
| `provider` | string | yes |
| `session_header` | string | no |

### ProviderSuggestion

ProviderSuggestion is what the provider form takes from models.dev: the endpoint base of the protocol the adapter speaks, and the adapter when the current one cannot work.

| Field | Type | Required |
|---|---|---|
| `adapter` | string | no |
| `official_url` | string | no |

### ProvisionalTagCountsResponse

ProvisionalTagCountsResponse is the review queue's counts without a page: the filtered total for the badge, the queue-level pending identity count that drives the reevaluation affordance, plus the optional per-state facet counts that the Review state menu reads.

| Field | Type | Required |
|---|---|---|
| `pending_identity_total` | integer | yes |
| `state_facets` | object | no |
| `total` | integer | yes |

### ProvisionalTagListResponse

ProvisionalTagListResponse is one page of provisional tags: the filtered total for the review queue's pager, the queue-level pending identity count that decides the reevaluation affordance, and also the canonical review-state values the filter accepts, plus the optional per-state facet counts that the review menu reads.

| Field | Type | Required |
|---|---|---|
| `pending_identity_total` | integer | yes |
| `results` | array of [ProvisionalTagResponse](#provisionaltagresponse) (nullable) | yes |
| `state_facets` | object | no |
| `state_values` | array of string (nullable) | yes |
| `total` | integer | yes |

### ProvisionalTagResponse

ProvisionalTagResponse describes a tag awaiting review, with its latest verdict and what keeps it provisional. AcceptedAt is set whenever an operator acceptance is stamped: the waiver is durable, so a later verdict never re-opens the deferral it waived. FloorReached marks a demoted value whose current verdict defers, whose live mass has reached the recurrence floor, and that no identity or composition hold withholds, so the queue offers the recovery actions. NeedsDecision marks an unaccepted deferral that is not demoted and that no identity hold or composition action blocks — the bare deferral the queue offers the accept action for. CriteriaDisagreement carries the current verdict's non-admission reason beside an acceptance, so the queue can show that the operator decision outranks the fresh judgment. IdentityFoldClass carries the judge's fold-relation class behind the identity hold, empty when the hold has none or predates it. IdentityPairPartner, IdentityPairRelation and IdentityPairCanonical carry the latest decided same-intent pair under the current rule set — the partner label, the judged relation and, for a same_concept pair, the canonical winner label. The first two are empty when the name has no decided pair; the canonical is also empty when the relation is not same_concept or is a tie.

| Field | Type | Required |
|---|---|---|
| `accepted_at` | string (date-time) | no |
| `composition_action` | string | no |
| `composition_hold` | string | no |
| `composition_parts` | array of string | no |
| `composition_reason` | string | no |
| `compound` | boolean | no |
| `created_at` | string (date-time) | yes |
| `criteria_disagreement` | string | no |
| `demoted_at` | string (date-time) | no |
| `demoted_reason` | string | no |
| `document_count` | integer | yes |
| `floor_reached` | boolean | no |
| `id` | integer | yes |
| `identity_fold_class` | string | no |
| `identity_hold` | string | no |
| `identity_pair_canonical` | string | no |
| `identity_pair_partner` | string | no |
| `identity_pair_relation` | string | no |
| `name` | string | yes |
| `needs_decision` | boolean | no |
| `pending_identity` | integer | yes |
| `standing_source` | string | no |
| `verdict` | [TagQualityVerdictInfo](#tagqualityverdictinfo) (nullable) | yes |

### ReasoningToggle

ReasoningToggle names the request field that switches a model's reasoning on and off, as a dot-separated path, and the value each state takes; On and Off are a string or a boolean.

| Field | Type | Required |
|---|---|---|
| `field` | string | yes |
| `off` | object (nullable) | yes |
| `on` | object (nullable) | yes |

### ReclaimConfigResponse

ReclaimConfigResponse is the reclaim section's API view.

| Field | Type | Required |
|---|---|---|
| `enabled` | boolean | yes |
| `max_retries` | integer | yes |
| `stale_task_after` | integer | yes |

### RejudgeTagRequest

RejudgeTagRequest is the body of POST /api/v1/tags/{id}/rejudge: which judge to re-run.

| Field | Type | Required |
|---|---|---|
| `scope` | string | yes |

### RemoveDocumentPeopleRequest

RemoveDocumentPeopleRequest removes one person-role assignment.

| Field | Type | Required |
|---|---|---|
| `people_id` | integer | yes |
| `people_type_id` | integer | yes |

### RemoveDocumentTagRequest

RemoveDocumentTagRequest removes one tag by id.

| Field | Type | Required |
|---|---|---|
| `tag_id` | integer | yes |

### ReviewQueues

ReviewQueues is the dashboard's review-queue counts: open duplicate pairs, provisional tags awaiting review, quarantined orphaned and errored files, and soft-deleted documents in the trash. The editor-only queues are zero for viewer requests.

| Field | Type | Required |
|---|---|---|
| `duplicates_open_pairs` | integer | yes |
| `errored_files` | integer | yes |
| `orphaned_files` | integer | yes |
| `provisional_tags` | integer | yes |
| `trash` | integer | yes |

### RunningTasksResponse

RunningTasksResponse lists the currently processing tasks.

| Field | Type | Required |
|---|---|---|
| `count` | integer | yes |
| `tasks` | array of [TaskResponse](#taskresponse) (nullable) | yes |

### SavedSearchResponse

SavedSearchResponse is one saved search as the API shows it.

| Field | Type | Required |
|---|---|---|
| `created_at` | string (date-time) | yes |
| `filter` | any JSON | yes |
| `id` | integer | yes |
| `name` | string | yes |

### SearchResponse

SearchResponse is one page of search hits.

| Field | Type | Required |
|---|---|---|
| `results` | array of [FTSDocumentResponse](#ftsdocumentresponse) (nullable) | yes |
| `total` | integer | yes |

### ServerConfigResponse

ServerConfigResponse is the server section's API view.

| Field | Type | Required |
|---|---|---|
| `auth_enabled` | boolean | yes |
| `host` | string | yes |
| `max_batch_delete` | integer | yes |
| `max_concurrent_batches` | integer | yes |
| `max_download_files` | integer | yes |
| `max_download_size_mb` | integer | yes |
| `max_upload_size` | integer | yes |
| `port` | integer | yes |
| `rate_limit_burst` | integer | yes |
| `rate_limit_rps` | number | yes |

### SiblingListResponse

SiblingListResponse is the latest measurement run's containment readings with the run identity they came from; Absent marks the zero-data state where no measurement run exists yet.

| Field | Type | Required |
|---|---|---|
| `absent` | boolean | yes |
| `results` | array of [SiblingReadingResponse](#siblingreadingresponse) (nullable) | yes |
| `run_id` | string | no |
| `snapshot_at` | string (date-time) | no |
| `total` | integer | yes |

### SiblingReadingResponse

SiblingReadingResponse is one near-contained tag pair, A holding nearly all of B's documents: containment is the fraction of B's live documents that A also holds, and the masses are those live document counts.

| Field | Type | Required |
|---|---|---|
| `a` | string | yes |
| `b` | string | yes |
| `containment` | number | yes |
| `gray` | boolean | yes |
| `mass_a` | integer | yes |
| `mass_b` | integer | yes |

### SplitRuleListResponse

SplitRuleListResponse is one page of standing operator split rules.

| Field | Type | Required |
|---|---|---|
| `results` | array of [SplitRuleResponse](#splitruleresponse) (nullable) | yes |
| `total` | integer | yes |

### SplitRuleResponse

SplitRuleResponse is one standing operator split rule: the compound future emissions replace and the parts applied in its place.

| Field | Type | Required |
|---|---|---|
| `candidate` | string | yes |
| `created_at` | string (date-time) | yes |
| `parts` | array of string (nullable) | yes |

### SplitTagRequest

SplitTagRequest is the body of POST /api/v1/tags/split: the tag to replace and the components that replace it.

| Field | Type | Required |
|---|---|---|
| `name` | string | yes |
| `parts` | array of string (nullable) | yes |

### StorageConfigResponse

StorageConfigResponse is the storage section's API view.

| Field | Type | Required |
|---|---|---|
| `consumption_dir` | string | yes |
| `migration_mode` | string | yes |
| `storage_dir` | string | yes |
| `trash` | [TrashConfigResponse](#trashconfigresponse) | yes |

### StorageTrendPoint

StorageTrendPoint is one day of the storage usage trend: documents and bytes that day, plus the running total.

| Field | Type | Required |
|---|---|---|
| `cumulative_bytes` | integer | yes |
| `daily_bytes` | integer | yes |
| `daily_count` | integer | yes |
| `date` | string | yes |

### TagAdjudicatorConfigResponse

TagAdjudicatorConfigResponse is the adjudicator section's API view.

| Field | Type | Required |
|---|---|---|
| `enabled` | boolean | yes |
| `llm` | [LlmEndpointResponse](#llmendpointresponse) | yes |
| `max_retries` | integer | yes |
| `timeout` | integer | yes |

### TagAliasResponse

TagAliasResponse is one recorded alias of a tag: the alternate spelling of a name, and whether the startup seeder owns it. Seeded ownership keeps the removal action off the shipped inventory, since reseeding would restore it.

| Field | Type | Required |
|---|---|---|
| `name` | string | yes |
| `seeded` | boolean | yes |

### TagAuditConfigResponse

TagAuditConfigResponse is the coverage audit section's API view.

| Field | Type | Required |
|---|---|---|
| `enabled` | boolean | yes |
| `interval` | number | yes |
| `sample_size` | integer | yes |
| `time` | string | yes |

### TagCreateResponse

TagCreateResponse is the outcome of creating one name: a name carrying a recorded operator split rule is replaced by its parts, so a single request can carry several results.

| Field | Type | Required |
|---|---|---|
| `results` | array of [TagCreateResult](#tagcreateresult) (nullable) | yes |

### TagCreateResult

TagCreateResult is one outcome of a create request: the name the store resolved, its id when a row exists, and the outcome — created, conflict, invalid, apply, or alias.

| Field | Type | Required |
|---|---|---|
| `id` | integer | yes |
| `name` | string | yes |
| `status` | string | yes |

### TagLexicalGateConfigResponse

TagLexicalGateConfigResponse is the lexical gate section's API view: active while the adjudicator is enabled, with no toggle of its own.

| Field | Type | Required |
|---|---|---|
| `llm` | [LlmEndpointResponse](#llmendpointresponse) | yes |
| `max_retries` | integer | yes |
| `timeout` | integer | yes |

### TagListResponse

TagListResponse is one page of the tag listing.

| Field | Type | Required |
|---|---|---|
| `results` | array of [TagResponse](#tagresponse) (nullable) | yes |
| `total` | integer | yes |

### TagMaintenanceConfigResponse

TagMaintenanceConfigResponse is the maintenance routine section's API view.

| Field | Type | Required |
|---|---|---|
| `enabled` | boolean | yes |
| `interval` | number | yes |
| `time` | string | yes |

### TagMatcherResponse

TagMatcherResponse is the matcher section's API view.

| Field | Type | Required |
|---|---|---|
| `chunk_size` | integer | yes |
| `hugot` | [HugotResponse](#hugotresponse) | yes |
| `reduce_target_words` | integer | yes |
| `timeout` | integer | yes |
| `top_n` | integer | yes |

### TagMeasureConfigResponse

TagMeasureConfigResponse is the measure section's API view: the retention bound only.

| Field | Type | Required |
|---|---|---|
| `keep_runs` | integer | yes |

### TagQualityConfigResponse

TagQualityConfigResponse is the quality judge's API view.

| Field | Type | Required |
|---|---|---|
| `enabled` | boolean | yes |
| `llm` | [LlmEndpointResponse](#llmendpointresponse) | yes |
| `max_retries` | integer | yes |
| `timeout` | integer | yes |

### TagQualityCriteriaView

TagQualityCriteriaView is the API view of the judge's rubric answers; a nil answer had no signal in the stored payload. CompositionKept mirrors the stored shape: nil on an ordinary row and true on a row the composition gate decided to keep, which carries no dimension key.

| Field | Type | Required |
|---|---|---|
| `atomic` | boolean (nullable) | yes |
| `composition_keep` | boolean (nullable) | yes |
| `defer` | boolean (nullable) | yes |
| `dimension` | boolean (nullable) | yes |
| `not_form_genre` | boolean (nullable) | yes |
| `person_class` | string (nullable) | yes |
| `subject_matter` | boolean (nullable) | yes |

### TagQualityVerdictInfo

TagQualityVerdictInfo is the latest recorded quality verdict for a provisional tag: the stored pass flag, the admission class the pinned rules derive from the stored rubric answers, its criteria (nil when unjudged) and the model.

| Field | Type | Required |
|---|---|---|
| `criteria` | [TagQualityCriteriaView](#tagqualitycriteriaview) (nullable) | yes |
| `model` | string | no |
| `outcome` | string | no |
| `pass` | boolean | yes |
| `verdict_at` | string (date-time) | yes |

### TagReconcileConfigResponse

TagReconcileConfigResponse is the reconcile section's API view.

| Field | Type | Required |
|---|---|---|
| `dead_tag_grace_days` | integer | yes |
| `demotion_grace_days` | integer | yes |
| `enabled` | boolean | yes |
| `interval` | number | yes |
| `max_rejudge` | integer | yes |
| `max_retag` | integer | yes |
| `provisional_grace_days` | integer | yes |
| `reask_defer_days` | integer | yes |
| `recurrence_floor` | integer | yes |
| `report_only` | boolean | yes |
| `retention_days` | integer | yes |
| `time` | string | yes |

### TagReconcileReportResponse

TagReconcileReportResponse points at the task whose result holds the reconcile report.

| Field | Type | Required |
|---|---|---|
| `completed_at` | string | yes |
| `result` | any JSON | yes |
| `task_id` | string | yes |

### TagResponse

TagResponse carries a tag on the vocabulary and document surfaces: the vocabulary listing fills both DocumentCount — every assignment, trashed documents included — and Promoted, while Seeded marks the operator-owned inventory the demote action must leave alone, while Compound marks the composition shape the split actions gate on. The vocabulary listing also fills Aliases and, when the listing is name-searched, the MatchedAlias that the search text matched anywhere in the name; document surfaces leave both empty.

| Field | Type | Required |
|---|---|---|
| `aliases` | array of [TagAliasResponse](#tagaliasresponse) | no |
| `compound` | boolean | no |
| `created_at` | string (date-time) | no |
| `criteria_disagreement` | string | no |
| `document_count` | integer | yes |
| `id` | integer | yes |
| `matched_alias` | string | no |
| `name` | string | yes |
| `promoted` | boolean | yes |
| `seeded` | boolean | yes |
| `standing_source` | string | no |

### TaskProgressResponse

TaskProgressResponse is the persisted progress snapshot of a task.

| Field | Type | Required |
|---|---|---|
| `detail` | string | no |
| `pct` | number | no |
| `step` | string | yes |
| `updated_at` | string | yes |

### TaskResponse

TaskResponse is one task as the API shows it: identity, status, the payload's file name and document id, the label, the progress snapshot, and the result once done.

| Field | Type | Required |
|---|---|---|
| `batch_id` | string | yes |
| `completed_at` | string (nullable) | yes |
| `created_at` | string | yes |
| `error` | string (nullable) | yes |
| `file_name` | string | yes |
| `label` | string | yes |
| `payload_doc_id` | string | yes |
| `progress` | [TaskProgressResponse](#taskprogressresponse) | no |
| `result` | any JSON | no |
| `started_at` | string (nullable) | yes |
| `status` | string | yes |
| `task_id` | string | yes |
| `task_type` | string | yes |

### TextExtractorResponse

TextExtractorResponse is the extractor section's API view.

| Field | Type | Required |
|---|---|---|
| `engine` | string | yes |
| `timeout` | integer | yes |

### TextReducerResponse

TextReducerResponse is the reducer section's API view.

| Field | Type | Required |
|---|---|---|
| `engine` | string | yes |
| `target_words` | integer | yes |
| `timeout` | integer | yes |

### ThumbnailConfigResponse

ThumbnailConfigResponse is the thumbnail section's API view.

| Field | Type | Required |
|---|---|---|
| `backfill_interval` | number | yes |
| `backfill_time` | string | yes |
| `dpi` | integer | yes |
| `enabled` | boolean | yes |
| `engine` | string | yes |
| `max_width` | integer | yes |
| `quality` | integer | yes |
| `timeout` | integer | yes |
| `workers` | integer | yes |

### TrashConfigResponse

TrashConfigResponse is the trash section's API view.

| Field | Type | Required |
|---|---|---|
| `retention_days` | integer | yes |

### TrashDocumentResponse

TrashDocumentResponse is one trashed document as the API shows it.

| Field | Type | Required |
|---|---|---|
| `created_at` | string (date-time) | yes |
| `deleted_at` | string (date-time) | yes |
| `document_id` | string | yes |
| `file_size` | integer | yes |
| `id` | integer | yes |
| `language` | string | yes |
| `original_type` | string | yes |
| `page_count` | integer | yes |
| `title` | string | yes |

### TrashListResponse

TrashListResponse is one page of the trash listing.

| Field | Type | Required |
|---|---|---|
| `documents` | array of [TrashDocumentResponse](#trashdocumentresponse) (nullable) | yes |
| `limit` | integer | yes |
| `offset` | integer | yes |
| `total` | integer | yes |

### TrashRestoreResponse

TrashRestoreResponse reports a bulk trash restore.

| Field | Type | Required |
|---|---|---|
| `failed` | array of [BatchDeleteError](#batchdeleteerror) | no |
| `restored` | integer | yes |

### UpdateDocumentTypeRequest

UpdateDocumentTypeRequest is the body of a document type update.

| Field | Type | Required |
|---|---|---|
| `description` | string | yes |
| `name` | string | yes |

### UpdatePeopleTypeRequest

UpdatePeopleTypeRequest is the body of a people type update.

| Field | Type | Required |
|---|---|---|
| `description` | string | yes |
| `name` | string | yes |

### UpdatePersonRequest

UpdatePersonRequest is the body of a person update.

| Field | Type | Required |
|---|---|---|
| `name` | string | yes |
| `name_native` | string | yes |

### UpdateTagRequest

UpdateTagRequest is the body of a tag rename.

| Field | Type | Required |
|---|---|---|
| `name` | string | yes |

### UpdateUserRequest

UpdateUserRequest is the body of a user update; an empty password keeps the current one.

| Field | Type | Required |
|---|---|---|
| `password` | string | no |
| `role` | string | no |
| `username` | string | yes |

### UserListResponse

UserListResponse is one page of users.

| Field | Type | Required |
|---|---|---|
| `total` | integer | yes |
| `users` | array of [UserResponse](#userresponse) (nullable) | yes |

### UserResponse

UserResponse is a user as the API shows it: no hash, but the API key's existence, prefix and creation time.

| Field | Type | Required |
|---|---|---|
| `api_key_created_at` | string | no |
| `api_key_prefix` | string | no |
| `created_at` | string | yes |
| `has_api_key` | boolean | yes |
| `id` | integer | yes |
| `role` | string | yes |
| `username` | string | yes |

### loginRequest

| Field | Type | Required |
|---|---|---|
| `password` | string | yes |
| `username` | string | yes |

### loginResponse

| Field | Type | Required |
|---|---|---|
| `token` | string | yes |
| `user` | [UserResponse](#userresponse) | yes |

