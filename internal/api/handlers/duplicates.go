package handlers

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/service"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/types"
)

// DuplicatesHandler is the duplicate-review API: the open candidate-pair list, the on-demand scan trigger
// and the keep / not-a-duplicate decisions.
type DuplicatesHandler struct {
	svc    *service.Duplicates
	logger *log.Logger
}

// NewDuplicatesHandler wires the handler to the duplicate-review service and the request logger.
func NewDuplicatesHandler(svc *service.Duplicates, logger *log.Logger) *DuplicatesHandler {
	return &DuplicatesHandler{svc: svc, logger: logger}
}

// DuplicatePairResponse is one open candidate duplicate pair as the API shows it: both documents' identity
// and size, the per-signal scores, the exact-identity tier flags, and the review cluster the pair belongs
// to within the returned page. AuthorJaccard is null when either document carries no author data.
type DuplicatePairResponse struct {
	ID                  int64     `json:"id"`
	Cluster             int32     `json:"cluster"`
	DocAID              int64     `json:"doc_a_id"`
	DocAUUID            string    `json:"doc_a_uuid"`
	DocATitle           string    `json:"doc_a_title"`
	DocACharCount       int32     `json:"doc_a_char_count"`
	DocBID              int64     `json:"doc_b_id"`
	DocBUUID            string    `json:"doc_b_uuid"`
	DocBTitle           string    `json:"doc_b_title"`
	DocBCharCount       int32     `json:"doc_b_char_count"`
	Jaccard             float64   `json:"jaccard"`
	Containment         float64   `json:"containment"`
	TitleJaccard        float64   `json:"title_jaccard"`
	AuthorJaccard       *float64  `json:"author_jaccard"`
	SameMD5             bool      `json:"same_md5"`
	SameSHA512          bool      `json:"same_sha512"`
	SameTextHash        bool      `json:"same_text_hash"`
	DetectorFingerprint string    `json:"detector_fingerprint"`
	FirstSeenAt         time.Time `json:"first_seen_at"`
	LastSeenAt          time.Time `json:"last_seen_at"`
}

// DuplicatePairListResponse is one page of open candidate pairs: results carries the pairs ordered by
// exact Jaccard descending and total the open-pair count across all pages under the same filters.
type DuplicatePairListResponse struct {
	Results []DuplicatePairResponse `json:"results"`
	Total   int64                   `json:"total"`
}

// DuplicateDecisionRequest is the body of a review decision: the pair's internal document ids in either
// order and the action, keep_a, keep_b or not_duplicate.
type DuplicateDecisionRequest struct {
	DocAID int64  `json:"doc_a_id"`
	DocBID int64  `json:"doc_b_id"`
	Action string `json:"action"`
}

// List serves one page of open candidate duplicate pairs ordered by exact Jaccard descending. The optional
// q narrows to pairs where either document's title contains the text, min_score drops pairs below that
// exact Jaccard, and limit/offset page the result: limit defaults to 50, and limit or offset values
// outside 1..100 and 0..1000000 fall back to their defaults.
func (h *DuplicatesHandler) List(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)
	pb := GetParamBag(r)
	if pb == nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	minScore := 0.0
	if raw := pb.Get("min_score", ""); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || v < 0 || v > 1 {
			http.Error(w, "Invalid min_score filter", http.StatusBadRequest)
			return
		}
		minScore = v
	}
	titlePattern := ""
	if q := pb.Get("q", ""); q != "" {
		titlePattern = database.LikeContains(q)
	}
	limit := pb.GetInt64("limit", 50, 1, 100)
	offset := pb.GetInt64("offset", 0, 0, 1_000_000)

	pairs, total, err := h.svc.List(ctx, titlePattern, minScore, int32(limit), int32(offset))
	if err != nil {
		writeServiceError(w, h.logger, reqID, "list duplicate pairs", err)
		return
	}
	results := make([]DuplicatePairResponse, len(pairs))
	for i, pair := range pairs {
		resp := DuplicatePairResponse{
			ID:                  pair.ID,
			Cluster:             pair.Cluster,
			DocAID:              pair.DocAID,
			DocAUUID:            pair.DocAUUID,
			DocATitle:           pair.DocATitle,
			DocACharCount:       pair.DocACharCount,
			DocBID:              pair.DocBID,
			DocBUUID:            pair.DocBUUID,
			DocBTitle:           pair.DocBTitle,
			DocBCharCount:       pair.DocBCharCount,
			Jaccard:             pair.Jaccard,
			Containment:         pair.Containment,
			TitleJaccard:        pair.TitleJaccard,
			SameMD5:             pair.SameMD5,
			SameSHA512:          pair.SameSHA512,
			SameTextHash:        pair.SameTextHash,
			DetectorFingerprint: pair.DetectorFingerprint,
			FirstSeenAt:         pair.FirstSeenAt,
			LastSeenAt:          pair.LastSeenAt,
		}
		if pair.AuthorJaccard.Valid {
			score := pair.AuthorJaccard.Float64
			resp.AuthorJaccard = &score
		}
		results[i] = resp
	}
	writeJSON(w, http.StatusOK, DuplicatePairListResponse{Results: results, Total: total})
}

// Scan queues one on-demand duplicate sweep and answers 202 with its batch id; a sweep already queued or
// running holds the constant dedup key and answers 409.
func (h *DuplicatesHandler) Scan(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	spec, err := task.NewBatchSpec(types.Batch.Origin.API, "")
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	batchID, err := h.svc.EnqueueScan(ctx, spec)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "enqueue duplicate scan", err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"batch_id": batchID})
	h.logger.Info(reqID, "duplicate scan queued (batch %s)", batchID)
}

// Decide records the operator's review outcome for one open candidate pair and answers 204. Unknown
// actions and malformed bodies answer 400, a pair that is not an open candidate 404, and a pair already
// decided against unchanged text 409.
func (h *DuplicatesHandler) Decide(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	var req DuplicateDecisionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	if err := h.svc.Decide(ctx, req.DocAID, req.DocBID, req.Action); err != nil {
		writeServiceError(w, h.logger, reqID, "record duplicate decision", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
