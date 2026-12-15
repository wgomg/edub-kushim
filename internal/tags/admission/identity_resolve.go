package admission

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/llm/analyzer"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/textnorm"
	"github.com/wgomg/edub-kushim/internal/tools"
	"github.com/wgomg/edub-kushim/internal/types"
)

// tagStore is the slice of the curation tag service the resolver reads and writes through: listing store
// names, recording identity evidence, applying alias plans and renaming tags. Declaring it at the consumer
// keeps admission free of a curation import; curation's concrete service satisfies it.
type tagStore interface {
	ListAll(ctx context.Context) ([]database.Tag, error)
	RecordIdentityEvidence(ctx context.Context, rows []tags.EvidenceRow) error
	ApplyAliasPlan(ctx context.Context, actions []tags.AliasAction) ([]tags.AliasOutcome, error)
	Update(ctx context.Context, pairs []tags.TagUpdatePair) ([]types.UpdateResult[database.Tag], error)
}

// IdentityResolver settles the identity evidence the enricher and the sweeps leave pending: it re-runs the
// judging body on pending pairs, applies folds and aliases through its tag store, and reports what it did.
// It is what the tagidentity verb, the sweep and the task handler share.
type IdentityResolver struct {
	getConfig func() *config.Config
	logger    *log.Logger
	client    *database.Client
	runner    *tools.Runner
	tag       tagStore
}

// NewIdentityResolver wires the resolver to the dynamic config, the database, the tools runner and the
// tag store (its alias applications go through it).
func NewIdentityResolver(getConfig func() *config.Config, logger *log.Logger, client *database.Client, tag tagStore, runner *tools.Runner) *IdentityResolver {
	return &IdentityResolver{
		getConfig: getConfig,
		logger:    logger,
		client:    client,
		runner:    runner,
		tag:       tag,
	}
}

// IdentityTaskHandler runs one identity resolution pass as a blocking task; the report it returns is
// stored as the task result.
type IdentityTaskHandler struct {
	resolver *IdentityResolver
}

// NewIdentityTaskHandler wires the handler to the resolver.
func NewIdentityTaskHandler(resolver *IdentityResolver) *IdentityTaskHandler {
	return &IdentityTaskHandler{resolver: resolver}
}

// Handle resolves the pending identity evidence under the maintenance lock the caller holds and returns
// its serialized report; the pass applies folds and aliases, so the lock is a precondition.
func (h *IdentityTaskHandler) Handle(ctx context.Context, _ task.Task) (json.RawMessage, error) {
	report, err := h.resolver.ResolvePending(ctx, h.resolver.getConfig().Enricher.TagReconcile.MaxRejudge)
	if err != nil {
		return nil, fmt.Errorf("tag identity: %w", err)
	}

	raw, err := json.Marshal(report)
	if err != nil {
		return nil, fmt.Errorf("marshal tag identity report: %w", err)
	}
	h.resolver.logger.Info("", "tag identity run: pending=%d resolved=%d gated=%d folded=%d aliased=%d deferred=%d failed=%d",
		report.Pending, report.Resolved, report.Gated, report.Folded, report.Aliased, report.Deferred, report.Failed)
	return raw, nil
}

// IdentityReport counts what one resolution pass did: pending events it
// saw, folds applied, aliases created, deferrals, and failures.
type IdentityReport struct {
	Pending  int `json:"pending"`
	Resolved int `json:"resolved"`
	Gated    int `json:"gated"`
	Folded   int `json:"folded"`
	Aliased  int `json:"aliased"`
	Deferred int `json:"deferred"`
	Failed   int `json:"failed"`
}

type pendingCandidate struct {
	name string
	rows map[string]database.TagIdentityEvent
}

// ResolvePending settles up to budget pending identity events: it folds base-form proposals the judge
// approves, aliases shape-related pairs, settles pinned variant classes mechanically without the judge,
// and defers everything the judging body cannot answer yet. The per-pair verdict cache converges the
// triggered run and the scheduled sweep on whichever runs first. Disabling the adjudicator leaves the
// events pending and only counts them.
func (r *IdentityResolver) ResolvePending(ctx context.Context, budget int) (*IdentityReport, error) {
	report := &IdentityReport{}
	if budget <= 0 {
		return report, nil
	}
	if !r.runner.HasTagAdjudicator() {
		pending, err := r.client.Queries.CountPendingTagIdentityEvents(ctx)
		if err != nil {
			return nil, fmt.Errorf("count pending identity events: %w", err)
		}
		report.Pending = int(pending)
		if pending > 0 {
			r.logger.Info("", "tag identity: adjudicator disabled — %d pending events left", pending)
		}
		return report, nil
	}

	events, err := r.client.Queries.ListPendingTagIdentityEvents(ctx, database.ListPendingTagIdentityEventsParams{
		PageOffset: 0,
		PageLimit:  int32(budget),
	})
	if err != nil {
		return nil, fmt.Errorf("list pending identity events: %w", err)
	}
	report.Pending = len(events)
	if len(events) == 0 {
		return report, nil
	}

	candidates := make(map[string]*pendingCandidate)
	var pairs []*identityPair
	var pairRows []database.TagIdentityEvent
	for _, event := range events {
		if event.Kind == tags.IdentityKindSameIntent {
			if !event.Partner.Valid {
				continue
			}
			pairs = append(pairs, &identityPair{query: event.Candidate, target: event.Partner.String})
			pairRows = append(pairRows, event)
			continue
		}
		entry := candidates[event.Candidate]
		if entry == nil {
			entry = &pendingCandidate{name: event.Candidate, rows: map[string]database.TagIdentityEvent{}}
			candidates[event.Candidate] = entry
		}
		entry.rows[event.Kind] = event
	}

	r.resolveGateCandidates(ctx, candidates, report)
	r.resolveCandidates(ctx, candidates, report)
	r.resolvePairs(ctx, pairs, pairRows, report)
	return report, nil
}

func (r *IdentityResolver) resolveCandidates(ctx context.Context, candidates map[string]*pendingCandidate, report *IdentityReport) {
	if len(candidates) == 0 {
		return
	}
	if !r.runner.HasTagAdjudicator() {
		report.Deferred += len(candidates)
		r.logger.Info("", "tag identity: identity judge not configured — %d candidates stay pending", len(candidates))
		return
	}

	names := make([]string, 0, len(candidates))
	for name, entry := range candidates {
		// gate rows are settled by resolveGateCandidates; a candidate whose gate is still pending must never
		// reach the fold judge directly
		if _, gate := entry.rows[tags.IdentityKindRelationGate]; gate {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return
	}
	sort.Strings(names)

	allTags, err := r.tag.ListAll(ctx)
	if err != nil {
		r.logger.Error("", "tag identity: list store names failed: %v", err)
		report.Failed += len(candidates)
		return
	}
	storeTagNames := make([]string, len(allTags))
	for i, t := range allTags {
		storeTagNames[i] = t.Name
	}
	storeNames := tags.StoreNames(storeTagNames)

	model := r.runner.TagAdjudicatorModel()
	resolveCandidate := func(name, proposal string, result analyzer.TagIdentityResult) {
		entry := candidates[name]
		criteria := result.CriteriaRecord(proposal)
		r.resolveRow(ctx, entry, tags.IdentityKindBaseForm,
			boolVerdict(result.FoldToBase, tags.IdentityVerdictFold, tags.IdentityVerdictStand), criteria, model, report)
		r.resolveRow(ctx, entry, tags.IdentityKindFoldGate,
			boolVerdict(result.FoldPreservesDenotation, tags.IdentityVerdictConfirmed, tags.IdentityVerdictRejected), criteria, model, report)
		r.resolveRow(ctx, entry, tags.IdentityKindConventionalForm,
			boolVerdict(result.ConventionalForm, tags.IdentityVerdictStands, tags.IdentityVerdictDefer), criteria, model, report)
		r.applySettledFold(ctx, name, proposal, result, report)
	}
	for start := 0; start < len(names); start += identityBatchSize {
		end := min(start+identityBatchSize, len(names))
		batch := names[start:end]
		inputs := make([]analyzer.TagIdentityCandidate, len(batch))
		proposals := make([]string, len(batch))
		for i, name := range batch {
			proposals[i] = tags.ProposedFold(name)
			if proposals[i] == "" {
				proposals[i] = tags.ProposedDerivationalFold(name, storeNames)
			}
			if proposals[i] == "" {
				proposals[i] = tags.ProposedMorphologicalFold(name, storeNames)
			}
			inputs[i] = analyzer.TagIdentityCandidate{Index: i, Term: name, ProposedFold: proposals[i]}
		}
		results, err := r.runner.JudgeTagIdentity(ctx, inputs)
		if err == nil && len(results) != len(batch) {
			err = fmt.Errorf("identity judge returned %d verdicts for %d candidates", len(results), len(batch))
		}
		if err != nil {
			var incomplete *analyzer.IncompleteReplyError
			if !errors.As(err, &incomplete) {
				r.logger.Error("", "tag identity: judge failed for %d candidates: %v", len(batch), err)
				report.Failed += len(batch)
				continue
			}
			missing := incomplete.MissingSet()
			salvaged, deferred := 0, 0
			for i := range batch {
				if missing[i] {
					deferred++
					report.Deferred++
					continue
				}
				resolveCandidate(batch[i], proposals[i], results[i])
				salvaged++
			}
			r.logger.Warn("", "tag identity: partial identity reply, salvaged %d of %d candidates and deferred %d", salvaged, len(batch), deferred)
			continue
		}
		for i, result := range results {
			resolveCandidate(batch[i], proposals[i], result)
		}
	}
}

// relationGateProposal is the fold proposal a pending relation-gate row recorded at emission time, with its
// anchor, class, and similarity when the matcher ranked it.
type relationGateProposal struct {
	ProposedFold   string   `json:"proposed_fold"`
	ProposalSource string   `json:"proposal_source"`
	Similarity     *float64 `json:"similarity"`
}

type relatedFold struct {
	name     string
	proposal string
}

// resolveGateCandidates settles the pending relation gates: an unrelated verdict closes the proposal with
// no fold evidence, and a related verdict hands the candidate to the identity judge in the same pass. A
// gate that cannot answer stays pending; a related gate whose fold judge cannot answer writes pending fold
// rows so the next pass retries, and no fold evidence is ever written before a related verdict.
func (r *IdentityResolver) resolveGateCandidates(ctx context.Context, candidates map[string]*pendingCandidate, report *IdentityReport) {
	names := make([]string, 0, len(candidates))
	for name, entry := range candidates {
		if _, ok := entry.rows[tags.IdentityKindRelationGate]; ok {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return
	}
	if !r.runner.HasTagAdjudicator() {
		report.Deferred += len(names)
		r.logger.Info("", "tag identity: identity judge not configured — %d relation gates stay pending", len(names))
		return
	}
	sort.Strings(names)

	type gateItem struct {
		name     string
		proposal relationGateProposal
	}
	items := make([]gateItem, 0, len(names))
	for _, name := range names {
		row := candidates[name].rows[tags.IdentityKindRelationGate]
		var proposal relationGateProposal
		if len(row.Criteria) > 0 {
			if err := json.Unmarshal(row.Criteria, &proposal); err != nil {
				r.logger.Warn("", "tag identity: relation gate criteria for %q is invalid: %v", name, err)
			}
		}
		items = append(items, gateItem{name: name, proposal: proposal})
	}

	model := r.runner.TagAdjudicatorModel()
	resolveGate := func(item gateItem, verdict string) {
		row := candidates[item.name].rows[tags.IdentityKindRelationGate]
		modelCell, valid := tags.VerdictModelColumn(r.logger, "", "relation_gate "+item.name, model)
		if !valid {
			report.Failed++
			return
		}
		if _, err := r.client.Queries.ResolveTagIdentityEvent(ctx, database.ResolveTagIdentityEventParams{
			ID:       row.ID,
			Verdict:  sql.NullString{String: verdict, Valid: true},
			Model:    modelCell,
			Criteria: row.Criteria,
		}); err != nil {
			r.logger.Error("", "tag identity: resolve relation gate %q failed: %v", item.name, err)
			report.Failed++
			return
		}
		report.Resolved++
		if verdict == tags.IdentityVerdictUnrelated {
			report.Gated++
		}
	}

	var judgeable []gateItem
	for _, item := range items {
		// a proposal whose anchor vanished cannot be judged; closing it as unrelated releases the candidate
		if item.proposal.ProposedFold == "" {
			resolveGate(item, tags.IdentityVerdictUnrelated)
			continue
		}
		judgeable = append(judgeable, item)
	}

	var related []relatedFold
	for start := 0; start < len(judgeable); start += identityBatchSize {
		end := min(start+identityBatchSize, len(judgeable))
		batch := judgeable[start:end]
		inputs := make([]analyzer.TagRelationCandidate, len(batch))
		for i, item := range batch {
			inputs[i] = analyzer.TagRelationCandidate{
				Index:      i,
				Term:       item.name,
				Anchor:     item.proposal.ProposedFold,
				Source:     item.proposal.ProposalSource,
				Similarity: item.proposal.Similarity,
			}
		}
		results, err := r.runner.JudgeTagRelations(ctx, inputs)
		if err == nil && len(results) != len(batch) {
			err = fmt.Errorf("relation gate returned %d verdicts for %d candidates", len(results), len(batch))
		}
		if err != nil {
			var incomplete *analyzer.IncompleteReplyError
			if !errors.As(err, &incomplete) {
				r.logger.Error("", "tag identity: relation gate failed for %d candidates: %v", len(batch), err)
				report.Failed += len(batch)
				continue
			}
			missing := incomplete.MissingSet()
			for i := range batch {
				if missing[i] {
					report.Deferred++
					continue
				}
				if results[i].Related {
					resolveGate(batch[i], tags.IdentityVerdictRelated)
					related = append(related, relatedFold{name: batch[i].name, proposal: batch[i].proposal.ProposedFold})
					continue
				}
				resolveGate(batch[i], tags.IdentityVerdictUnrelated)
			}
			continue
		}
		for i, result := range results {
			if result.Related {
				resolveGate(batch[i], tags.IdentityVerdictRelated)
				related = append(related, relatedFold{name: batch[i].name, proposal: batch[i].proposal.ProposedFold})
				continue
			}
			resolveGate(batch[i], tags.IdentityVerdictUnrelated)
		}
	}

	r.settleRelatedFolds(ctx, model, related, report)
}

// settleRelatedFolds judges the fold questions for the candidates a related gate released and writes the
// three verdict rows directly, matching the birth path. A failed or partial fold judgment writes pending
// rows instead, so the next pass retries without losing the candidate.
func (r *IdentityResolver) settleRelatedFolds(ctx context.Context, model string, items []relatedFold, report *IdentityReport) {
	if len(items) == 0 {
		return
	}
	for start := 0; start < len(items); start += identityBatchSize {
		end := min(start+identityBatchSize, len(items))
		batch := items[start:end]
		inputs := make([]analyzer.TagIdentityCandidate, len(batch))
		for i, item := range batch {
			inputs[i] = analyzer.TagIdentityCandidate{Index: i, Term: item.name, ProposedFold: item.proposal}
		}
		results, err := r.runner.JudgeTagIdentity(ctx, inputs)
		if err == nil && len(results) != len(batch) {
			err = fmt.Errorf("identity judge returned %d verdicts for %d candidates", len(results), len(batch))
		}
		if err != nil {
			var incomplete *analyzer.IncompleteReplyError
			if !errors.As(err, &incomplete) {
				r.logger.Error("", "tag identity: judge failed for %d gate-related candidates: %v", len(batch), err)
				r.writePendingFoldRows(ctx, batch, report)
				report.Failed += len(batch)
				continue
			}
			missing := incomplete.MissingSet()
			var pending []relatedFold
			for i := range batch {
				if missing[i] {
					pending = append(pending, batch[i])
					report.Deferred++
					continue
				}
				r.settleFold(ctx, model, batch[i], results[i], report)
			}
			r.writePendingFoldRows(ctx, pending, report)
			continue
		}
		for i, result := range results {
			r.settleFold(ctx, model, batch[i], result, report)
		}
	}
}

// settleFold writes the three resolved verdict rows for a gate-released candidate and applies the fold
// when all three answers confirm it.
func (r *IdentityResolver) settleFold(ctx context.Context, model string, item relatedFold, result analyzer.TagIdentityResult, report *IdentityReport) {
	criteria := result.CriteriaRecord(item.proposal)
	rows := []tags.EvidenceRow{
		{Kind: tags.IdentityKindBaseForm, Candidate: item.name, Criteria: criteria,
			Verdict: boolVerdict(result.FoldToBase, tags.IdentityVerdictFold, tags.IdentityVerdictStand), Model: model},
		{Kind: tags.IdentityKindFoldGate, Candidate: item.name, Criteria: criteria,
			Verdict: boolVerdict(result.FoldPreservesDenotation, tags.IdentityVerdictConfirmed, tags.IdentityVerdictRejected), Model: model},
		{Kind: tags.IdentityKindConventionalForm, Candidate: item.name, Criteria: criteria,
			Verdict: boolVerdict(result.ConventionalForm, tags.IdentityVerdictStands, tags.IdentityVerdictDefer), Model: model},
	}
	if err := r.tag.RecordIdentityEvidence(ctx, rows); err != nil {
		r.logger.Error("", "tag identity: record gate-related fold rows for %q failed: %v", item.name, err)
		report.Failed++
		return
	}
	report.Resolved += len(rows)
	r.applySettledFold(ctx, item.name, item.proposal, result, report)
}

// writePendingFoldRows records the three fold questions as pending for candidates a related gate released
// but whose fold judgment failed, so the next pass retries them.
func (r *IdentityResolver) writePendingFoldRows(ctx context.Context, items []relatedFold, report *IdentityReport) {
	if len(items) == 0 {
		return
	}
	rows := make([]tags.EvidenceRow, 0, 3*len(items))
	for _, item := range items {
		rows = append(rows,
			tags.EvidenceRow{Kind: tags.IdentityKindBaseForm, Candidate: item.name},
			tags.EvidenceRow{Kind: tags.IdentityKindFoldGate, Candidate: item.name},
			tags.EvidenceRow{Kind: tags.IdentityKindConventionalForm, Candidate: item.name},
		)
	}
	if err := r.tag.RecordIdentityEvidence(ctx, rows); err != nil {
		r.logger.Error("", "tag identity: record pending fold rows for %d gate-related candidates failed: %v", len(items), err)
		report.Failed += len(items)
	}
}

// applySettledFold applies a judged fold when the answer confirms all three conditions, and accounts for a
// conventional-form deferral. Writing the verdict rows is the caller's responsibility: the resolver
// updates the pending rows it found, while the gate path writes them resolved directly.
func (r *IdentityResolver) applySettledFold(ctx context.Context, name, proposal string, result analyzer.TagIdentityResult, report *IdentityReport) {
	if !result.ConventionalForm {
		report.Deferred++
		return
	}
	if !result.FoldToBase || !result.FoldPreservesDenotation {
		return
	}
	folded := tags.HouseForm(proposal)
	if folded == "" || folded == name {
		return
	}
	if applied, err := r.applyFold(ctx, name, folded); err != nil {
		r.logger.Error("", "tag identity: fold %q -> %q failed: %v", name, folded, err)
		report.Failed++
		return
	} else if applied {
		report.Folded++
		r.logger.Info("", "tag identity: fold %q -> %q", name, folded)
	}
}

func (r *IdentityResolver) resolveRow(ctx context.Context, entry *pendingCandidate, kind, verdict string, criteria []byte, model string, report *IdentityReport) {
	row, ok := entry.rows[kind]
	if !ok {
		return
	}
	modelCell, valid := tags.VerdictModelColumn(r.logger, "", kind+" "+entry.name, model)
	if !valid {
		report.Failed++
		return
	}
	n, err := r.client.Queries.ResolveTagIdentityEvent(ctx, database.ResolveTagIdentityEventParams{
		ID:       row.ID,
		Verdict:  sql.NullString{String: verdict, Valid: true},
		Model:    modelCell,
		Criteria: criteria,
	})
	if err != nil {
		r.logger.Error("", "tag identity: resolve %s %q failed: %v", kind, entry.name, err)
		report.Failed++
		return
	}
	report.Resolved += int(n)
}

func (r *IdentityResolver) resolvePairs(ctx context.Context, pairs []*identityPair, rows []database.TagIdentityEvent, report *IdentityReport) {
	if len(pairs) == 0 {
		return
	}
	judged := make([]*identityPair, 0, len(pairs))
	judgedRows := make([]database.TagIdentityEvent, 0, len(rows))
	for i, p := range pairs {
		class := tags.VariantClass(p.query, p.target)
		if class == "" {
			judged = append(judged, p)
			judgedRows = append(judgedRows, rows[i])
			continue
		}
		p.verdict = types.TagVerdicts.Same
		p.variantClass = class
		p.canonical = ""
		p.model = "deterministic"
		p.decided = true
		r.resolveDeterministicPair(ctx, rows[i], class, report)
		r.logger.Info("", "tag identity: deterministic %s variant %q ~ %q resolved same", class, p.query, p.target)
	}

	evidence := make([]analyzer.TagPairEvidence, len(judged))
	for i, p := range judged {
		evidence[i] = analyzer.TagPairEvidence{Query: p.query, Target: p.target}
	}

	model := r.runner.TagAdjudicatorModel()
	resolvePair := func(p *identityPair, row database.TagIdentityEvent, result analyzer.TagVerdictResult) {
		p.relation = result.Relation
		p.canonical = result.Canonical
		verdict, decisive := result.Relation.Verdict()
		if !decisive {
			// an abstention leaves the row pending so the next pass re-judges it; nothing is recorded
			r.logger.Info("", "tag identity: judge uncertain on %q vs %q, left pending", p.query, p.target)
			report.Deferred++
			return
		}
		modelCell, valid := tags.VerdictModelColumn(r.logger, "", "pair "+p.query+" ~ "+p.target, model)
		if !valid {
			report.Failed++
			return
		}
		p.verdict = verdict
		p.model = model
		p.decided = true
		if _, err := r.client.Queries.ResolveTagIdentityEvent(ctx, database.ResolveTagIdentityEventParams{
			ID:       row.ID,
			Verdict:  sql.NullString{String: string(p.verdict), Valid: true},
			Model:    modelCell,
			Criteria: sameIntentCriteria(p.canonical, "", p.relation),
		}); err != nil {
			r.logger.Error("", "tag identity: resolve pair %q -> %q failed: %v", p.query, p.target, err)
			report.Failed++
			return
		}
		report.Resolved++
	}
	for start := 0; start < len(judged); start += identityBatchSize {
		end := min(start+identityBatchSize, len(judged))
		batch := judged[start:end]
		results, err := r.runner.AdjudicateTags(ctx, evidence[start:end])
		if err == nil && len(results) != len(batch) {
			err = fmt.Errorf("adjudicator returned %d verdicts for %d pairs", len(results), len(batch))
		}
		if err != nil {
			var incomplete *analyzer.IncompleteReplyError
			if !errors.As(err, &incomplete) {
				r.logger.Error("", "tag identity: adjudication failed for %d pairs: %v", len(batch), err)
				report.Failed += len(batch)
				continue
			}
			missing := incomplete.MissingSet()
			salvaged, deferred := 0, 0
			for i := range batch {
				if missing[i] {
					deferred++
					report.Deferred++
					continue
				}
				resolvePair(batch[i], judgedRows[start+i], results[i])
				salvaged++
			}
			r.logger.Warn("", "tag identity: partial adjudication reply, salvaged %d of %d pairs and deferred %d", salvaged, len(batch), deferred)
			continue
		}
		for i, result := range results {
			resolvePair(batch[i], judgedRows[start+i], result)
		}
	}

	winnerByLoser := make(map[string]string)
	for _, p := range pairs {
		if !p.decided || p.verdict != types.TagVerdicts.Same {
			continue
		}
		if p.variantClass == "" && !types.CanonicalSeparates(p.canonical) {
			continue
		}
		winner, loser := tags.CanonicalLoser(p.canonical, p.query, p.target)
		winnerByLoser[loser] = winner
	}
	finalWinner := func(name string) string {
		seen := make(map[string]bool)
		for {
			winner, ok := winnerByLoser[name]
			if !ok || seen[name] {
				return name
			}
			seen[name] = true
			name = winner
		}
	}

	var actions []tags.AliasAction
	for loser := range winnerByLoser {
		winner := finalWinner(loser)
		if winner == loser {
			continue
		}
		action := tags.AliasAction{AliasName: loser, Canonical: winner}
		if _, err := r.client.Queries.GetTagByName(ctx, loser); err == nil {
			action.RemoveExistingTag = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			r.logger.Error("", "tag identity: alias loser lookup %q failed: %v", loser, err)
			report.Failed++
			continue
		}
		actions = append(actions, action)
	}
	if len(actions) == 0 {
		return
	}
	if _, err := r.tag.ApplyAliasPlan(ctx, actions); err != nil {
		r.logger.Error("", "tag identity: apply alias plan failed: %v", err)
		report.Failed += len(actions)
		return
	}
	report.Aliased += len(actions)
	for _, action := range actions {
		r.logger.Info("", "tag identity: alias %q -> %q", action.AliasName, action.Canonical)
	}
}

func (r *IdentityResolver) resolveDeterministicPair(ctx context.Context, row database.TagIdentityEvent, class string, report *IdentityReport) {
	if _, err := r.client.Queries.ResolveTagIdentityEvent(ctx, database.ResolveTagIdentityEventParams{
		ID:       row.ID,
		Verdict:  sql.NullString{String: string(types.TagVerdicts.Same), Valid: true},
		Model:    sql.NullString{String: "deterministic", Valid: true},
		Criteria: sameIntentCriteria("", class, ""),
	}); err != nil {
		r.logger.Error("", "tag identity: resolve deterministic pair %q -> %q failed: %v", row.Candidate, row.Partner.String, err)
		report.Failed++
		return
	}
	report.Resolved++
}

func (r *IdentityResolver) applyFold(ctx context.Context, from, to string) (bool, error) {
	// the block can land while the fold waits for resolution
	if _, err := r.client.Queries.GetDeletedTag(ctx, textnorm.NormalizeTag(to)); err == nil {
		r.logger.Info("", "tag identity: fold %q -> %q skipped: target is deleted", from, to)
		return false, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	if _, err := r.client.Queries.GetTagByName(ctx, to); err == nil {
		if _, err := r.tag.ApplyAliasPlan(ctx, []tags.AliasAction{{AliasName: from, Canonical: to, RemoveExistingTag: true}}); err != nil {
			return false, err
		}
		return true, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	tag, err := r.client.Queries.GetTagByName(ctx, from)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	results, err := r.tag.Update(ctx, []tags.TagUpdatePair{{ID: tag.ID, Name: to}})
	if err != nil {
		return false, err
	}
	switch results[0].Status {
	case types.Updated, types.Noop:
		return true, nil
	case types.UpdateConflict:
		if _, err := r.tag.ApplyAliasPlan(ctx, []tags.AliasAction{{AliasName: from, Canonical: to, RemoveExistingTag: true}}); err != nil {
			return false, err
		}
		return true, nil
	default:
		return false, fmt.Errorf("rename %q to %q: %v", from, to, results[0].Status)
	}
}
