# Tag consolidation

Consolidation maps every emitted tag name onto the existing vocabulary before anything is
saved: spelling and casing variants collapse onto their canonical form, synonyms are
recognized, and genuinely new concepts are born as new tags. This guide documents the
subsystem as it operates — the identity machinery, the opt-in LLM adjudication, the
quality gate, quarantine and promotion, aliases, and the scheduled reconciliation that
heals older damage. The normative rules these mechanics enforce live in the specs:
[canonical form](../specs/tags/canonical-form.md) and the
[definition](../specs/tags/definition.md).

The principle throughout: **creation is the default; replacement requires positive
evidence of concept identity.** A wrongly kept tag is a visible duplicate; a wrongly
replaced tag silently and permanently erases a concept from the vocabulary. Every failure,
ambiguity, or outage defaults to _keep_.

## 1. Orientation

Consolidation runs at the end of enrichment, after the LLM emits tags. The seam is
deliberate: **the matcher daemon only ranks** — it embeds the emitted names and returns
candidates with scores — and **the enricher owns the identity decision**. That split lets
the pipeline (and everything built on it: adjudication, reconciliation) live in non-CGo
packages that run in both binaries, while the CGo-gated model stays in the daemon (see
[ADR 0004](../../adr/0004-matcher-is-operator-owned.md)).

| Package                   | Role                                                                                                                                                                                                 |
| ------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `internal/tags`           | canonical-form identity mechanics: house form (M1), lemma/stem signatures (M2, evidence only), key equality (M3), tie-break (M4), variant classes (M8), alias/evidence types, deterministic planning, pinned candidate generation (identity + band subjects) |
| `internal/tags/admission` | admission seams: alias lookup, identity planning, judge/adjudicator orchestration, tag-quality gating, plan application                                                                              |
| `internal/enrichment`     | coordinator: runs the pipeline and calls the admission seams                                                                                                                                         |
| `internal/tags/reconcile` | scheduled re-adjudication + log bootstrap parser                                                                                                                                                     |
| `internal/tags/curation`  | tag vocabulary services: tag CRUD, alias disposition, identity-run enqueue                                                                                                                           |
| `internal/matcher`        | the daemon (`Rank`, embedding store) and the RPC client                                                                                                                                              |

Two deployments share the `matcher.Matcher` interface: the in-process `*Hugot` (kushim,
CGo) and `*matcher.MatcherClient` (edub, Unix-socket RPC to `kushim hugot`). Any
interface change must update both plus the test doubles.

## 2. Identity resolution

Per enrichment, after the LLM emits its tags:

1. Emitted names are canonicalized (`textnorm.NormalizeTag`: NFKC, lowercase,
   accent-folded; `+`, `#`, `.`, digits, and non-Latin scripts preserved — `c++` is one
   token). The same normalizer runs at the tag-service save chokepoints, so store names
   are always canonical and identity is exact string equality.
2. Typed tags are gated by the model's own `category`: `form_genre`, `person`, and `work`
   emissions are dropped, and `place` emissions survive only as countries or continents —
   every drop is logged as `tags[facet]: drop …`. `topic`/`other` and untyped emissions
   pass through. `FilterTags` then drops deterministic garbage, and a decomposition pass
   replaces compound tags by their parts (§3).
3. The matcher daemon ranks each name against the tag store and returns up to two
   candidate neighbours with similarity scores, all at or above the **identity-candidate
   floor** (`identity_candidate_similarity`, derived per model — bge-m3 → 0.80). The
   floor selects which stored neighbours reach the identity gate; it is a model-derived
   internal, not a YAML key, and no similarity cutoff ever replaces or keeps a name on
   its own.
4. The enricher resolves identity before any judging. The rules, in order:

| Rule                                                                                                                   | Outcome                                                                                                                                                                                                                                                                                                                 | Catches                                                                                                                                                     |
| ---------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Alias lookup — the name is a `tag_alias` row                                                                           | apply the canonical value                                                                                                                                                                                                                                                                                               | names that already lost a same-intent decision                                                                                                              |
| Key equality (M3) — house form matches a store tag                                                                     | apply the store label                                                                                                                                                                                                                                                                                                   | style variants (`nineteenth century` / `19th century`)                                                                                                      |
| Exact identity with a store tag                                                                                        | apply the store label                                                                                                                                                                                                                                                                                                   | casing, hyphenation, and symbol-form fixes after normalization                                                                                              |
| Flagged fold — a mechanically proposed reduction (M2)                                                                  | judged: relation gate (J0), then base form (J1), fold gate (J2), and conventional form (J5); an unrelated proposal is dropped and the candidate registers as its own value, and the fold applies only when all three fold answers confirm                                                                               | inflections, relational adjectives (`chilean` → `chile`), bounded morphographic variants (`mexican` → `mexico`), conventional forms (`c plus plus` → `c++`) |
| Pinned variant class — an orthographic spelling variant, a literal token permutation, or an exact tokenization variant | mechanical `same`, no judge call: a tokenization pair aliases onto its spaced form, the other classes go to the deterministic tie-break (M4)                                                                                                                                                                            | `decolonisation`/`decolonization`, `military history`/`history military`, `afro american`/`afroamerican`                                                    |
| Any other candidate neighbour — the same-intent gate                                                                   | judged (J3) by a typed relation with a canonical direction (J4): `same_concept` with a separating direction (`query`/`target`) aliases the loser onto the winner (a store label that loses becomes the alias); `near_synonym`, `distinct`, and a `same_concept` tie register both; `uncertain` leaves the claim pending | the residual band and shape-related pairs                                                                                                                   |
| No judge available                                                                                                     | the claim waits: the candidate registers provisionally with a pending identity-evidence row                                                                                                                                                                                                                             | adjudicator disabled or unreachable                                                                                                                         |

Every identity disposition is logged in the kushim (enrichment) log
(`identity[v14]: apply|alias|defer|separate <name> …`; the prefix carries the rule-set
version), so the pipeline's behavior is auditable after the fact and the reconciliation
task can recover history the database never captured.

### 2.1 The mechanical body

The mechanics (`internal/tags/identitynames.go`) are pure and shared by the admin and emission
registration paths ([spec](../specs/tags/canonical-form.md) §3.2):

- **M1 — house form**: word ordinals (`nineteenth century` → `19th century`) and roman
  numerals (`world war ii` → `world war 2`) convert to numeric house style; English
  dictionary words that happen to parse as roman numerals (`mix`, `mid`) are left alone.
  A style rewrite is written directly at registration.
- **M2 — shape signatures and fold proposals**: per-token lemma (golem) and stem
  (snowball) signatures, the plural/lemma fold proposal, the store-anchored derivational
  transforms that reduce relational adjectives onto a noun the store already holds, and
  the bounded morphographic proposal that reaches a single-token store value within two
  edits (two distinct store values in reach make the candidate stand). Evidence only —
  the stemmer's output is never written, and a proposed fold is never applied
  unconfirmed.
- **M3 — key equality**: the identity key is the house form, so style variants collapse
  without judging.
- **M4 — tie-break**: fixed lexical order picks the canonical label among mechanically
  resolved pairs that carry no canonical rule of their own — the orthographic and
  permutation classes; a tokenization pair resolves onto its spaced form instead.
- **M8 — deterministic variant classes**: pinned orthographic spelling variants
  (`-isation`/`-ization`, `-yse`/`-yze`, `-ogue`/`-og`, `-our`/`-or`, per token),
  literal token permutations, and exact tokenization variants (the ordered tokens
  concatenate to the same string, e.g. `afro american`/`afroamerican`) resolve `same`
  with no judge call; orthographic and permutation pairs go to the tie-break, a
  tokenization pair to its spaced form. A near-concatenation that differs by a letter
  stays judged, as do plurals, mixed-language spellings, and morphological or
  function-word inversions.

`IdentityRuleSetVersion` is stamped on every alias row and identity-evidence row; it pins
the mechanical fold proposals, the pair judge's criteria text, the variant-class table,
the birth-time canonical direction, and the split-seam fold source. Bumping it retires
every cached identity verdict at once and re-judges holds under the new stamp, but it never
releases one: every guard reads holds stamp-agnostically — the latest decision of record
per candidate and kind across all stamps — so a hold keeps withholding retention,
demotion, twin, compound and promotion paths until an operator separates the pair or a
newer same-kind verdict supersedes it. Only the re-judge path reads the current stamp,
asking whether the fresh verdict withholds the name. The **relation gate** that screens
fold proposals before the fold judge carries its own stamp, `RelationRuleSetVersion`. It is
an additive precondition: a gate change retires gate verdicts without retiring the fold
verdicts cached under the identity rule set.

- **`PlanDeterministic`** — the admin path's deterministic phase: normalization, M1
  rewrites, alias lookup, key equality, and M2 flagging. It never applies a fold, never
  adjudicates, and never makes an alias; a flagged fold registers provisionally with a
  pending relation-gate row, and other flagged relations with their pending identity
  evidence.
- **`ResolveAliases`** — the single alias resolver: normalizes and dedupes names and
  resolves them to canonical names in one query. It backs registration, suggestions,
  structured search, and the enricher.

### 2.2 Candidate generation and the gate

`tags.EvaluatePolicy(queries, ranked) []PolicyDecision` is a pure function — no
logging, no config, no I/O. Per query it runs: **passthrough** (short slices, no
candidates), **identity** (exact equality with a store tag → replace; the bulk of real
traffic), **band subjects** (everything else: the query keeps its name and the top
candidate is recorded as a gate subject). `tags.PolicyVersion` is the policy version stamped
on stored verdicts — bumping it marks all stored verdicts stale to the reconciler. The
pair judge sees only the two terms of a pair; the similarity that selected the pair is
never part of its prompt.

The gate resolves flagged candidates and band subjects before the persist transaction —
adjudication stays outside it:

- **Folds (J0/J1/J2/J5)** — a fold proposal first passes the relation gate (J0): an
  unrelated pair is dropped and the candidate registers as its own value, so no fold
  evidence or hold exists for it. A related pair reaches one identity-judge call per
  flagged candidate that answers three binary criteria: fold to base form, fold preserves
  denotation, conventional written form. A fold applies only when all three confirm. The
  same call also labels the term's fold-relation class — `relational_adjective`,
  `inflection`, `derivation`, or `none` — persisted beside the three answers and shown in
  the review queue with the hold; it never participates in the fold decision. A
  refused fold whose proposal targeted a live store value is the disjoint-twin risk: the
  birth is held for review — provisional plus an evidence-derived promotion hold that
  blocks inline and sweep promotion until an operator resolves it. An operator separation
  clears the hold and is terminal for its (candidate, anchor) pair: a later rule-set version
  re-judges the fold but cannot re-impose the hold.
- **Same-intent pairs (J3/J4)** — pinned variant classes resolve one intent mechanically;
  the rest go to the pair adjudicator, which answers a typed relation (`same_concept` /
  `near_synonym` / `distinct`) plus a canonical direction (`query` / `target` / `tie`) for
  `same_concept`, or `uncertain` when it cannot decide. Only `same_concept` with a
  separating direction yields the alias disposition; `near_synonym` and `distinct`
  register both labels, a `same_concept` tie records the verdict without folding, and
  `uncertain` records nothing and leaves the pair pending.
- **Dispositions** — `apply` (alias or key equality), `register` (new value), `alias`
  (the losing name becomes a `tag_alias` row; when the loser already exists as a tag its
  assignments are re-pointed, its row is removed, and its own aliases are retargeted — no
  chains), `defer` (gray: registers provisionally for review). A candidate that wins a
  pair against a store label makes the store label the alias (candidate-wins).
- **Pending evidence** — with the adjudicator disabled or unavailable, flagged candidates
  stay provisional and pending rows accumulate in `tag_identity_event`. The identity pass
  (`kushim tagidentity`, enqueued by `POST /api/v1/tags/identity/reevaluate`, a manual
  run, or its own daily schedule) resolves them through the cache.

## 3. Compound decomposition

A compound tag whose parts each name a subject — `russian history`, `philosophy of mind`,
`air fryer repair` — is replaced by its parts before consolidation. Fixed names and set
phrases that name one subject their parts cannot compose (`cold war`, `internet of
things`, `black bloc`) stay whole, and a compound whose key already exists in the store
(names and aliases) is an application: it is skipped before judgment and never split.

- **Detection**: every canonical tag of two to three words in Latin script with at least
  one content part is a candidate (`tags.ClassifyShape` = `ShapeCompound`).
- **Decision**: with the tag adjudicator enabled, the split decision runs two context-free
  judged passes (the `enricher.tag_lexical_gate` model) — a **parts pass**
  (`analyzer.TagPartDimensionVersion`) judges each fold-resolved content word on its own,
  and a **compound pass** (`analyzer.TagSplitVersion`) reads the phrase as a named unit,
  a plain composition, or a phrase with no retrievable dimension — and the two answer sets
  fold into one decision (`tags.DecideComposition`). The parts verdict selects the branch;
  the compound reading disposes within it; a `named_unit` reading over all-dimensional
  parts keeps whole with its parts applied alongside — `named_unit_reconstructible` when
  the reconstructibility reading is firm or gray (or every part is a promoted store
  value), a final keep whose standing the recurrence floor and mass decay decide, and the
  held `relational_keep` otherwise. With the adjudicator
  disabled, only conjunction joints (`and`, `or`, `vs`, `versus`; after normalization `&`
  is stripped) split deterministically; every other compound passes whole.
- **Store-keyed compounds**: a compound already in the store skips judgment only when a
  current-version verdict decides it; one with no verdict, or only a degraded
  `judge_unavailable` keep, re-enters judgment until a verdict exists, and a decided keep
  applies its judged-dimensional parts alongside from the persisted cache on every
  emission, making no model call. A relational keep resting on the promoted-parts proxy
  never settles: it re-enters judgment on every reconciliation run, and only a changed
  decision journals a row — an unchanged keep is tallied as `store_maturity_pending` and
  writes nothing.
- **Operator rules**: both operator split entry points (`POST /api/v1/tags/split` and the review
  surface's split disposition) record the applied components in `tag_operator_split`. On every later
  emission a name carrying a rule is replaced by its recorded components before classification — no
  judge call, no composition evidence row, with the adjudicator disabled too — and the rule outlives
  criteria-version bumps, since it is an operator decision rather than model evidence. The same
  substitution applies to the names the gate derives afterwards — judged split components, a kept
  compound's alongside parts and the composition rows' parts — and to identity folds and aliases that
  land on a ruled name after the gate, so a ruled name cannot be re-born through those paths. Recorded
  components are themselves checked for rules, so a chained rule resolves to its final parts and a
  cyclic rule degrades to the names reached before the cycle repeats. An operator keep
  revokes it; the split-rules revert endpoint (`DELETE /api/v1/tags/split-rules/{name}`) removes it and
  journals the inverse keep, after which the next emission treats the name normally again. Resulting names
  still undergo alias canonicalization. The same substitution guards births that bypass the gate: curation
  expands ruled names before deterministic planning, so operator creates, coverage values, restores and
  split-part creation birth the recorded parts, a ruled keep-flip query re-points its documents onto those
  parts, and alias promotion of a ruled name is refused with the parts instead of creating it.
- **Evidence**: every judged compound appends one `tag_composition_event` verdict row —
  candidate, validated segments, disposition, reason, criteria version, judge model
  (NULL for cached verdicts and the conjunction fallback) — with a matching `tag
split[…]` log line per candidate. The stored-compound sweep journals the same rows with
  a NULL document, so a decided hold binds promotion and a decided keep is skipped at
  emission.
- **Validation**: segments are first fold-resolved onto **promoted** store values through
  the attested seam fold (the generated WordNet pertainym table's adjective→noun pairs in
  sense order; a multi-base part folds only onto its primary-sense base and only while
  that base is live, with the residue routed to the phrase-context fold judge; provisional
  births are not seam anchors) and then pass the hard per-document rules — normalized,
  deduplicated, ≤3 words, ≤64 characters, no person or doc-type token matches, no
  unseeded time designation — and a split must yield between 2 and `MaxCompoundWords` (3)
  valid **segments**; anything else keeps the compound as-is. Emissions are not
  count-capped.
- **Retroactive cleanup**: the scheduled reconciliation task scans the store for every
  stored compound and disposes it through the same composition decision (§8).

The mechanism's normative rules — part derivation, branch selection, dispositions — are
specified in [atomicity](../specs/tags/atomicity.md).

## 4. LLM adjudication (opt-in)

Identity is where similarity alone cannot decide. With
`enricher.tag_adjudicator.enabled: true` (default `false`), the gate resolves proposed
folds and candidate neighbours with LLM calls. Inheritance is resolved at use time:
`Config.ResolvedAdjudicatorLlm()` falls back to the content analyzer's `llm` when the
block's own provider/model are empty, so analyzer model changes keep propagating. The
section's `timeout` (default `20` seconds per HTTP attempt, `0` disables it) and
`max_retries` (default `3`) are its own values — they do not inherit from the analyzer.

- **Folds**: a related relation-gate verdict releases a candidate to one identity call
  answering the three binary canonical-form criteria; the fold applies only when all
  three confirm.
- **Verdicts**: the judge answers a typed relation — `same_concept` (one value → the
  losing name becomes an alias when the canonical direction separates the pair),
  `near_synonym` (broader/narrower → keep), `distinct` (different concepts → keep),
  `uncertain` (nothing recorded; re-asked on the next pass). A `same_concept` answer also
  names the precise term (`query`, `target`, or `tie`); a tie records the verdict without
  folding and never reaches M4.
- **Resolution order per document**: relation-gate cache (`tag_identity_event` at
  `RelationRuleSetVersion`) → identity criteria cache → pair cache → deterministic variant
  class → one batched evidence rank → batched verdict calls. A pair with no parseable
  relation — a missing entry, an unknown relation string, an out-of-range index — is treated
  as missing, never as a rejection; a truncated reply returns the verdicts it did read, and
  only the omitted pairs stay pending.
- **Cache**: every verdict is stored keyed by `(query, target, policy_version)` in
  `tag_verdict_event` (fresh rows carry the judging model; cache-applied rows carry the cached
  verdict's model and are marked non-fresh).
  Decided pairs are also recorded as document-anchored rows so the reconciler's pair view
  stays complete. A partial unique index deduplicates fresh verdicts per pair/version
  across concurrent workers with no in-flight coordination.
- **Terms only**: similarity selects which pairs are judged; it is never an input to the
  verdict.
- **Failure safety**: a retryable failure (transport, generic provider error, empty
  response, deadline expiry) is retried up to the section's `max_retries` (default `3`);
  parse failures, incomplete replies, output-cap hits, credit exhaustion, token-limit,
  content-too-large and `context.Canceled` are never retried. Every non-credit failure
  keeps the emitted tag — enrichment never blocks on adjudication — and a
  credit-exhaustion failure aborts the document so the batch pauses. With the
  adjudicator disabled, the band behaves as pure keep.

## 5. Tag quality gate (opt-in)

Adjudication decides what is a duplicate; the quality gate decides what deserves to be
born. With `enricher.tag_quality.enabled: true` (default `false`), the novel tags that
survive consolidation — names absent from the vocabulary — are decided before they are
created (`Adjudicator.ApplyTagQuality`):

- **Features**: the judge's rubric answers — `subject_matter`, `person_class` (the
  five-class person answer: `not_person`, `real_individual`,
  `mythological_or_legendary`, `fictional`, `uncertain`), `atomic`,
  `not_form_genre` — plus the `dimension` verdict the parts pass owns (read from the
  shared parts cache, judged on a miss), the judge's optional `defer` abstention, and the
  emission's deterministic signals: a typed detail annotated `other`, and a best store
  similarity below the internal no-anchor floor (0.60). A compound the composition gate
  decided to keep whole owns the dimension question instead: its row carries
  `composition_keep` and no `dimension`, the decision reads the dimension as satisfied,
  and the parts pass is neither judged nor consulted for it.
- **Decision**: the pinned rule set (`tags.DecideAdmission`) defers on the judge's
  abstention, rejects a candidate judged neither subject matter nor a dimension with reason
  `no_dimension` (definition §3.6's drop leg) — a composition-owned compound reads its
  dimension as satisfied by the keep, and a parts-pass abstention is not merged into its
  deferral — then resolves the person class: a documented
  individual rejects as `person_facet` independent of subject matter, while mythological,
  legendary, fictional and undecided readings defer as `person_review`. Only a tag naming
  no person reaches the corroborated rules, which reject two or more failing signals when
  at least one is judge-owned, defer on a failure set of deterministic signals alone or on
  exactly one failing signal (the gray band — no single boolean signal decides), and admit
  when nothing fails. **Knowledge-base nominations narrow the gray band**: a candidate whose
  candidacy came from the containment channel — the injected container itself and the parts
  of a split nomination — that the judge answers with `subject_matter=false` and no
  abstention rejects with reason `kb_not_subject` instead of deferring. The nomination was
  made without the document in hand, so the judge's answer is the only aboutness evidence
  and the single-signal hold does not apply. The rule runs on both the fresh and the cached
  decision path and never alters the cached criteria. The fresh retire records no verdict
  row, and a cached retire deletes the name's recorded verdicts, so the name carries no
  cached answer and a later document judges it on its own text. Retired names are dropped
  for that document and never stored — their plan registrations and pending identity
  evidence are removed before persist — and stored knowledge-base values the same answer
  condemns are removed by the reconciliation arm (§9). A missing detail or similarity is
  absence of evidence, not a failing signal.
- **Judge call**: uncached candidates are judged in temperature-0 LLM calls over batches
  of up to 40 candidates per document; the reduced document text serves the
  `subject_matter` question alone, the other criteria answering on the candidate.
- **Cache**: verdicts are stored in `tag_quality_event` keyed by
  `(tag_name, policy_version)` with the recorded outcome (`reject`/`defer`/`admit`); a
  composition-owned row stores `composition_keep` in place of `dimension`. A re-emitted
  name resolves from the cache — the decision re-runs over the stored rubric with the
  current emission's deterministic signals.
- **Failure safety**: same retry taxonomy as adjudication; a reply that omits verdicts
  for some candidates salvages the entries it returned and defers only the missing ones;
  every other non-credit failure keeps every novel tag with a defer decision.
- **Logging**: rejections and defers are logged as `tagquality[v9]:` lines carrying the
  outcome and reason, siblings of the `identity[v14]` and `policy[v2]` lines.

The decision thresholds are pinned constants, not configuration keys; the judge LLM
inherits the content analyzer's unless its own `llm` block overrides it, its `timeout`
(default `60` seconds per attempt) and `max_retries` (default `3`) are its own values, and
a warning is logged when the resolved judge equals the generator.

## 6. Judge criteria versions

Every LLM judge pins its criteria with a version constant, and a cached verdict applies
only under the version that produced it — a criteria or prompt change bumps the constant
so older rows never apply (the version also appears in the log prefix). The constants and
what they pin:

- `analyzer.TagQualityVersion` — the quality judge's rubric and prompt, and the language
  guard's policy version.
- `analyzer.TagPartDimensionVersion` — the split gate's parts pass and the value-keyed
  dimension verdict the quality gate reads.
- `analyzer.TagSplitVersion` — the split gate's compound pass trichotomy, and everything
  a composition row means: the branch-first decision order, the attested seam folds, the
  parts-alongside keep rows, the all-parts-rejected degradation, the seed-bounded time
  policy, the in-order segment fan, and the retrospective reconstructibility reading.
- `analyzer.TagTranslationVersion` — the language guard's translation pass.
- `analyzer.TagPhraseFoldVersion` — the seam's residual phrase-context fold.
- `analyzer.TagAuditVersion` — the completeness audit's applicability question; the
  coverage verdict cache is keyed by the document text hash and this version.
- `tags.IdentityRuleSetVersion` — the identity judge's criteria ride this constant
  alongside the birth-time rules, which it pins together.

## 7. Quarantine and promotion

With the quality gate on, the novel tags the decision keeps are **provisional**: they are
attached to the document and searchable from birth, but `tag.promoted_at` is NULL and the
name is excluded from the embedding store — never suggested, never a consolidation
target, never part of the all-names fallback vocabulary (`BuildTagCache` embeds promoted
tags only). With the gate off, newborns are born trusted.

Promotion is inline and runs inside the persist transaction: a provisional name the
admission decision admits with assignments on at least ten distinct **live** documents
(trashed carriers are not evidence, here and in the reconciliation sweep alike) gets
`promoted_at = now()` and enters the store after the commit. The `document_tag` primary
key makes the count distinct-document, so a single document re-enriching itself cannot
promote a name. An identity-held name (a refused fold beside a live store value) and a
composition-held name (a decided drop, defer, conflict, disagreement, a substrate-reading
relational keep, or degraded `judge_unavailable` keep) are
skipped by both the inline check and the sweep until an operator resolves them or a later
verdict decides them — a relational keep resting only on parts the store has not promoted
yet is not held; it waits on store maturity like any admitted value, reports no composition
action, and leaves the queue's bare-deferral affordances in place.

Influence is revocable (definition §6.4): a promoted value that stops qualifying is
demoted, which clears `promoted_at`, records the reason, and removes the name from the
store while the row and its assignments stay.

The row records the provenance of its standing (`tag.standing_source`): a promotion an
operator granted — an approval, an operator create, or an acceptance-governed sweep or
re-judge promotion — is `operator`, and every automatic promotion is `auto`. A
criteria-version re-judgment of an `operator` row records the fresh verdict and reports the
disagreement, but revokes nothing: only mass decay still applies, and the standing ends
through an explicit operator action. An `auto` row answers to the ordinary demotion rules.

Verdict-less provisionals — judge outages or interruptions at birth, and re-emitted
legacy rows — are not re-judged in flight: a name already present in the tag table is
not novel, so the judge never sees it again. They are re-judged by the reconciliation
sweep once they pass `provisional_grace_days` (§8). A compound re-kept by a partial part
rejection is judged during emission before persist, so it does not enter this set.

Operators resolve what remains from the tags page's "New tags" tab or the API:
`GET /api/v1/tags/provisional` lists provisional tags with a live `document_count` and
the latest verdict, returning the page and its filtered total from one pass; the tab badge
and the Review state menu read `GET /api/v1/tags/provisional/counts` for the total and the
per-state facet counts without building a page;
`POST /api/v1/tags/{id}/promote` promotes one through the same path
the sweep uses; `POST /api/v1/tags/{id}/accept` waives a recorded deferral so the value
stops being parked for review and answers to the promotion floor like any admitted value,
the waiver durable: a newer verdict, including a rubric version change or a re-judge, does
not re-open it, and only promotion, rejection or retirement ends it.
`POST /api/v1/tags/{id}/restore` clears a rule-driven demotion in one transaction — the
stamps and the current-version quality verdicts and composition judgments, never operator
rows — enqueues the fresh quality judgment before the commit, and returns the value to
provisional standing; the bulk endpoint restores a bounded page and reports the remaining
backlog.
`POST /api/v1/tags/{id}/separate` records that an identity-held name is its own value,
clearing the hold so the promotion paths stop skipping it. Rejecting a provisional tag
is a normal tag delete, so the name lands in the `deleted_tag` blocklist and enrichment
cannot resurrect it.

## 8. Aliases

Nothing is deleted to resolve a duplicate: a same-intent pair collapses by **aliasing**
the losing name onto the winner. The loser becomes a `tag_alias` row pointing at the
canonical — its `document_tag` assignments re-point to the canonical, its own aliases
re-target (no alias chains), its tag row is removed, and the name leaves the embedding
store. The canonical-only rule is structural: alias rows never enter the embedding store,
so a losing name can never be suggested or become a consolidation target.

`Tag.ApplyAliasPlan` applies a batch in one transaction: a blocklisted name is skipped;
a missing canonical/loser row or an already-alias name is skipped; with
`RemoveExistingTag` the loser's assignments re-point (skipping documents that already
carry the canonical), its own aliases re-target, and its tag row is deleted; then the
`tag_alias` row records the collapse. Post-commit the removed names leave the embedding
store (log-only failure, the same contract as tag delete).

Aliasing happens at birth (§2) and in the scheduled reconciliation (§9); a stored pair
whose fresh verdict flips back to `keep` **withdraws** the alias: the alias row is
removed, the name is re-created, and the affected documents return to it. An alias onto a
_different_ canonical is left alone — the name still resolves.

Operators curate mappings directly from the vocabulary chips: `Tag.RemoveAlias` deletes a
non-seeded `tag_alias` row (the name stops resolving, documents stay on the canonical, and a
seeded row is refused because the seeder would restore it), and `Tag.PromoteAlias` deletes
the mapping and registers the name through the operator creation path — one transaction,
with the alias row removed before the plan resolves the name, so the name becomes its own
tag instead of collapsing back onto the canonical. The promoted tag starts empty, its
documents having stayed on the canonical, and its name enters the embedding store.

The tags page exposes vocabulary CRUD (rename, delete), the alias chips (remove, promote)
and the provisional review; there is no merge queue. An operator delete records the name in
`deleted_tag` as `blocked`, and the Deleted tab restores a name by clearing the row and
re-creating the tag.

## 9. Scheduled reconciliation

`enricher.tag_reconcile` schedules a recurring `tagreconcile` task
(`internal/tags/reconcile`) that re-judges stored verdicts and repairs old damage —
bounded and anti-oscillating.

**Scheduling** — one declarative schedule on the queue daemon's housekeeping ticker; the
daemon enqueues a `tagreconcile` batch when the interval is due (the enabled flag gates
only automatic enqueueing; a manual `kushim batch create tagreconcile` batch dispatches
the same way). Due-ness anchors on the last terminal batch of the schedule name; a run is
skipped while one is queued or processing; the fixed dedup key blocks overlap the active
check misses. The batch claims with the maintenance lock held, and its `kushim
tagreconcile --from-batch` child adopts the claim lease, running the whole
lock-drain-heartbeat discipline for the pass.

**Worklist** — what it re-examines, from what the table persists plus logs:

- **Dead-name pass** — pairs with a missing side: dead-target pairs have their fresh
  verdict rows deleted (a cached `same` can never re-create a deleted target); dead-query
  pairs whose latest verdict is not `same` are re-adjudicated.
- **Stale/unjudged** — no fresh row at the current policy version.
- **Aged** — fresh rows older than 90 days.
- **Drifted** — fresh `variant`/`related` rows (the stored form of `near_synonym` and
  `distinct`) whose document-population overlap grew.
- **Log bootstrap** — pairs absent from the table entirely, parsed from rotated
  `hugot.log*`/`kushim.log*` archives (historical formats only; table rows supersede
  log-derived entries).
- **Stored-compound scan** — every stored tag that classifies as a compound (excluding
  seeded periods, identity-held and composition-held names, and compounds a
  current-version verdict already decided) is judged through the same composition
  decision the emission gate runs, reading the substrate reconstructibility of every
  judged cover so a far reading keeps whole as a relational keep. A relational keep on
  the promoted-parts proxy re-enters the scan on every run: an unchanged re-derivation is
  tallied as `store_maturity_pending` and journals nothing, and the class is exempt from
  the compound cap. Only a split touches the store immediately; a decided drop demotes
  the standing tag. A stored compound carrying an operator split rule instead applies
  its recorded components without judging — whatever the current-version journal says —
  and the opening gate counts rule carriers as due work.
- **KB mint arm** — provisional tags with no same-intent evidence are probed against the
  installed knowledge base: exact and similar neighbours that are live store names become
  pending same-intent evidence for the identity pass, and the resolver judges them like any
  other pair. Identity-held names are skipped, and a report-only run counts without writing
  (`kb_minted` in the report).
- **Twin arm** — the latest `tagmeasure` run's `≈` twin worklist: a pinned variant class
  aliases mechanically onto the `PreferCanonical` winner with no judge call; every other
  pair becomes pending same-intent evidence the identity pass settles.

**Re-adjudication is policy replay**: each pair gets a fresh rank, is evaluated through
`tags.EvaluatePolicy` on the current store, and band survivors are re-adjudicated; a verdict
flip must be confirmed by a second, **orientation-reversed** adjudication before it
applies (a deterministic variant pair confirms through its own class). A `same` flip
aliases the loser onto the canonical; a `keep` flip resolves the pair's affected documents
_before_ touching the store (an unattributed pair cannot add a name to the vocabulary),
then withdraws the alias, re-creates the query tag, and re-points only those documents.

**Flips and caps**: `max_rejudge` pairs and `max_retag` documents per run; the provisional
re-judge and the twin arm share `max_rejudge`, the KB mint arm's worklist bound is
`max_rejudge` too, the compound scan and the twin aliases share `max_retag`, the demotion
arm's revocations draw on its re-judgment bound, and retention removals are capped by
`max_rejudge` too. The
first run is always **report-only** — it takes no store action regardless of the
`report_only` flag (the sweep's own judgment evidence still persists, so the compound
scan can resume from cache). A failed hold, alias, settled, or mass lookup aborts the
twin arm for the run rather than degrading its safety gates.

**Provisional hygiene** — the same run re-checks provisional tags older than
`provisional_grace_days` (default 30), oldest first. Demoted rows skip that age gate and follow the
same floor rule; operator demotions and rows an operator kept demoted never enter the promotion worklist
or the opening gate. A stored verdict the decision
re-derives as admit plus at least the configured `recurrence_floor` (default 10) live
documents promotes the name with no judge call; defer
and reject verdicts stay queued for review, except a defer an operator has accepted, which
follows the same floor rule; a fresh rejection of an accepted value is reported without
reverting the acceptance; verdict-less names are re-judged one at a
time (the tag's first live document, reduced with the tag-matcher arithmetic, one retry
on failure) and promoted when admitted. Zero-assignment rows are only counted — the
orphan sweep owns them; rows whose assignments all sit on trashed documents re-judge to
no live text, count as skipped, and the orphan sweep removes them once the window
elapses.

**Demotion** — the same run withdraws the standing of promoted values the current rules
no longer back: live mass below the configured promotion floor (`mass_decay`, default 10),
subject to `demotion_grace_days` (default 0, disabled) — a younger tag keeps its standing —
or a stale verdict that re-judges to reject or defer. A value carrying a current-version
verdict is respected as it stands; seeded values never enter the worklist; identity- or
composition-held names, a missing judge, and a failed lookup leave the value promoted.
An operator-granted standing is re-judged for evidence but never revoked by the verdict:
the fresh verdict is recorded, the value stays promoted, and the run reports the kept
disagreement; only mass decay still applies. A rule-driven demotion is reversible through
the restore action (§7) and, when live mass returns to the floor with an admitting verdict,
through the provisional arm; operator demotions stay. A kept-demoted stamp is cleared by promotion,
a later acceptance or the restore paths (§7), so a later demotion starts a fresh episode. Each demotion goes through `Tag.Demote`, which clears
`promoted_at`, records the reason, and removes the name from the embedding store.

**Dead-tag hygiene** — the same run sweeps tags with no live document: a tag whose
`orphaned_since` mark is older than `dead_tag_grace_days` (default 7) is deleted and
removed from the embedding store, and every assignment path clears the mark so the window
tracks real last usage — assignments on trashed documents do not count, so a tag whose
documents all sit in the trash ages out the same way. Seeded values are exempt. Names
blocked by an operator are skipped by the keep-flip path (and dropped by enrichment), so
they cannot be resurrected outside the restore flow.

**Retention** — the same run removes rows the current rules have decided are not values:
a decided composition drop (`no_dimension`, `part_rejected`) or an admission reject under
the current criteria versions whose decision has stood for `retention_days` (default 90).
Seeded values, identity-held names, alias targets, operator-accepted rows, promoted rows
(which demote first), and rows with no live document never remove; the window anchors on
the first current-version decision, so re-emissions do not reset it. Removal deletes the row and its assignments
and writes nothing to the deleted-tag blocklist: a re-proposed name stays suppressed by
the versioned verdict cache until a criteria-version bump re-judges it. Removals are
bounded by `max_rejudge` per run.

**KB not-subject removal** — the same run removes stored knowledge-base nominations the
quality gate's answer condemns: an `origin='kb'` value — a containment nomination or a part
a nominated compound applied — whose latest recorded verdict, under any policy version,
answers `subject_matter=false` with no abstention loses its row, its
document assignments and every recorded verdict for its name, with no blocklist entry, so
enrichment may propose the value again and a future document judges it fresh. The scan covers
provisional and promoted values alike; identity and composition holds do not exempt it — the
only exemption is an explicit operator decision, `accepted_at` set or
`standing_source = 'operator'`, counted as protected and never removed. Verdict rows with
`defer` true stay ambiguous between the judge's abstention and the parts pass's, so they
never fire. Each removal re-checks origin, stamps and the latest verdict under the row lock
and runs as one transaction. The due-work gate probes for a condemning backlog, so a quiet
store runs the pass instead of reporting zero work; report-only and adjudicator-disabled
runs plan without acting.

**Identity evidence** — the reconcile does not resolve identity claims itself: the twin
arm inserts pending `same_intent` evidence and the separate scheduled `tagidentity` pass
resolves them through the shared resolver — a confirmed fold renames the tag (or aliases
it when the folded name already exists), a same-intent loser becomes an alias, a deleted
fold target is skipped, a deferral stays for review. The per-pair verdict cache settles
each claim once, so the twin arm and the identity pass converge on whichever runs first.

**Report** — each run persists a full JSON report as its task result: worklist counts per
category, judged/confirmed, flips by direction, aliases with reassignment counts, compound
splits, twin counts and the consumed measurement run, skip reasons, the provisional-sweep
counts, the demotion block with per-trigger counts and named entries, the kept-disagreement
entries (operator decisions a fresh verdict disagrees with), the retention block (removed
and planned entries with their evidence reasons, plus held and orphan-owned counts), and
the KB not-subject block (removed, planned, protected and skipped counts with named
entries). Served by
`GET /api/v1/tags/reconciliation/report` and the task's `result` field; the web UI
renders it on the task detail page and as a status strip on the tags page. With the
adjudicator disabled, runs log the worklist snapshot and complete without LLM calls; the
only store action is the twin arm's mechanical variant aliases. The daemon warns when
reconciliation is enabled without the adjudicator.

## 10. Tag extension measurement

The measurement pass (`internal/tags/measure.go`, [algebra](../specs/tags/extension-algebra.md))
is the substrate behind every overlap question in this subsystem. The algebra
(`internal/tags/algebra.go`) is pure: mass, pairwise overlap with Jaccard/overlap/
containment ratios, the `≈` set-similarity number, reconstructibility with excess `E` and
deficit `D`, part coverage and productivity, complement views — no thresholds in the
operators. The pass reads one REPEATABLE READ snapshot and appends the readings to
`tag_measurement` in the same transaction; records carry the run id, snapshot instant,
rule-set version, operator, operands, raw numbers, evidence state, and caveats. The
live reads (`Store.ReconstructibilityBatch`, `LatestWorklists`, `SiblingWorklist`) mean
the decision never waits for a run.

Rule-set v1 derives the composition-review worklists: `≈` twin candidates (Jaccard ≥ 0.9
with both masses ≥ 3, gray band 0.7–0.9), compound split proposals (both leftovers ≤ 0.1,
gray to 0.25), and near-contained siblings (containment ≥ 0.8, gray 0.6–0.8). The
worklists are evidence: the reconciler's twin arm consumes the `≈` pairs, the sibling
surfaces read-only on the tags page's Overlap tab (`GET /api/v1/tags/siblings`) — nothing
is acted on at measurement time.

Measurement is system-managed: the reconcile and audit batches bracket their pass with a
leading and a trailing sweep, identity and re-judge batches close with one, and the
maintenance routine leads and closes with one; a bare `kushim tagmeasure` runs the pass
under the manual maintenance hold. Every measurement run — a zero-work pass included — prunes
every run outside the newest `enricher.tag_measure.keep_runs`, always retaining the latest
worklist run and the latest coverage run. The pass measures; it never judges —
dispositions stay with the reconciler's arms and the operator surfaces.

## 11. Configuration

```yaml
enricher:
  # tag_adjudicator:             # optional LLM verdicts for ambiguous tag pairs
  #   enabled: false             # disabled by default — enable after configuring LLM
  #   timeout: 120               # defaults to contentanalyzer.timeout when 0
  #   llm:                       # defaults to contentanalyzer.llm when provider/model are empty
  #     adapter: 'openai-compatible'
  #     provider: 'openai'
  #     model: 'gpt-4o'
  #     token: ''
  #     request_delay: 1
  # tag_lexical_gate:           # context-free judged passes; active while tag_adjudicator.enabled is set
  #   timeout: 120               # defaults to tag_adjudicator.timeout, then contentanalyzer.timeout when 0
  #   llm:                       # defaults to tag_adjudicator.llm, then contentanalyzer.llm when empty
  #     adapter: 'openai-compatible'
  #     provider: 'openai'
  #     model: 'gpt-4o'
  #     token: ''
  #     request_delay: 1
  # tag_quality:                 # optional rubric judge for newly emitted tags
  #   enabled: false             # disabled by default — enable after configuring LLM
  #   timeout: 120               # defaults to contentanalyzer.timeout when 0
  #   llm:                       # defaults to contentanalyzer.llm when provider/model are empty (use a different model: judge hygiene)
  #     adapter: 'openai-compatible'
  #     provider: 'openai'
  #     model: 'gpt-4o'
  #     token: ''
  #     request_delay: 1
  # tag_reconcile:               # scheduled re-adjudication of stored tag verdicts
  #   enabled: false             # disabled by default
  #   report_only: true          # plans instead of acting (judgment evidence still persists); the first run is always report-only
  #   interval: 7                # days between runs
  #   time: "02:00"              # preferred time of day (HH:MM)
  #   max_rejudge: 200           # max pairs re-evaluated per run
  #   max_retag: 1000            # max documents re-pointed per run
  #   dead_tag_grace_days: 7     # days a tag must stay without documents before the sweep removes it
  #   provisional_grace_days: 30 # days a provisional tag may stay unreviewed before the sweep re-checks it
  #   recurrence_floor: 10       # live documents to promote, and below which a promoted tag is demoted
  #   demotion_grace_days: 0     # days since creation before the mass-decay demotion may hit a tag (0 disables)
```

All four blocks are also editable on the Settings page ("Tag adjudicator", "Tag lexical
gate", "Tag quality", and "Tag reconciliation" cards), including an "Inherit" option for
the judged LLMs — leaving the fields empty follows the configured fallback chain (the gate
follows the adjudicator's LLM, then the analyzer's; the adjudicator and quality follow the
analyzer's) even after it changes. The identity-candidate floor, the identity rule-set version, and the
quality band constants are internals; see the
[semantic matching guide](semantic-matching.md) for the per-model floor values.

## 12. Safety properties

- **Keep is the failure direction everywhere**: rank error, adjudicator
  disabled/unavailable/ambiguous, reconciliation disagreement — the emitted or stored
  state is kept, unresolved claims stay pending, and enrichment never blocks or fails on
  this subsystem.
- **Wrong keeps are visible and correctable; wrong replacements are silent and
  permanent** — hence the asymmetric strictness: similarity never decides. The only paths
  that change a name are M1 style rewrites, M3 key equality, the deterministic variant
  classes, a fold confirmed by all three criteria, and an explicit `same` verdict (with
  direction).
- **Same-intent resolution is an alias, never a deletion**.
- **Bounded automation** — policy-version and rule-set-version pinning, the
  double-orientation confirmation, `max_rejudge`/`max_retag`, and the report-only first
  run.
- **Dead names cannot resurrect** — the registration path re-checks the `deleted_tag`
  blocklist, fold application skips deleted targets, dead-target verdict rows are
  deleted, and every operator delete is recorded in the blocklist.
- **Operator decisions outrank rule re-application** — an operator-granted standing or
  acceptance survives a criteria-version re-judgment with a report entry, never a silent
  revocation; rule-driven demotions are reversible through restore; retention never removes
  an accepted row; separations are terminal across rule-set versions.

## 13. Gotchas

- **The adjudicator, quality judge, and reconciliation are disabled by default** — novel
  tags are born unfiltered, folds are not applied, and same-intent claims wait as pending
  evidence until the layers are enabled or the triggered run/sweep resolves them; both
  event tables stay empty until their layers run.
- **Quarantined tags are invisible to the vocabulary** — a newborn is attached and
  searchable from birth but stays out of the embedding store — and therefore out of
  suggestions, consolidation targets, and the all-names fallback — until the admission
  decision admits it and its assignments clear the promotion floor (`recurrence_floor`,
  10 live documents by default).
- **The first reconciliation run is always report-only**, even with `report_only: false`
  — flip behavior only starts with the second run.
- **`identity_candidate_similarity: 0` disables candidate generation** — `Rank` returns
  no candidates, so every name passes through. That is the documented knob, not a bug.
- **Verdicts are cache-scoped to their version constant** — bumping `tags.PolicyVersion`,
  `IdentityRuleSetVersion`, `TagQualityVersion`, `TagPartDimensionVersion`, or
  `TagSplitVersion` retires that layer's cached rows at once; until the reconciler runs,
  every affected pair is re-judged fresh, bounded by the caps. Identity holds are the
  exception: they are read stamp-agnostically, so a bump re-judges them and can supersede
  one with a newer same-kind verdict, but it never releases a hold on its own.
- **Identity and policy logs live in the kushim (enrichment) log, not `hugot.log`** —
  `hugot.log` only holds the older history the bootstrap parser reads.
- **Matcher dependency**: with the daemon down, tag CRUD and identity planning return 503
  and enrichment degrades to LLM-only tags (no identity resolution) — the pipeline
  degrades, it does not fail.
- **Rollout**: `kushim` and `edub` ship as one version over the matcher socket, so an
  upgrade needs no restart ordering. The three opt-in layers default to off, so an
  upgrade never silently changes tag behavior or adds LLM cost.

## See also

- [Tag specs](../specs/tags/overview.md) — the normative definition, pipeline, and
  mechanism specs these mechanics enforce
- [Semantic matching](semantic-matching.md) — the matcher daemon, embedding store, and
  thresholds
- [API guide](../manual/api.md) — tag review workflows;
  [configuration reference](../manual/configuration.md); [CLI reference](../manual/cli.md)
  — task types
- [Architecture](../architecture.md) — pipeline placement and process model
