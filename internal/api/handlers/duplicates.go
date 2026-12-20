package handlers

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/service"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/types"
)

// DuplicatesHandler is the duplicate-review API: the open candidate-pair list, the on-demand scan trigger
// and the keep / not-a-duplicate decisions.
type DuplicatesHandler struct {
	svc       *service.Duplicates
	logger    *log.Logger
	getConfig func() *config.Config
}

// NewDuplicatesHandler wires the handler to the duplicate-review service, the request logger and the
// configuration loader that supplies the configured fuzzy-match threshold.
func NewDuplicatesHandler(svc *service.Duplicates, logger *log.Logger, getConfig func() *config.Config) *DuplicatesHandler {
	return &DuplicatesHandler{svc: svc, logger: logger, getConfig: getConfig}
}

// DuplicatePairResponse is one open candidate duplicate pair as the API shows it: both documents' identity
// and metadata, the per-signal scores, the exact-identity tier flags, and the review group the pair belongs
// to across the whole filtered open queue. AuthorJaccard is null when either document carries no author
// data; CreatedAt is null when the document row carries no creation time.
type DuplicatePairResponse struct {
	ID                  int64      `json:"id"`
	GroupID             int32      `json:"group_id"`
	GroupDocs           int32      `json:"group_docs"`
	GroupPairs          int32      `json:"group_pairs"`
	DocAID              int64      `json:"doc_a_id"`
	DocAUUID            string     `json:"doc_a_uuid"`
	DocATitle           string     `json:"doc_a_title"`
	DocAOriginalType    string     `json:"doc_a_original_type"`
	DocAFileSize        int64      `json:"doc_a_file_size"`
	DocAPageCount       int32      `json:"doc_a_page_count"`
	DocACreatedAt       *time.Time `json:"doc_a_created_at"`
	DocAHasThumbnail    bool       `json:"doc_a_has_thumbnail"`
	DocBID              int64      `json:"doc_b_id"`
	DocBUUID            string     `json:"doc_b_uuid"`
	DocBTitle           string     `json:"doc_b_title"`
	DocBOriginalType    string     `json:"doc_b_original_type"`
	DocBFileSize        int64      `json:"doc_b_file_size"`
	DocBPageCount       int32      `json:"doc_b_page_count"`
	DocBCreatedAt       *time.Time `json:"doc_b_created_at"`
	DocBHasThumbnail    bool       `json:"doc_b_has_thumbnail"`
	Jaccard             float64    `json:"jaccard"`
	Containment         float64    `json:"containment"`
	TitleJaccard        float64    `json:"title_jaccard"`
	AuthorJaccard       *float64   `json:"author_jaccard"`
	SameMD5             bool       `json:"same_md5"`
	SameSHA512          bool       `json:"same_sha512"`
	SameTextHash        bool       `json:"same_text_hash"`
	DetectorFingerprint string     `json:"detector_fingerprint"`
	FirstSeenAt         time.Time  `json:"first_seen_at"`
	LastSeenAt          time.Time  `json:"last_seen_at"`
}

// DuplicateScanStatusResponse is the sweep status block of the pair list: idle when no sweep is live,
// queued or running otherwise, with the live batch id (empty when idle) and the completion time of the
// latest completed sweep (null when none completed yet).
type DuplicateScanStatusResponse struct {
	State           string     `json:"state"`
	BatchID         string     `json:"batch_id"`
	LastCompletedAt *time.Time `json:"last_completed_at"`
}

// DuplicatePairListResponse is one page of open candidate pairs: results carries the pairs ordered by
// exact Jaccard descending, total the open-pair count across all pages under the same filters, scan the
// latest sweep status and threshold the configured fuzzy-match minimum.
type DuplicatePairListResponse struct {
	Results   []DuplicatePairResponse     `json:"results"`
	Total     int64                       `json:"total"`
	Scan      DuplicateScanStatusResponse `json:"scan"`
	Threshold float64                     `json:"threshold"`
}

// DuplicateDecisionRequest is the body of a review decision: the pair's internal document ids in either
// order and the action, keep_a, keep_b or not_duplicate.
type DuplicateDecisionRequest struct {
	DocAID int64  `json:"doc_a_id"`
	DocBID int64  `json:"doc_b_id"`
	Action string `json:"action"`
}

// List serves one page of open candidate duplicate pairs ordered by exact Jaccard descending, together with
// the sweep status block and the configured fuzzy-match threshold. The optional q narrows to pairs where
// either document's title contains the text, min_score drops pairs below that exact Jaccard, exact_only
// keeps pairs whose checksums or extracted text match, and limit/offset page the result: limit defaults to
// 50, and limit or offset values outside 1..100 and 0..1000000 fall back to their defaults.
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
	exactOnly := pb.GetBool("exact_only", false)
	limit := pb.GetInt64("limit", 50, 1, 100)
	offset := pb.GetInt64("offset", 0, 0, 1_000_000)

	pairs, total, err := h.svc.List(ctx, titlePattern, minScore, exactOnly, int32(limit), int32(offset))
	if err != nil {
		writeServiceError(w, h.logger, reqID, "list duplicate pairs", err)
		return
	}
	scan, err := h.svc.ScanStatus(ctx)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "load duplicate scan status", err)
		return
	}
	results := make([]DuplicatePairResponse, len(pairs))
	for i, pair := range pairs {
		resp := DuplicatePairResponse{
			ID:                  pair.ID,
			GroupID:             pair.GroupID,
			GroupDocs:           pair.GroupDocs,
			GroupPairs:          pair.GroupPairs,
			DocAID:              pair.DocAID,
			DocAUUID:            pair.DocAUUID,
			DocATitle:           pair.DocATitle,
			DocAOriginalType:    pair.DocAOriginalType,
			DocAFileSize:        pair.DocAFileSize,
			DocAPageCount:       pair.DocAPageCount,
			DocACreatedAt:       duplicateCreatedAt(pair.DocACreatedAt),
			DocAHasThumbnail:    pair.DocAHasThumbnail,
			DocBID:              pair.DocBID,
			DocBUUID:            pair.DocBUUID,
			DocBTitle:           pair.DocBTitle,
			DocBOriginalType:    pair.DocBOriginalType,
			DocBFileSize:        pair.DocBFileSize,
			DocBPageCount:       pair.DocBPageCount,
			DocBCreatedAt:       duplicateCreatedAt(pair.DocBCreatedAt),
			DocBHasThumbnail:    pair.DocBHasThumbnail,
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
	threshold := 0.0
	if cfg := h.getConfig(); cfg != nil {
		threshold = cfg.Duplicates.Threshold
	}
	writeJSON(w, http.StatusOK, DuplicatePairListResponse{
		Results:   results,
		Total:     total,
		Scan:      duplicateScanStatusResponse(scan),
		Threshold: threshold,
	})
}

// duplicateCreatedAt converts a nullable document creation time to the nullable wire value.
func duplicateCreatedAt(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	created := value.Time
	return &created
}

// duplicateScanStatusResponse maps the service scan status to its nullable wire shape.
func duplicateScanStatusResponse(status service.DuplicateScanStatus) DuplicateScanStatusResponse {
	resp := DuplicateScanStatusResponse{State: status.State, BatchID: status.BatchID}
	if status.LastCompletedAt.Valid {
		completed := status.LastCompletedAt.Time
		resp.LastCompletedAt = &completed
	}
	return resp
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
