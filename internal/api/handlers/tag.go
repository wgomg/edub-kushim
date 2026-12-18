package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/errs"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/matcher"
	"github.com/wgomg/edub-kushim/internal/tags"
	"github.com/wgomg/edub-kushim/internal/tags/admission"
	"github.com/wgomg/edub-kushim/internal/tags/curation"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/types"
)

// maxCompositionParts bounds one operator split or keep: every part becomes a tag row, an embedding,
// and a component-document fan-out, so the request-side limit keeps one call proportional to a
// realistic decomposition.
const maxCompositionParts = 64

func isMatcherUnavailable(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, matcher.ErrMatcherUnavailable)
}

func matcherUnavailableResponse(w http.ResponseWriter) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error": "matcher unavailable — tag store is offline",
	})
}

// TagHandler is the tag API: CRUD, provisional promotion and its quality verdicts, deleted-tag records,
// the identity reevaluation trigger, the completeness audit trigger and coverage review surface, the
// operator's fold and composition decisions, retirement, and on-demand re-judging, backed by curation.
type TagHandler struct {
	tag       *curation.Tag
	identity  *curation.TagIdentity
	audit     *curation.TagAudit
	rejudge   *curation.TagRejudge
	getConfig func() *config.Config
	logger    *log.Logger
}

// NewTagHandler wires the tag handler to the curation services and the live configuration, which bounds
// the bulk restore to the same re-judge budget the sweep uses.
func NewTagHandler(tag *curation.Tag, identity *curation.TagIdentity, audit *curation.TagAudit, rejudge *curation.TagRejudge, getConfig func() *config.Config, logger *log.Logger) *TagHandler {
	return &TagHandler{tag: tag, identity: identity, audit: audit, rejudge: rejudge, getConfig: getConfig, logger: logger}
}

// List serves the paged tag listing with a name search and document counts.
func (h *TagHandler) List(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	pb := GetParamBag(r)
	if pb == nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	q := pb.Get("q", "")
	limit := pb.GetInt64("limit", 50, 1, 100)
	offset := pb.GetInt64("offset", 0, 0, 100000)

	var total int64
	var err error

	var responses []TagResponse

	if q != "" {
		result, searchErr := h.tag.SearchByNameWithDocumentCount(ctx, q, int32(limit), int32(offset))
		err = searchErr
		if err == nil {
			total, err = h.tag.CountByName(ctx, q)
		}
		if err == nil {
			responses = make([]TagResponse, len(result))
			for i, t := range result {
				responses[i] = TagResponse{ID: t.ID, Name: t.Name, DocumentCount: t.DocumentCount, Promoted: t.PromotedAt.Valid, Seeded: t.Seeded, Compound: tags.ClassifyShape(t.Name) == tags.ShapeCompound, StandingSource: t.StandingSource, CreatedAt: tagCreatedAt(t.CreatedAt)}
			}
		}
	} else {
		result, listErr := h.tag.ListWithDocumentCount(ctx, int32(limit), int32(offset))
		err = listErr
		if err == nil {
			total, err = h.tag.Count(ctx)
		}
		if err == nil {
			responses = make([]TagResponse, len(result))
			for i, t := range result {
				responses[i] = TagResponse{ID: t.ID, Name: t.Name, DocumentCount: t.DocumentCount, Promoted: t.PromotedAt.Valid, Seeded: t.Seeded, Compound: tags.ClassifyShape(t.Name) == tags.ShapeCompound, StandingSource: t.StandingSource, CreatedAt: tagCreatedAt(t.CreatedAt)}
			}
		}
	}
	if err != nil {
		writeServiceError(w, h.logger, reqID, "list tags", err)
		return
	}

	if err := h.attachCriteriaDisagreement(ctx, responses); err != nil {
		writeServiceError(w, h.logger, reqID, "list tag criteria disagreement", err)
		return
	}

	if err := h.attachAliases(ctx, responses, q); err != nil {
		writeServiceError(w, h.logger, reqID, "list tag aliases", err)
		return
	}

	writeJSON(w, http.StatusOK, TagListResponse{Results: responses, Total: total})
}

// attachAliases fills each listed tag with its recorded aliases and, when the listing is name-searched,
// with the alias the query matched anywhere in the name. The lookup runs only when the page has rows, so an
// empty page costs no query.
func (h *TagHandler) attachAliases(ctx context.Context, rows []TagResponse, query string) error {
	if len(rows) == 0 {
		return nil
	}

	ids := make([]int64, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	aliases, err := h.tag.AliasesByTagIDs(ctx, ids)
	if err != nil {
		return err
	}

	needle := strings.ToLower(query)
	for i := range rows {
		for _, alias := range aliases[rows[i].ID] {
			rows[i].Aliases = append(rows[i].Aliases, TagAliasResponse{Name: alias.AliasName, Seeded: alias.Seeded})
			if rows[i].MatchedAlias == "" && needle != "" && strings.Contains(strings.ToLower(alias.AliasName), needle) {
				rows[i].MatchedAlias = alias.AliasName
			}
		}
	}
	return nil
}

// attachCriteriaDisagreement fills each promoted operator-standing tag with the reason the current criteria
// no longer admit it, so the vocabulary can flag the disagreement without changing standing. Automatic
// standings carry no flag: the sweep owns their lifecycle and their demotion is the notice.
func (h *TagHandler) attachCriteriaDisagreement(ctx context.Context, rows []TagResponse) error {
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.Promoted && row.StandingSource == tags.StandingOperator {
			names = append(names, row.Name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	events, err := h.tag.LatestQualityEventsForNames(ctx, names)
	if err != nil {
		return err
	}
	reasons := make(map[string]string, len(events))
	for _, e := range events {
		decision := admission.DecisionFromStored(e.Criteria, e.Pass, tags.AdmissionFeatures{})
		if decision.Outcome != tags.AdmissionAdmit {
			reasons[e.TagName] = decision.Reason
		}
	}
	for i := range rows {
		rows[i].CriteriaDisagreement = reasons[rows[i].Name]
	}
	return nil
}

// tagCreatedAt returns the recording time of a tag row, or nil when the column carries no value: the
// tag table allows a null created_at, and legacy rows must surface as absent rather than as the zero
// time.
func tagCreatedAt(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	created := v.Time
	return &created
}

// Create registers the JSON body's name through the operator creation path. A name carrying a recorded
// operator split rule is replaced by its parts before it is planned, so the response carries one
// outcome per name the store registered, resolved, or refused.
func (h *TagHandler) Create(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	var req CreateTagRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	req.Name = stripTags(strings.TrimSpace(req.Name))
	if req.Name == "" {
		http.Error(w, "Tag name is required", http.StatusBadRequest)
		return
	}

	results, err := h.tag.CreateAndUnblock(ctx, []string{req.Name})
	if err != nil {
		if isMatcherUnavailable(err) {
			matcherUnavailableResponse(w)
			return
		}
		writeServiceError(w, h.logger, reqID, "create tag", err)
		return
	}

	responses := make([]TagCreateResult, len(results))
	anyConflict := false
	anyInvalid := false
	allCreated := true
	for i, result := range results {
		responses[i] = TagCreateResult{
			ID:     result.Entity.ID,
			Name:   result.Entity.Name,
			Status: createStatusName(result.Status),
		}
		switch result.Status {
		case types.Conflict:
			anyConflict = true
		case types.Invalid:
			anyInvalid = true
		}
		if result.Status != types.Created {
			allCreated = false
		}
	}

	switch {
	case anyConflict:
		writeJSON(w, http.StatusConflict, TagCreateResponse{Results: responses})
	case anyInvalid:
		writeJSON(w, http.StatusBadRequest, TagCreateResponse{Results: responses})
	case allCreated:
		writeJSON(w, http.StatusCreated, TagCreateResponse{Results: responses})
	default:
		writeJSON(w, http.StatusOK, TagCreateResponse{Results: responses})
	}
}

func createStatusName(status types.CreateStatus) string {
	switch status {
	case types.Created:
		return "created"
	case types.Conflict:
		return "conflict"
	case types.Invalid:
		return "invalid"
	case types.Apply:
		return "apply"
	case types.Alias:
		return "alias"
	default:
		return "invalid"
	}
}

// Update renames one tag.
func (h *TagHandler) Update(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil {
		http.Error(w, "Invalid id", http.StatusBadRequest)
		return
	}

	var req UpdateTagRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	req.Name = stripTags(strings.TrimSpace(req.Name))
	if req.Name == "" {
		http.Error(w, "Tag name is required", http.StatusBadRequest)
		return
	}

	results, err := h.tag.Update(ctx, []tags.TagUpdatePair{{ID: id, Name: req.Name}})
	if err != nil {
		if isMatcherUnavailable(err) {
			matcherUnavailableResponse(w)
			return
		}
		writeServiceError(w, h.logger, reqID, "update tag", err)
		return
	}

	switch results[0].Status {
	case types.Updated, types.Noop:
		writeJSON(w, http.StatusOK, TagResponse{ID: results[0].Entity.ID, Name: results[0].Entity.Name})
	case types.UpdateConflict:
		writeJSON(w, http.StatusConflict, map[string]any{
			"id":   results[0].Entity.ID,
			"name": results[0].Entity.Name,
		})
	case types.UpdateNotFound:
		http.Error(w, "Tag not found", http.StatusNotFound)
	default:
		http.Error(w, "Tag name is required", http.StatusBadRequest)
	}
}

// Delete removes a tag and blocks its name.
func (h *TagHandler) Delete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil {
		http.Error(w, "Invalid id", http.StatusBadRequest)
		return
	}

	results, err := h.tag.Delete(ctx, []int64{id})
	if err != nil {
		if isMatcherUnavailable(err) {
			matcherUnavailableResponse(w)
			return
		}
		writeServiceError(w, h.logger, reqID, "delete tag", err)
		return
	}

	switch results[0].Status {
	case types.Deleted:
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "Tag not found", http.StatusNotFound)
	}
}

// ListProvisional serves the paged provisional tag list with its quality verdicts, pending identity
// counts, identity holds and each name's latest decided same-intent pair, plus the review-state filter
// and, when requested, the optional per-state facet counts kept under the same name and rubric constraints.
func (h *TagHandler) ListProvisional(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	pb := GetParamBag(r)
	if pb == nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	filter, err := parseProvisionalFilter(pb)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	floor := int64(h.getConfig().Enricher.TagReconcile.RecurrenceFloor)

	limit := pb.GetInt64("limit", 50, 1, 100)
	offset := max(pb.GetInt64("offset", 0, 0, 100000), 0)
	facets := pb.GetBool("facets", false)

	// the list query returns the state-filtered page and its total from one pass, so the separate count
	// runs only for the legacy facets parameter and for an out-of-range page whose rows cannot carry the
	// window total; the global pending count is independent of the list, so both run together
	errs := make([]error, 9)
	var rows []database.ListProvisionalTagsWithDocumentCountRow
	var pendingIdentityTotal int64
	var wg sync.WaitGroup
	wg.Go(func() {
		pendingIdentityTotal, errs[2] = h.tag.CountPendingIdentity(ctx)
	})
	rows, errs[0] = h.tag.ListProvisional(ctx, filter, floor, int32(limit), int32(offset))
	wg.Wait()
	if errs[0] != nil {
		writeServiceError(w, h.logger, reqID, "list provisional tags", errs[0])
		return
	}

	total := int64(0)
	if len(rows) > 0 {
		total = rows[0].Total
	}
	needCount := facets || (len(rows) == 0 && offset > 0)
	var stateFacets map[string]int64

	responses := make([]ProvisionalTagResponse, len(rows))
	if len(rows) > 0 {
		names := make([]string, len(rows))
		for i, t := range rows {
			names[i] = t.Name
		}
		var (
			events            []database.LatestTagQualityEventsForNamesRow
			pending           map[string]int64
			held              map[string]tags.IdentityHold
			identityPairs     map[string]tags.IdentityPair
			compositionHeld   map[string]string
			compositionEvents []database.LatestCompositionEventsForNamesRow
		)
		if needCount {
			wg.Go(func() {
				total, stateFacets, errs[1] = h.tag.CountProvisional(ctx, filter, floor, facets)
			})
		}
		wg.Go(func() {
			events, errs[3] = h.tag.LatestQualityEventsForNames(ctx, names)
		})
		wg.Go(func() {
			pending, errs[4] = h.tag.PendingIdentityCounts(ctx, names)
		})
		wg.Go(func() {
			held, errs[5] = h.tag.IdentityHeldNamesAnyVersion(ctx, names)
		})
		wg.Go(func() {
			identityPairs, errs[8] = h.tag.LatestIdentityPairsForNames(ctx, names)
		})
		wg.Go(func() {
			compositionHeld, errs[6] = h.tag.CompositionHeldNames(ctx, names)
		})
		wg.Go(func() {
			compositionEvents, errs[7] = h.tag.LatestCompositionEventsForNames(ctx, names)
		})
		wg.Wait()

		verdicts := make(map[string]TagQualityVerdictInfo, len(events))
		disagreements := make(map[string]string, len(events))
		for _, e := range events {
			info := TagQualityVerdictInfo{
				Pass:      e.Pass,
				Outcome:   e.Outcome.String,
				Model:     e.VerdictModel.String,
				VerdictAt: e.VerdictAt,
			}
			var criteria TagQualityCriteriaView
			if len(e.Criteria) > 0 && json.Unmarshal(e.Criteria, &criteria) == nil {
				info.Criteria = &criteria
			}
			verdicts[e.TagName] = info
			if decision := admission.DecisionFromStored(e.Criteria, e.Pass, tags.AdmissionFeatures{}); decision.Outcome != tags.AdmissionAdmit {
				disagreements[e.TagName] = decision.Reason
			}
		}
		compositionByCandidate := make(map[string]compositionView, len(compositionEvents))
		for _, e := range compositionEvents {
			var parts []string
			if len(e.Parts) > 0 {
				if err := json.Unmarshal(e.Parts, &parts); err != nil {
					h.logger.Warn("", "provisional tag composition parts for %q: %v", e.Candidate, err)
					parts = nil
				}
			}
			compositionByCandidate[e.Candidate] = compositionView{
				Reason: e.Reason,
				Action: tags.CompositionActionFor(tags.CompositionDisposition(e.Disposition), e.Reason, tags.ReadingSource(e.Reading)),
				Parts:  parts,
			}
		}
		for i, t := range rows {
			hold, identityHeld := held[t.Name]
			_, compositionHeldReason := compositionHeld[t.Name]
			pair := identityPairs[t.Name]
			responses[i] = ProvisionalTagResponse{
				ID:            t.ID,
				Name:          t.Name,
				DocumentCount: t.DocumentCount,
				// the list query coalesces created_at, so the value is always present
				CreatedAt:             t.CreatedAt.Time,
				PendingIdentity:       pending[t.Name],
				IdentityHold:          hold.Anchor,
				IdentityFoldClass:     hold.FoldClass,
				IdentityPairPartner:   pair.Partner,
				IdentityPairRelation:  string(pair.Relation),
				IdentityPairCanonical: pair.Canonical,
				CompositionHold:       compositionHeld[t.Name],
				DemotedReason:         t.DemotedReason.String,
				StandingSource:        t.StandingSource,
				// the list query's hold flags are journal-gated, so an unfiltered load reads them false;
				// the authoritative reads above decide whether the recovery actions are actually available
				FloorReached: t.FloorReached.Bool && !identityHeld && !compositionHeldReason,
				Compound:     tags.ClassifyShape(t.Name) == tags.ShapeCompound,
			}
			if composition, ok := compositionByCandidate[t.Name]; ok {
				responses[i].CompositionReason = composition.Reason
				responses[i].CompositionAction = composition.Action
				responses[i].CompositionParts = composition.Parts
			}
			if t.DemotedAt.Valid {
				demotedAt := t.DemotedAt.Time
				responses[i].DemotedAt = &demotedAt
			}
			if t.AcceptedAt.Valid {
				acceptedAt := t.AcceptedAt.Time
				responses[i].AcceptedAt = &acceptedAt
				responses[i].CriteriaDisagreement = disagreements[t.Name]
			}
			if v, ok := verdicts[t.Name]; ok {
				responses[i].Verdict = &v
			}
		}
	} else if needCount {
		total, stateFacets, errs[1] = h.tag.CountProvisional(ctx, filter, floor, facets)
	}

	// the error slots are checked in the sequential order this handler used to run its calls, so a single
	// failure answers and logs with the same label as before
	failureLabels := [9]string{
		"list provisional tags",
		"count provisional tags",
		"count pending identity events",
		"provisional tag verdicts",
		"provisional tag identity evidence",
		"provisional tag identity holds",
		"provisional tag composition holds",
		"provisional tag composition events",
		"provisional tag identity pairs",
	}
	for i, callErr := range errs {
		if callErr != nil {
			writeServiceError(w, h.logger, reqID, failureLabels[i], callErr)
			return
		}
	}

	writeJSON(w, http.StatusOK, ProvisionalTagListResponse{
		Results:              responses,
		Total:                total,
		PendingIdentityTotal: pendingIdentityTotal,
		StateValues:          curation.ProvisionalStateValues(),
		StateFacets:          stateFacets,
	})
}

// ListProvisionalCounts answers the review queue's total and per-state facet counts without building a
// page: the Review state menu and the New tags badge read it instead of the list endpoint. It takes the
// same name, criteria, verdict, review-state and facets parameters as the list and ignores paging; the
// facet counts cover the name and rubric base set and ignore the selected states by design.
func (h *TagHandler) ListProvisionalCounts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	pb := GetParamBag(r)
	if pb == nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	filter, err := parseProvisionalFilter(pb)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	floor := int64(h.getConfig().Enricher.TagReconcile.RecurrenceFloor)

	total, stateFacets, err := h.tag.CountProvisional(ctx, filter, floor, pb.GetBool("facets", false))
	if err != nil {
		writeServiceError(w, h.logger, reqID, "count provisional tags", err)
		return
	}
	pendingIdentityTotal, err := h.tag.CountPendingIdentity(ctx)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "count pending identity events", err)
		return
	}

	writeJSON(w, http.StatusOK, ProvisionalTagCountsResponse{
		Total:                total,
		PendingIdentityTotal: pendingIdentityTotal,
		StateFacets:          stateFacets,
	})
}

// parseProvisionalFilter reads the name, criteria, verdict, review-state and sort query parameters into
// the curation filter. The name matches anywhere in the tag name, like the deleted-tag listing; the
// criteria entries are `key:state` pairs carrying `pass`, `fail` or `absent` for the boolean criteria, or
// a `person_class` class value (or `absent`); the review-state entries are the values from the curation
// package's ProvisionalStateValues, with duplicates dropped; and sort is `newest` (the default) or `oldest`.
// Unknown keys, unknown criteria states, unknown verdict values, unknown review states and unknown sort
// values are rejected instead of silently ignored.
func parseProvisionalFilter(pb *ParamBag) (curation.ProvisionalFilter, error) {
	filter := curation.ProvisionalFilter{NameContains: pb.Get("q", "")}
	fields := map[string]*string{
		"subject_matter": &filter.SubjectMatter,
		"dimension":      &filter.Dimension,
		"atomic":         &filter.Atomic,
		"not_form_genre": &filter.NotFormGenre,
		"defer":          &filter.Defer,
	}
	states := map[string]string{"pass": "true", "fail": "false", "absent": "absent"}

	for _, entry := range pb.GetStrings("criteria") {
		key, state, ok := strings.Cut(entry, ":")
		if !ok {
			return curation.ProvisionalFilter{}, errors.New("Invalid criteria filter")
		}
		if key == "person_class" {
			if state != "absent" && !types.ValidPersonClass(state) {
				return curation.ProvisionalFilter{}, errors.New("Invalid criteria filter")
			}
			filter.PersonClass = state
			continue
		}
		dst, knownKey := fields[key]
		sqlState, knownState := states[state]
		if !knownKey || !knownState {
			return curation.ProvisionalFilter{}, errors.New("Invalid criteria filter")
		}
		*dst = sqlState
	}

	verdict := pb.Get("verdict", "")
	switch verdict {
	case "", "none", "admit", "defer", "reject":
		filter.Verdict = verdict
	default:
		return curation.ProvisionalFilter{}, errors.New("Invalid verdict filter")
	}

	switch pb.Get("sort", "") {
	case "", "newest":
		filter.OldestFirst = false
	case "oldest":
		filter.OldestFirst = true
	default:
		return curation.ProvisionalFilter{}, errors.New("Invalid sort filter")
	}

	known := curation.ProvisionalStateValues()
	knownStates := make(map[string]struct{}, len(known))
	for _, state := range known {
		knownStates[state] = struct{}{}
	}
	seen := make(map[string]struct{})
	for _, state := range pb.GetStrings("state") {
		if _, ok := knownStates[state]; !ok {
			return curation.ProvisionalFilter{}, errors.New("Invalid state filter")
		}
		if _, dup := seen[state]; dup {
			continue
		}
		seen[state] = struct{}{}
		filter.States = append(filter.States, state)
	}
	return filter, nil
}

// PromoteTag promotes one provisional tag, recording the reason.
func (h *TagHandler) PromoteTag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil {
		http.Error(w, "Invalid id", http.StatusBadRequest)
		return
	}

	_, status, err := h.tag.Promote(ctx, id, tags.PromoteReasonHumanApprove)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "promote tag", err)
		return
	}

	switch status {
	case types.PromotePromoted:
		w.WriteHeader(http.StatusNoContent)
	case types.PromoteAlreadyPromoted:
		http.Error(w, "Tag is already promoted", http.StatusConflict)
	default:
		http.Error(w, "Tag not found", http.StatusNotFound)
	}
}

// DemoteTag withdraws a tag's standing at an operator's request.
func (h *TagHandler) DemoteTag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil {
		http.Error(w, "Invalid id", http.StatusBadRequest)
		return
	}

	_, status, err := h.tag.Demote(ctx, id, tags.DemotionOperator)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "demote tag", err)
		return
	}

	switch status {
	case types.DemoteDemoted:
		w.WriteHeader(http.StatusNoContent)
	case types.DemoteSeeded:
		http.Error(w, "Seeded values cannot be demoted", http.StatusConflict)
	case types.DemoteNotPromoted:
		http.Error(w, "Tag is not promoted", http.StatusConflict)
	default:
		http.Error(w, "Tag not found", http.StatusNotFound)
	}
}

// FoldTag folds one tag name onto another at an operator's request, the manual counterpart to an identity
// fold: the alias name's documents move onto the canonical value and the alias name leaves the store.
// Seeded values cannot be folded away, since the startup seeder would re-create them.
func (h *TagHandler) FoldTag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	var req FoldTagRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	alias := stripTags(strings.TrimSpace(req.Alias))
	canonical := stripTags(strings.TrimSpace(req.Canonical))
	if alias == "" || canonical == "" {
		http.Error(w, "Both names are required", http.StatusBadRequest)
		return
	}

	status, _, err := h.tag.Fold(ctx, alias, canonical)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "fold tag", err)
		return
	}

	switch status {
	case types.FoldApplied:
		w.WriteHeader(http.StatusNoContent)
	case types.FoldNotFound:
		http.Error(w, "Tag not found", http.StatusNotFound)
	case types.FoldSeeded:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Seeded values cannot be folded"})
	default:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "The target is gone or already an alias"})
	}
}

// RemoveAlias deletes one recorded alias, so the alias name stops resolving to its canonical tag. The
// canonical tag keeps its documents untouched; seeded aliases are refused, because the startup seeder
// would restore them.
func (h *TagHandler) RemoveAlias(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		http.Error(w, "Alias name is required", http.StatusBadRequest)
		return
	}

	status, err := h.tag.RemoveAlias(ctx, name)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "remove tag alias", err)
		return
	}

	switch status {
	case types.AliasRemoveRemoved:
		w.WriteHeader(http.StatusNoContent)
	case types.AliasRemoveSeeded:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Seeded aliases cannot be removed"})
	default:
		http.Error(w, "Alias not found", http.StatusNotFound)
	}
}

// PromoteAlias turns one recorded alias into a live tag and answers with the created tag. A name
// carrying a recorded operator split rule is refused with 409 and the rule's parts, since a ruled name
// must never become a tag. The canonical keeps its documents, so the promoted name starts empty.
func (h *TagHandler) PromoteAlias(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		http.Error(w, "Alias name is required", http.StatusBadRequest)
		return
	}

	promotion, err := h.tag.PromoteAlias(ctx, name)
	if err != nil {
		if isMatcherUnavailable(err) {
			matcherUnavailableResponse(w)
			return
		}
		writeServiceError(w, h.logger, reqID, "promote tag alias", err)
		return
	}

	switch promotion.Status {
	case types.AliasPromotePromoted:
		writeJSON(w, http.StatusCreated, TagResponse{
			ID:        promotion.Tag.ID,
			Name:      promotion.Tag.Name,
			Promoted:  promotion.Tag.PromotedAt.Valid,
			Seeded:    promotion.Tag.Seeded,
			Compound:  tags.ClassifyShape(promotion.Tag.Name) == tags.ShapeCompound,
			CreatedAt: tagCreatedAt(promotion.Tag.CreatedAt),
		})
	case types.AliasPromoteNotFound:
		http.Error(w, "Alias not found", http.StatusNotFound)
	case types.AliasPromoteRuled:
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "The alias name carries a split rule and cannot become a tag",
			"name":  name,
			"parts": promotion.Parts,
		})
	default:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "The alias cannot be promoted to a tag"})
	}
}

// CompositionDecision applies an operator's split or keep decision over one provisional compound.
func (h *TagHandler) CompositionDecision(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil {
		http.Error(w, "Invalid id", http.StatusBadRequest)
		return
	}

	var req CompositionDecisionRequest
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if len(req.Parts) > maxCompositionParts {
		http.Error(w, "Too many components", http.StatusBadRequest)
		return
	}

	status, err := h.tag.ApplyCompositionDecision(ctx, id, strings.TrimSpace(req.Disposition), req.Parts)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "apply composition decision", err)
		return
	}

	switch status {
	case types.CompositionApplied:
		w.WriteHeader(http.StatusNoContent)
	case types.CompositionNotFound:
		http.Error(w, "Tag not found", http.StatusNotFound)
	case types.CompositionNotProvisional:
		http.Error(w, "Tag is already promoted", http.StatusConflict)
	case types.CompositionConflict:
		http.Error(w, "Tag changed while the decision was applied", http.StatusConflict)
	default:
		http.Error(w, "Invalid composition decision", http.StatusBadRequest)
	}
}

// SplitTag replaces the named live tag with the parts an editor names: the parts are created, the tag's
// documents are re-pointed onto them, and the tag is deleted. Seeded values are refused because the
// startup seeder would re-create them; promoted values are split in place.
func (h *TagHandler) SplitTag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	var req SplitTagRequest
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	name := stripTags(strings.TrimSpace(req.Name))
	if name == "" {
		http.Error(w, "Tag name is required", http.StatusBadRequest)
		return
	}
	if len(req.Parts) > maxCompositionParts {
		http.Error(w, "Too many components", http.StatusBadRequest)
		return
	}

	status, err := h.tag.Split(ctx, name, req.Parts)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "split tag", err)
		return
	}

	switch status {
	case types.CompositionApplied:
		w.WriteHeader(http.StatusNoContent)
	case types.CompositionNotFound:
		http.Error(w, "Tag not found", http.StatusNotFound)
	case types.CompositionSeeded:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Seeded values cannot be split"})
	case types.CompositionConflict:
		http.Error(w, "Tag changed while the split was applied", http.StatusConflict)
	default:
		http.Error(w, "Invalid split decision", http.StatusBadRequest)
	}
}

// RetireTag removes one provisional tag without blocklisting its name.
func (h *TagHandler) RetireTag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil {
		http.Error(w, "Invalid id", http.StatusBadRequest)
		return
	}

	status, err := h.tag.Retire(ctx, id)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "retire tag", err)
		return
	}

	switch status {
	case types.RetireRetired:
		w.WriteHeader(http.StatusNoContent)
	case types.RetireNotFound:
		http.Error(w, "Tag not found", http.StatusNotFound)
	default:
		http.Error(w, "Use demote for a promoted tag", http.StatusConflict)
	}
}

// AcceptTag waives one provisional tag's review deferral so the ordinary promotion floor decides it.
func (h *TagHandler) AcceptTag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil {
		http.Error(w, "Invalid id", http.StatusBadRequest)
		return
	}

	status, err := h.tag.Accept(ctx, id)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "accept tag", err)
		return
	}

	switch status {
	case types.AcceptApplied:
		w.WriteHeader(http.StatusNoContent)
	case types.AcceptNotFound:
		http.Error(w, "Tag not found", http.StatusNotFound)
	case types.AcceptNotProvisional:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Tag is already promoted"})
	case types.AcceptAlready:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Tag is already accepted"})
	case types.AcceptNotDeferred:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Tag is not deferred to review"})
	default:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Another review concern still holds this tag"})
	}
}

// KeepDemotedTag records the operator's decision to keep one demoted value demoted, withdrawing the
// floor-recovery prompt and removing the row from the automatic promotion worklist.
func (h *TagHandler) KeepDemotedTag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil {
		http.Error(w, "Invalid id", http.StatusBadRequest)
		return
	}

	status, err := h.tag.KeepDemoted(ctx, id)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "keep tag demoted", err)
		return
	}

	switch status {
	case types.KeepDemotedApplied:
		w.WriteHeader(http.StatusNoContent)
	case types.KeepDemotedNotFound:
		http.Error(w, "Tag not found", http.StatusNotFound)
	case types.KeepDemotedNotDemoted:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Tag is not demoted"})
	case types.KeepDemotedNotEligible:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Operator demotions are never re-derived"})
	case types.KeepDemotedAccepted:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Tag is accepted and awaiting promotion"})
	case types.KeepDemotedAlready:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Tag is already kept demoted"})
	default:
		http.Error(w, "Unknown keep-demoted status", http.StatusInternalServerError)
	}
}

// RestoreTag clears one verdict-driven demotion and enqueues the fresh re-judge that decides the value
// under the current rules, returning the batch that carries it.
func (h *TagHandler) RestoreTag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil {
		http.Error(w, "Invalid id", http.StatusBadRequest)
		return
	}

	spec, err := task.NewBatchSpec(types.Batch.Origin.API, "")
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	var batchID string
	var alreadyQueued bool
	status, err := h.tag.Restore(ctx, id, func() error {
		var enqueueErr error
		batchID, alreadyQueued, enqueueErr = h.rejudge.Enqueue(ctx, spec, id, tags.RejudgeScopeQuality)
		return enqueueErr
	})
	if err != nil {
		writeServiceError(w, h.logger, reqID, "restore tag", err)
		return
	}

	switch status {
	case types.RestoreApplied:
	case types.RestoreNotFound:
		http.Error(w, "Tag not found", http.StatusNotFound)
		return
	case types.RestoreNotDemoted:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Tag is not demoted"})
		return
	default:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "This demotion is not rule-driven and cannot be restored"})
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"batch_id":       batchID,
		"already_queued": alreadyQueued,
	})
}

// RestoreVerdictDemoted restores one bounded page of rule-driven demotions and enqueues their fresh
// re-judges in one batch, returning how many were restored and how many matching values remain for a
// follow-up call.
func (h *TagHandler) RestoreVerdictDemoted(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	limit := h.getConfig().Enricher.TagReconcile.MaxRejudge
	spec, err := task.NewBatchSpec(types.Batch.Origin.API, "")
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	var batchID string
	var alreadyQueued bool
	restored, remaining, err := h.tag.RestoreVerdictDemoted(ctx, limit, func(ids []int64) error {
		var enqueueErr error
		batchID, alreadyQueued, enqueueErr = h.rejudge.EnqueueMany(ctx, spec, ids, tags.RejudgeScopeQuality)
		return enqueueErr
	})
	if err != nil {
		writeServiceError(w, h.logger, reqID, "restore verdict-demoted tags", err)
		return
	}
	if restored == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"restored": 0, "remaining": 0})
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"restored":       restored,
		"remaining":      remaining,
		"batch_id":       batchID,
		"already_queued": alreadyQueued,
	})
}

// SeparateTag records the operator's decision that one identity-held provisional tag names its own value,
// clearing the hold so the ordinary review and promotion rules decide it.
func (h *TagHandler) SeparateTag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil {
		http.Error(w, "Invalid id", http.StatusBadRequest)
		return
	}

	status, err := h.tag.Separate(ctx, id)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "separate tag", err)
		return
	}

	switch status {
	case types.SeparateApplied:
		w.WriteHeader(http.StatusNoContent)
	case types.SeparateNotFound:
		http.Error(w, "Tag not found", http.StatusNotFound)
	case types.SeparateNotProvisional:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Tag is already promoted"})
	default:
		writeJSON(w, http.StatusConflict, map[string]string{"error": "No identity hold to separate from"})
	}
}

// RejudgeTag enqueues one on-demand re-judge of a tag's quality verdict or its composition verdict.
func (h *TagHandler) RejudgeTag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(strings.TrimSpace(idStr), 10, 64)
	if err != nil {
		http.Error(w, "Invalid id", http.StatusBadRequest)
		return
	}

	var req RejudgeTagRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	scope := tags.RejudgeScope(strings.TrimSpace(req.Scope))
	if !scope.Valid() {
		http.Error(w, "Invalid re-judge scope", http.StatusBadRequest)
		return
	}

	tag, err := h.tag.Get(ctx, id)
	if err != nil {
		if errs.KindOf(err) == errs.KindNotFound {
			http.Error(w, "Tag not found", http.StatusNotFound)
			return
		}
		writeServiceError(w, h.logger, reqID, "load tag for re-judge", err)
		return
	}
	switch scope {
	case tags.RejudgeScopeComposition:
		if tags.ClassifyShape(tag.Name) != tags.ShapeCompound {
			http.Error(w, "Tag is not a compound", http.StatusConflict)
			return
		}
	case tags.RejudgeScopeQuality:
		verdicts, err := h.tag.LatestQualityEventsForNames(ctx, []string{tag.Name})
		if err != nil {
			writeServiceError(w, h.logger, reqID, "tag re-judge verdict", err)
			return
		}
		if len(verdicts) > 0 {
			http.Error(w, "Tag already carries a current verdict", http.StatusConflict)
			return
		}
	}

	spec, err := task.NewBatchSpec(types.Batch.Origin.API, "")
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	batchID, alreadyQueued, err := h.rejudge.Enqueue(ctx, spec, id, scope)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "enqueue tag rejudge", err)
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"batch_id":       batchID,
		"already_queued": alreadyQueued,
	})
}

// ReevaluateIdentity enqueues a fresh identity sweep for the vocabulary.
func (h *TagHandler) ReevaluateIdentity(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	spec, err := task.NewBatchSpec(types.Batch.Origin.API, "")
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	batchID, alreadyQueued, err := h.identity.Enqueue(ctx, spec)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "enqueue tag identity run", err)
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"batch_id":       batchID,
		"already_queued": alreadyQueued,
	})
}

// ReevaluateAudit enqueues a fresh completeness audit for the vocabulary.
func (h *TagHandler) ReevaluateAudit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	spec, err := task.NewBatchSpec(types.Batch.Origin.API, "")
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	batchID, alreadyQueued, err := h.audit.Enqueue(ctx, spec)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "enqueue tag audit run", err)
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"batch_id":       batchID,
		"already_queued": alreadyQueued,
	})
}

// ListSiblings serves the latest measurement run's near-contained tag pairs for review. The optional q
// narrows the pairs whose names contain it. Containment carries no automatic action, so the endpoint is
// read-only: nothing merges, holds, or demotes from these readings.
func (h *TagHandler) ListSiblings(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	pb := GetParamBag(r)
	if pb == nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	q := pb.Get("q", "")
	limit := pb.GetInt64("limit", 50, 1, 100)
	offset := pb.GetInt64("offset", 0, 0, 100000)

	snapshot, err := h.tag.ListSiblings(ctx, q)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "list sibling readings", err)
		return
	}

	readings := snapshot.Readings
	total := int64(len(readings))
	start := min(int(offset), len(readings))
	end := min(start+int(limit), len(readings))
	page := readings[start:end]

	responses := make([]SiblingReadingResponse, len(page))
	for i, s := range page {
		responses[i] = SiblingReadingResponse{
			A:           s.A,
			B:           s.B,
			Containment: s.Containment,
			MassA:       s.MassA,
			MassB:       s.MassB,
			Gray:        s.Gray,
		}
	}

	writeJSON(w, http.StatusOK, SiblingListResponse{
		RunID:      snapshot.RunID,
		SnapshotAt: snapshot.SnapshotAt,
		Absent:     snapshot.Absent,
		Results:    responses,
		Total:      total,
	})
}

// ListAuditFlags serves one page of flagged documents, newest matching flag first, each card carrying
// the document's current tags and its open coverage flags. The optional q narrows to tag names containing
// the text; class and source narrow to those exact values; pagination pages documents.
func (h *TagHandler) ListAuditFlags(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	pb := GetParamBag(r)
	if pb == nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	q := pb.Get("q", "")
	class := pb.Get("class", "")
	source := pb.Get("source", "")
	if class != "" && class != string(tags.CoverageGray) && class != string(tags.CoverageMissing) {
		http.Error(w, "Invalid class filter", http.StatusBadRequest)
		return
	}
	if source != "" && source != string(tags.CoverageSourceTrigger) && source != string(tags.CoverageSourceLexical) {
		http.Error(w, "Invalid source filter", http.StatusBadRequest)
		return
	}
	limit := pb.GetInt64("limit", 50, 1, 100)
	offset := pb.GetInt64("offset", 0, 0, 100000)

	cards, totals, err := h.audit.ListCards(ctx, q, class, source, int32(limit), int32(offset))
	if err != nil {
		writeServiceError(w, h.logger, reqID, "list coverage documents", err)
		return
	}

	results := make([]CoverageCardResponse, len(cards))
	for i, c := range cards {
		flags := make([]CoverageFlagResponse, len(c.Flags))
		for j, f := range c.Flags {
			flags[j] = CoverageFlagResponse{
				ID:        f.ID,
				TagName:   f.TagName,
				Class:     f.Class,
				Source:    f.Source,
				CreatedAt: f.CreatedAt,
			}
		}
		results[i] = CoverageCardResponse{
			DocumentID:    c.DocumentID,
			DocumentUUID:  c.DocumentUUID,
			DocumentTitle: c.DocumentTitle,
			FlaggedAt:     c.FlaggedAt,
			CurrentTags:   c.CurrentTags,
			Flags:         flags,
		}
	}

	writeJSON(w, http.StatusOK, CoverageCardListResponse{
		Results:    results,
		Total:      totals.DocumentCount,
		TotalFlags: totals.FlagCount,
	})
}

// ApplyAuditFlag confirms a coverage flag, attaching the dimension to the document.
func (h *TagHandler) ApplyAuditFlag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	var req CoverageFlagActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if err := h.audit.ApplyFlag(ctx, req.DocumentID, req.TagName); err != nil {
		writeServiceError(w, h.logger, reqID, "apply coverage flag", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DismissAuditFlag records the operator's not-applies outcome for a coverage flag.
func (h *TagHandler) DismissAuditFlag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	var req CoverageFlagActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if err := h.audit.DismissFlag(ctx, req.DocumentID, req.TagName); err != nil {
		writeServiceError(w, h.logger, reqID, "dismiss coverage flag", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// CreateAuditValue registers a missing flagged dimension through the normal tag-creation path: the value
// is born provisionally with pending identity evidence, and the fill lands on a later audit pass.
func (h *TagHandler) CreateAuditValue(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	var req CreateAuditValueRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	name := stripTags(strings.TrimSpace(req.TagName))
	if name == "" {
		http.Error(w, "Tag name is required", http.StatusBadRequest)
		return
	}

	if _, err := h.tag.CreateAndUnblock(ctx, []string{name}); err != nil {
		if isMatcherUnavailable(err) {
			matcherUnavailableResponse(w)
			return
		}
		writeServiceError(w, h.logger, reqID, "create audited value", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListDeleted serves the paged deleted-tag records.
func (h *TagHandler) ListDeleted(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	pb := GetParamBag(r)
	if pb == nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	q := pb.Get("q", "")
	limit := pb.GetInt64("limit", 50, 1, 100)
	offset := pb.GetInt64("offset", 0, 0, 100000)

	rows, total, err := h.tag.ListDeleted(ctx, q, int32(limit), int32(offset))
	if err != nil {
		writeServiceError(w, h.logger, reqID, "list deleted tags", err)
		return
	}

	responses := make([]DeletedTagResponse, len(rows))
	for i, t := range rows {
		responses[i] = DeletedTagResponse{
			Name:      t.Name,
			Kind:      t.Kind,
			DeletedAt: t.DeletedAt,
		}
	}

	writeJSON(w, http.StatusOK, DeletedTagListResponse{Results: responses, Total: total})
}

// RestoreDeleted unblocks one deleted tag name.
func (h *TagHandler) RestoreDeleted(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		http.Error(w, "Tag name is required", http.StatusBadRequest)
		return
	}

	row, err := h.tag.RestoreDeleted(ctx, name)
	if err != nil {
		if isMatcherUnavailable(err) {
			matcherUnavailableResponse(w)
			return
		}
		writeServiceError(w, h.logger, reqID, "restore deleted tag", err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"name": row.Name, "kind": row.Kind})
}

// ListSplitRules lists one page of the standing operator split rules the emission gate applies, filtered
// by compound name through the optional q.
func (h *TagHandler) ListSplitRules(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	pb := GetParamBag(r)
	if pb == nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	q := pb.Get("q", "")
	limit := pb.GetInt64("limit", 50, 1, 100)
	offset := pb.GetInt64("offset", 0, 0, 100000)

	rows, total, err := h.tag.ListOperatorSplits(ctx, q, int32(limit), int32(offset))
	if err != nil {
		writeServiceError(w, h.logger, reqID, "list split rules", err)
		return
	}

	responses := make([]SplitRuleResponse, len(rows))
	for i, row := range rows {
		responses[i] = SplitRuleResponse{
			Candidate: row.Candidate,
			Parts:     row.Parts,
			CreatedAt: row.CreatedAt,
		}
	}

	writeJSON(w, http.StatusOK, SplitRuleListResponse{Results: responses, Total: total})
}

// RevertSplitRule removes one recorded operator split rule, so future emissions of the compound are judged
// again instead of being replaced by the recorded parts.
func (h *TagHandler) RevertSplitRule(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		http.Error(w, "Tag name is required", http.StatusBadRequest)
		return
	}

	status, err := h.tag.RevertOperatorSplit(ctx, name)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "revert split rule", err)
		return
	}

	switch status {
	case types.CompositionReverted:
		w.WriteHeader(http.StatusNoContent)
	case types.CompositionNotFound:
		http.Error(w, "Split rule not found", http.StatusNotFound)
	default:
		http.Error(w, "Split rule cannot be reverted", http.StatusConflict)
	}
}

// TagListResponse is one page of the tag listing.
type TagListResponse struct {
	Results []TagResponse `json:"results"`
	Total   int64         `json:"total"`
}

// SplitRuleResponse is one standing operator split rule: the compound future emissions replace and the
// parts applied in its place.
type SplitRuleResponse struct {
	Candidate string    `json:"candidate"`
	Parts     []string  `json:"parts"`
	CreatedAt time.Time `json:"created_at"`
}

// SplitRuleListResponse is one page of standing operator split rules.
type SplitRuleListResponse struct {
	Results []SplitRuleResponse `json:"results"`
	Total   int64               `json:"total"`
}

// DeletedTagResponse is one deleted-tag record as the API shows it: the name, its kind (an operator
// block), and when.
type DeletedTagResponse struct {
	Name      string    `json:"name"`
	Kind      string    `json:"kind"`
	DeletedAt time.Time `json:"deleted_at"`
}

// DeletedTagListResponse is one page of deleted-tag records.
type DeletedTagListResponse struct {
	Results []DeletedTagResponse `json:"results"`
	Total   int64                `json:"total"`
}

// TagQualityCriteriaView is the API view of the judge's rubric answers; a nil answer had no signal in the
// stored payload. CompositionKept mirrors the stored shape: nil on an ordinary row and true on a row the
// composition gate decided to keep, which carries no dimension key.
type TagQualityCriteriaView struct {
	SubjectMatter   *bool   `json:"subject_matter"`
	Dimension       *bool   `json:"dimension"`
	PersonClass     *string `json:"person_class"`
	Atomic          *bool   `json:"atomic"`
	NotFormGenre    *bool   `json:"not_form_genre"`
	Defer           *bool   `json:"defer"`
	CompositionKept *bool   `json:"composition_keep"`
}

// TagQualityVerdictInfo is the latest recorded quality verdict for a
// provisional tag: the pass flag, the recorded outcome (absent on rows
// predating the outcome column), its criteria (nil when unjudged) and the
// model.
type TagQualityVerdictInfo struct {
	Pass      bool                    `json:"pass"`
	Outcome   string                  `json:"outcome,omitempty"`
	Criteria  *TagQualityCriteriaView `json:"criteria"`
	Model     string                  `json:"model,omitempty"`
	VerdictAt time.Time               `json:"verdict_at"`
}

// ProvisionalTagResponse describes a tag awaiting review, with its latest verdict and what keeps it
// provisional. AcceptedAt is set whenever an operator acceptance is stamped: the waiver is durable, so a
// later verdict never re-opens the deferral it waived. FloorReached marks a demoted value whose current
// verdict defers, whose live mass has reached the recurrence floor, and that no identity or composition
// hold withholds, so the queue offers the recovery actions. CriteriaDisagreement carries the current
// verdict's non-admission reason beside an acceptance, so the queue can show that the operator decision
// outranks the fresh judgment. IdentityFoldClass carries the judge's fold-relation class behind the
// identity hold, empty when the hold has none or predates it. IdentityPairPartner, IdentityPairRelation
// and IdentityPairCanonical carry the latest decided same-intent pair under the current rule set — the
// partner label, the judged relation and, for a same_concept pair, the canonical winner label. The first
// two are empty when the name has no decided pair; the canonical is also empty when the relation is not
// same_concept or is a tie.
type ProvisionalTagResponse struct {
	ID                    int64                  `json:"id"`
	Name                  string                 `json:"name"`
	DocumentCount         int64                  `json:"document_count"`
	CreatedAt             time.Time              `json:"created_at"`
	Verdict               *TagQualityVerdictInfo `json:"verdict"`
	PendingIdentity       int64                  `json:"pending_identity"`
	IdentityHold          string                 `json:"identity_hold,omitempty"`
	IdentityFoldClass     string                 `json:"identity_fold_class,omitempty"`
	IdentityPairPartner   string                 `json:"identity_pair_partner,omitempty"`
	IdentityPairRelation  string                 `json:"identity_pair_relation,omitempty"`
	IdentityPairCanonical string                 `json:"identity_pair_canonical,omitempty"`
	CompositionHold       string                 `json:"composition_hold,omitempty"`
	CompositionReason     string                 `json:"composition_reason,omitempty"`
	CompositionAction     tags.CompositionAction `json:"composition_action,omitempty"`
	CompositionParts      []string               `json:"composition_parts,omitempty"`
	DemotedAt             *time.Time             `json:"demoted_at,omitempty"`
	DemotedReason         string                 `json:"demoted_reason,omitempty"`
	AcceptedAt            *time.Time             `json:"accepted_at,omitempty"`
	StandingSource        string                 `json:"standing_source,omitempty"`
	FloorReached          bool                   `json:"floor_reached,omitempty"`
	CriteriaDisagreement  string                 `json:"criteria_disagreement,omitempty"`
	Compound              bool                   `json:"compound,omitempty"`
}

// compositionView is one candidate's latest composition journal row as the queue reads it: the recorded
// reason, the action class derived from the reason and reading source, and the parts that a split or an
// apply-alongside keep carries.
type compositionView struct {
	Reason string
	Action tags.CompositionAction
	Parts  []string
}

// ProvisionalTagListResponse is one page of provisional tags: the filtered total for the review queue's
// pager, the queue-level pending identity count that decides the reevaluation affordance, and also the
// canonical review-state values the filter accepts, plus the optional per-state facet counts that the
// review menu reads.
type ProvisionalTagListResponse struct {
	Results              []ProvisionalTagResponse `json:"results"`
	Total                int64                    `json:"total"`
	PendingIdentityTotal int64                    `json:"pending_identity_total"`
	StateValues          []string                 `json:"state_values"`
	StateFacets          map[string]int64         `json:"state_facets,omitempty"`
}

// ProvisionalTagCountsResponse is the review queue's counts without a page: the filtered total for the
// badge, the queue-level pending identity count that drives the reevaluation affordance, plus the optional
// per-state facet counts that the Review state menu reads.
type ProvisionalTagCountsResponse struct {
	Total                int64            `json:"total"`
	PendingIdentityTotal int64            `json:"pending_identity_total"`
	StateFacets          map[string]int64 `json:"state_facets,omitempty"`
}

// CreateTagRequest is the body of POST /api/v1/tags.
type CreateTagRequest struct {
	Name string `json:"name"`
}

// TagCreateResult is one outcome of a create request: the name the store resolved, its id when a row
// exists, and the outcome — created, conflict, invalid, apply, or alias.
type TagCreateResult struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

// TagCreateResponse is the outcome of creating one name: a name carrying a recorded operator split rule
// is replaced by its parts, so a single request can carry several results.
type TagCreateResponse struct {
	Results []TagCreateResult `json:"results"`
}

// FoldTagRequest is the body of POST /api/v1/tags/fold: the name that folds away and the canonical
// value it folds onto.
type FoldTagRequest struct {
	Alias     string `json:"alias"`
	Canonical string `json:"canonical"`
}

// CompositionDecisionRequest is the body of POST /api/v1/tags/{id}/composition: the disposition and,
// for a split or an apply-alongside keep, the parts.
type CompositionDecisionRequest struct {
	Disposition string   `json:"disposition"`
	Parts       []string `json:"parts"`
}

// SplitTagRequest is the body of POST /api/v1/tags/split: the tag to replace and the components that
// replace it.
type SplitTagRequest struct {
	Name  string   `json:"name"`
	Parts []string `json:"parts"`
}

// RejudgeTagRequest is the body of POST /api/v1/tags/{id}/rejudge: which judge to re-run.
type RejudgeTagRequest struct {
	Scope string `json:"scope"`
}

// CoverageFlagResponse is one open coverage flag as the API shows it: the proposed tag with its coverage
// class, source and flag time.
type CoverageFlagResponse struct {
	ID        int64     `json:"id"`
	TagName   string    `json:"tag_name"`
	Class     string    `json:"class"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
}

// CoverageCardResponse is one flagged document as the API shows it: its identity, the newest matching
// flag's time, the tags the document already carries, and its open coverage flags.
type CoverageCardResponse struct {
	DocumentID    int64                  `json:"document_id"`
	DocumentUUID  string                 `json:"document_uuid"`
	DocumentTitle string                 `json:"document_title"`
	FlaggedAt     time.Time              `json:"flagged_at"`
	CurrentTags   []string               `json:"current_tags"`
	Flags         []CoverageFlagResponse `json:"flags"`
}

// CoverageCardListResponse is one page of flagged documents: results carries the cards, total the flagged-
// document count across all pages, and total_flags the open-flag count under the same filters.
type CoverageCardListResponse struct {
	Results    []CoverageCardResponse `json:"results"`
	Total      int64                  `json:"total"`
	TotalFlags int64                  `json:"total_flags"`
}

// SiblingReadingResponse is one near-contained tag pair, A holding nearly all of B's documents: containment
// is the fraction of B's live documents that A also holds, and the masses are those live document counts.
type SiblingReadingResponse struct {
	A           string  `json:"a"`
	B           string  `json:"b"`
	Containment float64 `json:"containment"`
	MassA       int64   `json:"mass_a"`
	MassB       int64   `json:"mass_b"`
	Gray        bool    `json:"gray"`
}

// SiblingListResponse is the latest measurement run's containment readings with the run identity they came
// from; Absent marks the zero-data state where no measurement run exists yet.
type SiblingListResponse struct {
	RunID      string                   `json:"run_id,omitempty"`
	SnapshotAt time.Time                `json:"snapshot_at,omitzero"`
	Absent     bool                     `json:"absent"`
	Results    []SiblingReadingResponse `json:"results"`
	Total      int64                    `json:"total"`
}

// CoverageFlagActionRequest is the body of the coverage flag apply and dismiss actions.
type CoverageFlagActionRequest struct {
	DocumentID int64  `json:"document_id"`
	TagName    string `json:"tag_name"`
}

// CreateAuditValueRequest is the body of the coverage create-value action: it names the missing dimension to
// register and carries no document, since the value is a vocabulary addition.
type CreateAuditValueRequest struct {
	TagName string `json:"tag_name"`
}

// UpdateTagRequest is the body of a tag rename.
type UpdateTagRequest struct {
	Name string `json:"name"`
}
