package handlers

import (
	"archive/zip"
	"database/sql"
	"encoding/json"
	"html"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/documents/mime"
	"github.com/wgomg/edub-kushim/internal/documents/storage"
	"github.com/wgomg/edub-kushim/internal/errs"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/search"
	"github.com/wgomg/edub-kushim/internal/service"
	"github.com/wgomg/edub-kushim/internal/tags/curation"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/types"
)

func sanitizeSnippetHTML(raw string) string {
	marked := strings.ReplaceAll(raw, "<b>", "\x01")
	marked = strings.ReplaceAll(marked, "</b>", "\x02")
	escaped := html.EscapeString(marked)
	escaped = strings.ReplaceAll(escaped, "\x01", "<b>")
	escaped = strings.ReplaceAll(escaped, "\x02", "</b>")
	return escaped
}

// DocumentHandler is the document API: listing, search, file and thumbnail downloads, updates, tagging,
// people attachment, batch operations, trash endpoints, re-enrichment, and thumbnail regeneration.
type DocumentHandler struct {
	client    *database.Client
	logger    *log.Logger
	engine    *search.Engine
	services  *service.CrudServices
	tag       *curation.Tag
	getConfig func() *config.Config
}

// NewDocumentHandler wires the document handler to the database, the
// search engine, the use-case services, the tag service, and the dynamic
// config.
func NewDocumentHandler(client *database.Client, logger *log.Logger, engine *search.Engine, services *service.CrudServices, tag *curation.Tag, getConfig func() *config.Config) *DocumentHandler {
	return &DocumentHandler{
		client:    client,
		logger:    logger,
		engine:    engine,
		services:  services,
		tag:       tag,
		getConfig: getConfig,
	}
}

// ListDocuments serves the paged document listing.
func (h *DocumentHandler) ListDocuments(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	h.logger.Debug(reqID, "List documents requested")

	pb := GetParamBag(r)
	if pb == nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	limit := pb.GetInt64("limit", 50, 1, 100)
	offset := pb.GetInt64("offset", 0, 0, 0)
	sortBy := pb.Get("sort_by", "created_at")
	sortOrder := pb.Get("sort_order", "desc")

	documents, err := h.client.ListDocumentsWithSort(
		r.Context(),
		database.ListDocumentsWithSortParams{
			Limit:     limit,
			Offset:    offset,
			SortBy:    sortBy,
			SortOrder: sortOrder,
		},
	)
	if err != nil {
		h.logger.Error(reqID, "Failed to list documents: %w", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	response := make([]DocumentResponse, len(documents))
	for i, doc := range documents {
		docTypeID := doc.DocumentTypeID

		tags, _ := h.client.GetDocumentTags(r.Context(), doc.ID)
		tagResponses := make([]TagResponse, len(tags))
		for j, t := range tags {
			tagResponses[j] = TagResponse{
				ID:       t.ID,
				Name:     t.Name,
				Promoted: t.PromotedAt.Valid,
				Seeded:   t.Seeded,
			}
		}

		people, _ := h.client.GetDocumentPeopleWithType(r.Context(), doc.ID)
		personResponses := make([]PersonResponse, len(people))
		for j, p := range people {
			personResponses[j] = PersonResponse{
				ID:                    p.ID,
				Name:                  p.Name,
				NameNative:            p.NameNative.String,
				PersonTypeID:          p.PeopleTypeID,
				PersonTypeName:        p.PeopleTypeName,
				PersonTypeDescription: p.PeopleTypeDescription,
			}
		}

		response[i] = DocumentResponse{
			ID:             doc.DocumentID,
			Title:          doc.Title,
			MD5Checksum:    doc.Md5Checksum,
			SHA512Checksum: doc.Sha512Checksum,
			OriginalType:   doc.OriginalType,
			FileSize:       doc.FileSize,
			PageCount:      doc.PageCount,
			WordCount:      doc.WordCount,
			CharCount:      doc.CharCount,
			Language:       doc.Language,
			Tags:           tagResponses,
			People:         personResponses,
			DocumentTypeID: &docTypeID,
			HasThumbnail:   doc.HasThumbnail,
			CreatedAt:      doc.CreatedAt.Time.Format("2006-01-02T15:04:05Z"),
			ModifiedAt:     doc.ModifiedAt.Time.Format("2006-01-02T15:04:05Z"),
		}
	}

	writeJSON(w, http.StatusOK, response)
}

// GetDocument serves one document's full view.
func (h *DocumentHandler) GetDocument(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)
	h.logger.Debug(reqID, "Get document requested")

	documentId := r.PathValue("id")
	if documentId == "" {
		http.Error(w, "Document ID is required", http.StatusBadRequest)
		return
	}

	doc, err := h.client.GetDocumentWithDetails(r.Context(), documentId)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "get document", errs.FromDB(err, "get document"))
		return
	}

	tags, err := h.client.GetDocumentTags(r.Context(), doc.ID)
	if err != nil {
		h.logger.Error(reqID, "Failed to get tags for document %d: %v", doc.DocumentID, err)
	}

	people, err := h.client.GetDocumentPeopleWithType(r.Context(), doc.ID)
	if err != nil {
		h.logger.Error(reqID, "Failed to get people for document %d: %v", doc.DocumentID, err)
	}

	docTypeID := doc.DocumentTypeID

	var docTypeName *string
	if doc.DocumentTypeName.Valid {
		docTypeName = &doc.DocumentTypeName.String
	}

	tagResponses := make([]TagResponse, len(tags))
	for i, t := range tags {
		tagResponses[i] = TagResponse{
			ID:       t.ID,
			Name:     t.Name,
			Promoted: t.PromotedAt.Valid,
			Seeded:   t.Seeded,
		}
	}

	personResponses := make([]PersonResponse, len(people))
	for i, p := range people {
		personResponses[i] = PersonResponse{
			ID:                    p.ID,
			Name:                  p.Name,
			NameNative:            p.NameNative.String,
			PersonTypeID:          p.PeopleTypeID,
			PersonTypeName:        p.PeopleTypeName,
			PersonTypeDescription: p.PeopleTypeDescription,
		}
	}

	response := DocumentResponse{
		ID:               doc.DocumentID,
		Title:            doc.Title,
		MD5Checksum:      doc.Md5Checksum,
		SHA512Checksum:   doc.Sha512Checksum,
		OriginalType:     doc.OriginalType,
		FileSize:         doc.FileSize,
		PageCount:        doc.PageCount,
		WordCount:        doc.WordCount,
		CharCount:        doc.CharCount,
		Language:         doc.Language,
		DocumentTypeID:   &docTypeID,
		DocumentTypeName: docTypeName,
		Tags:             tagResponses,
		People:           personResponses,
		HasThumbnail:     doc.HasThumbnail,
		CreatedAt:        doc.CreatedAt.Time.Format("2006-01-02T15:04:05Z"),
		ModifiedAt:       doc.ModifiedAt.Time.Format("2006-01-02T15:04:05Z"),
	}

	writeJSON(w, http.StatusOK, response)
}

// FilterLanguages serves the distinct stored languages.
func (h *DocumentHandler) FilterLanguages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)
	h.logger.Debug(reqID, "Filter languages requested")

	languages, err := h.client.DistinctLanguages(ctx)
	if err != nil {
		h.logger.Error(reqID, "Failed to get distinct languages: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, languages)
}

// SearchDocuments serves the free-text full-text search.
func (h *DocumentHandler) SearchDocuments(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)
	h.logger.Debug(reqID, "Search documents requested")

	pb := GetParamBag(r)
	if pb == nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	q := pb.Get("q", "")
	if q == "" {
		http.Error(w, "Query parameter 'q' is required", http.StatusBadRequest)
		return
	}

	limit := pb.GetInt64("limit", 50, 1, 100)
	offset := pb.GetInt64("offset", 0, 0, 0)

	if offset < 0 || offset > math.MaxInt32 {
		http.Error(w, "Invalid offset", http.StatusBadRequest)
		return
	}

	results, err := h.engine.Search(ctx, q, int32(limit), int32(offset))
	if err != nil {
		h.logger.Error(reqID, "Search failed: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	response := make([]FTSDocumentResponse, len(results))
	for i, r := range results {
		docTypeID := r.DocumentTypeID

		response[i] = FTSDocumentResponse{
			ID:             r.DocumentID,
			Title:          r.Title,
			MD5Checksum:    r.MD5Checksum,
			SHA512Checksum: r.SHA512Checksum,
			FileSize:       r.FileSize,
			PageCount:      r.PageCount,
			WordCount:      r.WordCount,
			CharCount:      r.CharCount,
			Language:       r.Language,
			DocumentTypeID: &docTypeID,
			HasThumbnail:   r.HasThumbnail,
			CreatedAt:      r.CreatedAt.Format("2006-01-02T15:04:05Z"),
			ModifiedAt:     r.ModifiedAt.Format("2006-01-02T15:04:05Z"),
			Rank:           r.Rank,
			Snippet:        sanitizeSnippetHTML(r.Snippet),
			TextContent:    "",
		}
	}

	writeJSON(w, http.StatusOK, response)
}

// SearchDocumentsStructured serves the filter search with total count.
func (h *DocumentHandler) SearchDocumentsStructured(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)
	h.logger.Debug(reqID, "Structured search requested")

	var filter search.Filter
	if err := json.NewDecoder(r.Body).Decode(&filter); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if filter.Limit == 0 {
		filter.Limit = 50
	}
	if filter.Limit > 100 {
		filter.Limit = 100
	}
	if filter.Offset < 0 {
		http.Error(w, "Invalid offset", http.StatusBadRequest)
		return
	}

	results, total, err := h.engine.SearchStructured(ctx, filter)
	if err != nil {
		h.logger.Error(reqID, "Structured search failed: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	response := make([]FTSDocumentResponse, len(results))
	for i, r := range results {
		docTypeID := r.DocumentTypeID

		tags, _ := h.client.GetDocumentTags(ctx, r.ID)
		tagResponses := make([]TagResponse, len(tags))
		for j, t := range tags {
			tagResponses[j] = TagResponse{
				ID:       t.ID,
				Name:     t.Name,
				Promoted: t.PromotedAt.Valid,
				Seeded:   t.Seeded,
			}
		}

		people, _ := h.client.GetDocumentPeopleWithType(ctx, r.ID)
		personResponses := make([]PersonResponse, len(people))
		for j, p := range people {
			personResponses[j] = PersonResponse{
				ID:                    p.ID,
				Name:                  p.Name,
				NameNative:            p.NameNative.String,
				PersonTypeID:          p.PeopleTypeID,
				PersonTypeName:        p.PeopleTypeName,
				PersonTypeDescription: p.PeopleTypeDescription,
			}
		}

		response[i] = FTSDocumentResponse{
			ID:             r.DocumentID,
			Title:          r.Title,
			MD5Checksum:    r.MD5Checksum,
			SHA512Checksum: r.SHA512Checksum,
			FileSize:       r.FileSize,
			PageCount:      r.PageCount,
			WordCount:      r.WordCount,
			CharCount:      r.CharCount,
			Language:       r.Language,
			DocumentTypeID: &docTypeID,
			Tags:           tagResponses,
			People:         personResponses,
			HasThumbnail:   r.HasThumbnail,
			CreatedAt:      r.CreatedAt.Format("2006-01-02T15:04:05Z"),
			ModifiedAt:     r.ModifiedAt.Format("2006-01-02T15:04:05Z"),
			Rank:           r.Rank,
			Snippet:        sanitizeSnippetHTML(r.Snippet),
			TextContent:    "",
		}
	}

	searchResponse := SearchResponse{
		Results: response,
		Total:   total,
	}

	writeJSON(w, http.StatusOK, searchResponse)
}

// GetDocumentFile streams the stored file with its content type.
func (h *DocumentHandler) GetDocumentFile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	documentId := r.PathValue("id")
	if documentId == "" {
		http.Error(w, "Document ID is required", http.StatusBadRequest)
		return
	}

	doc, err := h.client.GetDocument(ctx, documentId)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "get document", errs.FromDB(err, "get document"))
		return
	}

	safeTitle := sanitizeFilename(doc.Title)
	disposition := "inline"
	if r.URL.Query().Get("download") == "true" {
		disposition = "attachment"
	}
	w.Header().Set("Content-Disposition", disposition+`; filename="`+safeTitle+`"`)
	http.ServeFile(w, r, doc.StoragePath)
}

// GetDocumentThumbnail serves the document's thumbnail, 404 when there
// is none.
func (h *DocumentHandler) GetDocumentThumbnail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	documentId := r.PathValue("id")
	if documentId == "" {
		http.Error(w, "Document ID is required", http.StatusBadRequest)
		return
	}

	meta, err := h.client.GetDocumentThumbnailMeta(ctx, documentId)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "get document", errs.FromDB(err, "get document"))
		return
	}

	if !meta.HasThumbnail {
		http.Error(w, "thumbnail not found", http.StatusNotFound)
		return
	}

	thumbPath := storage.ThumbnailPath(h.getConfig().Storage.StorageDir, meta.CreatedAt.Time, meta.DocumentID)
	if _, err := os.Stat(thumbPath); err != nil {
		http.Error(w, "thumbnail not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	http.ServeFile(w, r, thumbPath)
}

// DownloadDocuments streams one document's file or a zip of several.
func (h *DocumentHandler) DownloadDocuments(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	var req DocumentDownloadRequest
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // 1 MB limit on request body

	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}
	} else {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		idsJSON := r.FormValue("document_ids")
		if idsJSON == "" {
			http.Error(w, "document_ids is required", http.StatusBadRequest)
			return
		}
		if err := json.Unmarshal([]byte(idsJSON), &req.DocumentIDs); err != nil {
			http.Error(w, "Invalid document_ids format", http.StatusBadRequest)
			return
		}
	}

	if len(req.DocumentIDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "document_ids is required"})
		return
	}

	ids := uniqueStrings(req.DocumentIDs)
	cfg := h.getConfig()

	if len(ids) > cfg.Srv.MaxDownloadFiles {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "too many documents, max: " + strconv.Itoa(cfg.Srv.MaxDownloadFiles),
		})
		return
	}

	var docs []database.GetDocumentRow
	var invalidIDs []string
	var totalSize int64

	for _, id := range ids {
		doc, err := h.client.GetDocument(ctx, id)
		if err != nil {
			if errs.KindOf(errs.FromDB(err, "get document")) == errs.KindNotFound {
				invalidIDs = append(invalidIDs, id)
			} else {
				h.logger.Error(reqID, "download batch: get document %s: %v", id, err)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
				return
			}
			continue
		}
		docs = append(docs, doc)
		totalSize += doc.FileSize
	}

	if len(invalidIDs) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "documents not found: " + strings.Join(invalidIDs, ", "),
		})
		return
	}

	maxSizeBytes := cfg.Srv.MaxDownloadSizeMB * 1024 * 1024
	if totalSize > maxSizeBytes {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "total size exceeds limit: " + strconv.FormatInt(totalSize, 10) + " > " + strconv.FormatInt(maxSizeBytes, 10),
		})
		return
	}

	w.Header().Set("Content-Type", mime.ZIP)
	w.Header().Set("Content-Disposition", `attachment; filename="documents.zip"`)

	zw := zip.NewWriter(w)
	var written int

	for _, doc := range docs {
		if doc.StoragePath == "" {
			h.logger.Info(reqID, "download batch: empty storage path for doc %s, skipping", doc.DocumentID)
			continue
		}
		if _, err := os.Stat(doc.StoragePath); err != nil {
			h.logger.Info(reqID, "download batch: file missing for doc %s (%s): %v", doc.DocumentID, doc.StoragePath, err)
			continue
		}

		ext := ".pdf"
		name := sanitizeFilename(doc.Title) + "_" + doc.DocumentID[:8] + ext
		fw, err := zw.Create(name)
		if err != nil {
			h.logger.Error(reqID, "download batch: create zip entry %s: %v", name, err)
			continue
		}

		fr, err := os.Open(doc.StoragePath)
		if err != nil {
			h.logger.Error(reqID, "download batch: open file %s: %v", doc.StoragePath, err)
			continue
		}

		if _, err := io.Copy(fw, fr); err != nil {
			_ = fr.Close()
			h.logger.Error(reqID, "download batch: copy file %s: %v", doc.StoragePath, err)
			continue
		}
		_ = fr.Close()
		written++
	}

	if written == 0 {
		_ = zw.Close()
		h.logger.Error(reqID, "download batch: no files could be included in ZIP")
		http.Error(w, "none of the requested documents could be downloaded", http.StatusNotFound)
		return
	}

	if err := zw.Close(); err != nil {
		h.logger.Error(reqID, "download batch: close zip writer: %v", err)
	}
}

func sanitizeFilename(title string) string {
	return strings.NewReplacer("\r\n", "", "\n", "", "\"", "", "/", "_", "\\", "_", "\x00", "").Replace(title)
}

// SupportedMimeTypes serves the formats the pipeline ingests.
func (h *DocumentHandler) SupportedMimeTypes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, mime.Supported)
}

func uniqueStrings(s []string) []string {
	seen := make(map[string]struct{}, len(s))
	result := make([]string, 0, len(s))
	for _, v := range s {
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			result = append(result, v)
		}
	}
	return result
}

// UpdateDocument updates a document's title, type, language and optional
// corrected text.
func (h *DocumentHandler) UpdateDocument(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	documentID := r.PathValue("id")
	if documentID == "" {
		http.Error(w, "Document ID is required", http.StatusBadRequest)
		return
	}

	var req DocumentUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	req.Title = stripTags(strings.TrimSpace(req.Title))
	if req.Title == "" {
		http.Error(w, "Title is required", http.StatusBadRequest)
		return
	}

	req.Language = stripTags(strings.TrimSpace(req.Language))
	req.TextContent = stripTagsPtr(req.TextContent)

	if req.DocumentTypeID < 1 {
		http.Error(w, "Invalid document type", http.StatusBadRequest)
		return
	}

	docType, err := h.client.GetDocumentType(ctx, req.DocumentTypeID)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "get document type", errs.FromDB(err, "get document type"))
		return
	}
	if docType.ID == 0 {
		http.Error(w, "Document type not found", http.StatusNotFound)
		return
	}

	if req.Language == "" {
		req.Language = "und"
	}

	current, err := h.client.GetDocument(ctx, documentID)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "get document", errs.FromDB(err, "get document"))
		return
	}

	var textContent sql.NullString
	if req.TextContent != nil {
		textContent = sql.NullString{String: *req.TextContent, Valid: true}
	} else {
		textContent = current.TextContent
	}

	var textHash sql.NullString
	if textContent.Valid {
		textHash = sql.NullString{String: storage.SHA256Hex(textContent.String), Valid: true}
	}

	err = h.client.UpdateDocumentEditable(ctx, database.UpdateDocumentEditableParams{
		Title:          req.Title,
		DocumentTypeID: req.DocumentTypeID,
		Language:       req.Language,
		TextContent:    textContent,
		TextHash:       textHash,
		DocumentID:     documentID,
	})
	if err != nil {
		writeServiceError(w, h.logger, reqID, "update document", errs.FromDB(err, "update document"))
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// ReEnrich enqueues one document's re-enrichment.
func (h *DocumentHandler) ReEnrich(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	documentID := r.PathValue("id")
	if documentID == "" {
		http.Error(w, "Document ID is required", http.StatusBadRequest)
		return
	}

	spec, err := task.NewBatchSpec(types.Batch.Origin.API, "")
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	batchID, err := h.services.ReEnrich.ReEnrich(ctx, spec, documentID)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "re-enrich document", err)
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"batch_id": batchID,
		"_links": map[string]string{
			"tasks": "/api/v1/tasks?batch=" + batchID,
		},
	})

	h.logger.Info(reqID, "re-enrich queued for document %s (batch %s)", documentID, batchID)
}

// RegenerateThumbnail enqueues one document's thumbnail generation, overwriting any existing file when
// the task runs. It answers 202 with the new batch, 404 for an unknown document and 409 when a live
// task already holds the document's thumbnail dedup key.
func (h *DocumentHandler) RegenerateThumbnail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	documentID := r.PathValue("id")
	if documentID == "" {
		http.Error(w, "Document ID is required", http.StatusBadRequest)
		return
	}

	spec, err := task.NewBatchSpec(types.Batch.Origin.API, "")
	if err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	batchID, err := h.services.ThumbnailBackfill.RegenerateDocument(ctx, spec, documentID)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "regenerate thumbnail", err)
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"batch_id": batchID,
		"_links": map[string]string{
			"tasks": "/api/v1/tasks?batch=" + batchID,
		},
	})

	h.logger.Info(reqID, "thumbnail regeneration queued for document %s (batch %s)", documentID, batchID)
}

// DeleteDocument soft-deletes one document into the trash.
func (h *DocumentHandler) DeleteDocument(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	documentID := r.PathValue("id")
	if documentID == "" {
		http.Error(w, "Document ID is required", http.StatusBadRequest)
		return
	}

	if err := h.services.Trash.SoftDelete(ctx, documentID); err != nil {
		writeServiceError(w, h.logger, reqID, "delete document", err)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// AddDocumentTag attaches one tag to a document.
func (h *DocumentHandler) AddDocumentTag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	documentID := r.PathValue("id")
	if documentID == "" {
		http.Error(w, "Document ID is required", http.StatusBadRequest)
		return
	}

	var req AddDocumentTagRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	doc, err := h.client.GetDocument(ctx, documentID)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "get document", errs.FromDB(err, "get document"))
		return
	}

	_, err = h.tag.Get(ctx, req.TagID)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "get tag", err)
		return
	}

	err = h.client.UpsertManualDocumentTag(ctx, database.UpsertManualDocumentTagParams{
		DocumentID: doc.ID,
		TagID:      req.TagID,
	})
	if err != nil {
		writeServiceError(w, h.logger, reqID, "add document tag", errs.FromDB(err, "add document tag"))
		return
	}
	if err := h.client.ClearOrphanTagMarksByTagIDs(ctx, []int64{req.TagID}); err != nil {
		h.logger.Error(reqID, "add document tag: clear orphan mark for tag %d: %v", req.TagID, err)
	}

	w.WriteHeader(http.StatusNoContent)
}

// RemoveDocumentTag detaches one tag from a document.
func (h *DocumentHandler) RemoveDocumentTag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	documentID := r.PathValue("id")
	if documentID == "" {
		http.Error(w, "Document ID is required", http.StatusBadRequest)
		return
	}

	var req RemoveDocumentTagRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	doc, err := h.client.GetDocument(ctx, documentID)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "get document", errs.FromDB(err, "get document"))
		return
	}

	err = h.client.RemoveDocumentTag(ctx, database.RemoveDocumentTagParams{
		DocumentID: doc.ID,
		TagID:      req.TagID,
	})
	if err != nil {
		writeServiceError(w, h.logger, reqID, "remove document tag", errs.FromDB(err, "remove document tag"))
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// BatchDeleteDocuments soft-deletes many documents at once, reporting
// per-document failures.
func (h *DocumentHandler) BatchDeleteDocuments(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	var req BatchDeleteRequest
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	ids := uniqueStrings(req.DocumentIDs)
	cfg := h.getConfig()

	if len(ids) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "document_ids is required"})
		return
	}

	if len(ids) > cfg.Srv.MaxBatchDelete {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "too many documents, max: " + strconv.Itoa(cfg.Srv.MaxBatchDelete),
		})
		return
	}

	result := BatchDeleteResult{}

	for _, id := range ids {
		if err := h.services.Trash.SoftDelete(ctx, id); err != nil {
			if errs.KindOf(err) == errs.KindNotFound {
				result.Failed = append(result.Failed, BatchDeleteError{ID: id, Error: "not found"})
			} else {
				h.logger.Error(reqID, "batch delete: soft delete document %s: %v", id, err)
				result.Failed = append(result.Failed, BatchDeleteError{ID: id, Error: "delete failed"})
			}
			continue
		}

		result.Deleted++
	}

	status := http.StatusOK
	if result.Deleted == 0 && len(result.Failed) > 0 {
		status = http.StatusBadRequest
	}
	writeJSON(w, status, result)
}

// BatchAssignTags adds or removes tags over many documents, reporting
// per-document failures.
func (h *DocumentHandler) BatchAssignTags(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	var req BatchTagRequest
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if len(req.DocumentIDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "document_ids is required"})
		return
	}

	if len(req.TagIDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "tag_ids is required"})
		return
	}

	if req.Mode != "add" && req.Mode != "replace" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mode must be 'add' or 'replace'"})
		return
	}

	for _, tagID := range req.TagIDs {
		if _, err := h.tag.Get(ctx, tagID); err != nil {
			writeServiceError(w, h.logger, reqID, "validate tag", err)
			return
		}
	}

	ids := uniqueStrings(req.DocumentIDs)
	result := BatchTagResult{}

	for _, id := range ids {
		doc, err := h.client.GetDocument(ctx, id)
		if err != nil {
			if errs.KindOf(errs.FromDB(err, "get document")) == errs.KindNotFound {
				result.Failed = append(result.Failed, BatchTagError{ID: id, Error: "not found"})
			} else {
				h.logger.Error(reqID, "batch tag: get document %s: %v", id, err)
				result.Failed = append(result.Failed, BatchTagError{ID: id, Error: "internal error"})
			}
			continue
		}

		failed := false

		if req.Mode == "replace" {
			tx, err := h.client.BeginTx(ctx, nil)
			if err != nil {
				h.logger.Error(reqID, "batch tag: begin tx for doc %s: %v", id, err)
				result.Failed = append(result.Failed, BatchTagError{ID: id, Error: "internal error"})
				continue
			}

			tq := h.client.WithTx(tx)

			if err := tq.ClearDocumentTags(ctx, doc.ID); err != nil {
				tx.Rollback()
				h.logger.Error(reqID, "batch tag: clear tags for doc %s: %v", id, err)
				result.Failed = append(result.Failed, BatchTagError{ID: id, Error: "failed to clear tags"})
				failed = true
			}

			if !failed {
				for _, tagID := range req.TagIDs {
					if err := tq.UpsertManualDocumentTag(ctx, database.UpsertManualDocumentTagParams{
						DocumentID: doc.ID,
						TagID:      tagID,
					}); err != nil {
						tx.Rollback()
						h.logger.Error(reqID, "batch tag: add tag %d to doc %s: %v", tagID, id, err)
						result.Failed = append(result.Failed, BatchTagError{ID: id, Error: "failed to add tag"})
						failed = true
						break
					}
				}
			}

			if !failed {
				if err := tq.ClearOrphanTagMarksByTagIDs(ctx, req.TagIDs); err != nil {
					tx.Rollback()
					h.logger.Error(reqID, "batch tag: clear orphan marks for doc %s: %v", id, err)
					result.Failed = append(result.Failed, BatchTagError{ID: id, Error: "failed to add tag"})
					failed = true
				}
			}

			if !failed {
				if err := tx.Commit(); err != nil {
					h.logger.Error(reqID, "batch tag: commit tx for doc %s: %v", id, err)
					result.Failed = append(result.Failed, BatchTagError{ID: id, Error: "internal error"})
					failed = true
				}
			}
		} else {
			for _, tagID := range req.TagIDs {
				if err := h.client.UpsertManualDocumentTag(ctx, database.UpsertManualDocumentTagParams{
					DocumentID: doc.ID,
					TagID:      tagID,
				}); err != nil {
					h.logger.Error(reqID, "batch tag: add tag %d to doc %s: %v", tagID, id, err)
					result.Failed = append(result.Failed, BatchTagError{ID: id, Error: "failed to add tag"})
					failed = true
					break
				}
			}
			if !failed {
				if err := h.client.ClearOrphanTagMarksByTagIDs(ctx, req.TagIDs); err != nil {
					h.logger.Error(reqID, "batch tag: clear orphan marks for doc %s: %v", id, err)
				}
			}
		}

		if !failed {
			result.Assigned++
		}
	}

	status := http.StatusOK
	if result.Assigned == 0 && len(result.Failed) > 0 {
		status = http.StatusBadRequest
	}
	writeJSON(w, status, result)
}

// BatchSetDocumentType sets one document type over many documents.
func (h *DocumentHandler) BatchSetDocumentType(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	var req BatchDocumentTypeRequest
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	ids := uniqueStrings(req.DocumentIDs)
	cfg := h.getConfig()

	if len(ids) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "document_ids is required"})
		return
	}

	if req.DocumentTypeID < 1 {
		http.Error(w, "Invalid document type", http.StatusBadRequest)
		return
	}

	if len(ids) > cfg.Srv.MaxBatchDelete {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "too many documents, max: " + strconv.Itoa(cfg.Srv.MaxBatchDelete),
		})
		return
	}

	docType, err := h.client.GetDocumentType(ctx, req.DocumentTypeID)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "get document type", errs.FromDB(err, "get document type"))
		return
	}
	if docType.ID == 0 {
		http.Error(w, "Document type not found", http.StatusNotFound)
		return
	}

	updatedIDs, err := h.client.SetDocumentsDocumentType(ctx, database.SetDocumentsDocumentTypeParams{
		DocumentTypeID: req.DocumentTypeID,
		Column2:        ids,
	})
	if err != nil {
		writeServiceError(w, h.logger, reqID, "set document type", errs.FromDB(err, "set document type"))
		return
	}

	result := BatchDocumentTypeResult{Updated: len(updatedIDs)}
	updated := make(map[string]struct{}, len(updatedIDs))
	for _, id := range updatedIDs {
		updated[id] = struct{}{}
	}
	for _, id := range ids {
		if _, ok := updated[id]; !ok {
			result.Failed = append(result.Failed, BatchDocumentTypeError{ID: id, Error: "not found"})
		}
	}

	status := http.StatusOK
	if result.Updated == 0 && len(result.Failed) > 0 {
		status = http.StatusBadRequest
	}
	writeJSON(w, status, result)
}

// AddDocumentPeople attaches one person to a document with a role.
func (h *DocumentHandler) AddDocumentPeople(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	documentID := r.PathValue("id")
	if documentID == "" {
		http.Error(w, "Document ID is required", http.StatusBadRequest)
		return
	}

	var req AddDocumentPeopleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	doc, err := h.client.GetDocument(ctx, documentID)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "get document", errs.FromDB(err, "get document"))
		return
	}

	_, err = h.client.GetPeople(ctx, req.PeopleID)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "get person", errs.FromDB(err, "get person"))
		return
	}

	_, err = h.client.GetPeopleType(ctx, req.PeopleTypeID)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "get people type", errs.FromDB(err, "get people type"))
		return
	}

	err = h.client.AddDocumentPeople(ctx, database.AddDocumentPeopleParams{
		DocumentID:   doc.ID,
		PeopleID:     req.PeopleID,
		PeopleTypeID: req.PeopleTypeID,
	})
	if err != nil {
		writeServiceError(w, h.logger, reqID, "add document people", errs.FromDB(err, "add document people"))
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// RemoveDocumentPeople detaches one person role from a document.
func (h *DocumentHandler) RemoveDocumentPeople(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	reqID := log.ReqIDFrom(ctx)

	documentID := r.PathValue("id")
	if documentID == "" {
		http.Error(w, "Document ID is required", http.StatusBadRequest)
		return
	}

	var req RemoveDocumentPeopleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	doc, err := h.client.GetDocument(ctx, documentID)
	if err != nil {
		writeServiceError(w, h.logger, reqID, "get document", errs.FromDB(err, "get document"))
		return
	}

	err = h.client.RemoveDocumentPeople(ctx, database.RemoveDocumentPeopleParams{
		DocumentID:   doc.ID,
		PeopleID:     req.PeopleID,
		PeopleTypeID: req.PeopleTypeID,
	})
	if err != nil {
		writeServiceError(w, h.logger, reqID, "remove document people", errs.FromDB(err, "remove document people"))
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// PersonListResponse is one page of people.
type PersonListResponse struct {
	Results []PersonResponse `json:"results"`
	Total   int64            `json:"total"`
}

// TagResponse carries a tag on the vocabulary and document surfaces: the vocabulary listing fills both
// DocumentCount — every assignment, trashed documents included — and Promoted, while Seeded marks the
// operator-owned inventory the demote action must leave alone, while Compound marks the composition
// shape the split actions gate on. The vocabulary listing also fills Aliases and, when the listing is
// name-searched, the MatchedAlias that the search text matched anywhere in the name; document surfaces
// leave both empty.
type TagResponse struct {
	ID                   int64              `json:"id"`
	Name                 string             `json:"name"`
	DocumentCount        int64              `json:"document_count"`
	Promoted             bool               `json:"promoted"`
	Seeded               bool               `json:"seeded"`
	Compound             bool               `json:"compound,omitempty"`
	StandingSource       string             `json:"standing_source,omitempty"`
	CriteriaDisagreement string             `json:"criteria_disagreement,omitempty"`
	CreatedAt            *time.Time         `json:"created_at,omitempty"`
	Aliases              []TagAliasResponse `json:"aliases,omitempty"`
	MatchedAlias         string             `json:"matched_alias,omitempty"`
}

// TagAliasResponse is one recorded alias of a tag: the alternate spelling of a name, and whether the
// startup seeder owns it. Seeded ownership keeps the removal action off the shipped inventory, since
// reseeding would restore it.
type TagAliasResponse struct {
	Name   string `json:"name"`
	Seeded bool   `json:"seeded"`
}

// PersonResponse is a person as attached to a document, including the
// type's display fields.
type PersonResponse struct {
	ID                    int64  `json:"id"`
	Name                  string `json:"name"`
	NameNative            string `json:"name_native,omitempty"`
	PersonTypeID          int64  `json:"person_type_id"`
	PersonTypeName        string `json:"person_type_name"`
	PersonTypeDescription string `json:"person_type_description"`
	DocumentCount         int64  `json:"document_count"`
}

// DocumentResponse is the stored document as the API shows it: identity,
// counts, type, attached tags and people.
type DocumentResponse struct {
	ID               string           `json:"id"`
	Title            string           `json:"title"`
	MD5Checksum      string           `json:"md5_checksum"`
	SHA512Checksum   string           `json:"sha512_checksum"`
	OriginalType     string           `json:"original_type"`
	FileSize         int64            `json:"file_size"`
	PageCount        int32            `json:"page_count"`
	WordCount        int32            `json:"word_count"`
	CharCount        int32            `json:"char_count"`
	Language         string           `json:"language"`
	DocumentTypeID   *int64           `json:"document_type_id,omitempty"`
	DocumentTypeName *string          `json:"document_type_name,omitempty"`
	Tags             []TagResponse    `json:"tags,omitempty"`
	People           []PersonResponse `json:"people,omitempty"`
	HasThumbnail     bool             `json:"has_thumbnail"`
	CreatedAt        string           `json:"created_at"`
	ModifiedAt       string           `json:"modified_at"`
}

// FTSDocumentResponse is a full-text search hit: the document view plus
// the tsvector rank, snippet and the stored text.
type FTSDocumentResponse struct {
	ID               string           `json:"id"`
	Title            string           `json:"title"`
	MD5Checksum      string           `json:"md5_checksum"`
	SHA512Checksum   string           `json:"sha512_checksum"`
	FileSize         int64            `json:"file_size"`
	PageCount        int32            `json:"page_count"`
	WordCount        int32            `json:"word_count"`
	CharCount        int32            `json:"char_count"`
	Language         string           `json:"language"`
	DocumentTypeID   *int64           `json:"document_type_id,omitempty"`
	DocumentTypeName *string          `json:"document_type_name,omitempty"`
	Tags             []TagResponse    `json:"tags,omitempty"`
	People           []PersonResponse `json:"people,omitempty"`
	HasThumbnail     bool             `json:"has_thumbnail"`
	CreatedAt        string           `json:"created_at"`
	ModifiedAt       string           `json:"modified_at"`
	Rank             float64          `json:"rank"`
	Snippet          string           `json:"snippet"`
	TextContent      string           `json:"text_content"`
}

// SearchResponse is one page of search hits.
type SearchResponse struct {
	Results []FTSDocumentResponse `json:"results"`
	Total   int64                 `json:"total"`
}

// DocumentUpdateRequest is the body of a document update: title, type,
// language, and optionally the corrected text.
type DocumentUpdateRequest struct {
	Title          string  `json:"title"`
	DocumentTypeID int64   `json:"document_type_id"`
	Language       string  `json:"language"`
	TextContent    *string `json:"text_content,omitempty"`
}

// AddDocumentTagRequest adds one tag by id.
type AddDocumentTagRequest struct {
	TagID int64 `json:"tag_id"`
}

// RemoveDocumentTagRequest removes one tag by id.
type RemoveDocumentTagRequest struct {
	TagID int64 `json:"tag_id"`
}

// AddDocumentPeopleRequest attaches one person to a document with a
// role type.
type AddDocumentPeopleRequest struct {
	PeopleID     int64 `json:"people_id"`
	PeopleTypeID int64 `json:"people_type_id"`
}

// RemoveDocumentPeopleRequest removes one person-role assignment.
type RemoveDocumentPeopleRequest struct {
	PeopleID     int64 `json:"people_id"`
	PeopleTypeID int64 `json:"people_type_id"`
}

// DocumentDownloadRequest lists the documents a download should cover.
type DocumentDownloadRequest struct {
	DocumentIDs []string `json:"document_ids"`
}

// BatchDeleteRequest is the bulk soft-delete request.
type BatchDeleteRequest struct {
	DocumentIDs []string `json:"document_ids"`
}

// BatchDeleteError is one document that could not be deleted.
type BatchDeleteError struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

// BatchDeleteResult reports the bulk soft delete: how many went through
// and the per-document failures.
type BatchDeleteResult struct {
	Deleted int                `json:"deleted"`
	Failed  []BatchDeleteError `json:"failed,omitempty"`
}

// BatchTagRequest is a bulk tag change: documents, tags, and the mode
// (add or remove).
type BatchTagRequest struct {
	DocumentIDs []string `json:"document_ids"`
	TagIDs      []int64  `json:"tag_ids"`
	Mode        string   `json:"mode"`
}

// BatchTagError is one document whose tag change failed.
type BatchTagError struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

// BatchTagResult reports the bulk tag change outcome.
type BatchTagResult struct {
	Assigned int             `json:"assigned"`
	Failed   []BatchTagError `json:"failed,omitempty"`
}

// BatchDocumentTypeRequest sets one document type over many documents.
type BatchDocumentTypeRequest struct {
	DocumentIDs    []string `json:"document_ids"`
	DocumentTypeID int64    `json:"document_type_id"`
}

// BatchDocumentTypeError is one document whose type change failed.
type BatchDocumentTypeError struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

// BatchDocumentTypeResult reports the bulk type change outcome.
type BatchDocumentTypeResult struct {
	Updated int                      `json:"updated"`
	Failed  []BatchDocumentTypeError `json:"failed,omitempty"`
}

// TrashListResponse is one page of the trash listing.
type TrashListResponse struct {
	Documents []TrashDocumentResponse `json:"documents"`
	Total     int64                   `json:"total"`
	Limit     int32                   `json:"limit"`
	Offset    int32                   `json:"offset"`
}

// TrashDocumentResponse is one trashed document as the API shows it.
type TrashDocumentResponse struct {
	ID           int64     `json:"id"`
	DocumentID   string    `json:"document_id"`
	Title        string    `json:"title"`
	OriginalType string    `json:"original_type"`
	FileSize     int64     `json:"file_size"`
	PageCount    int32     `json:"page_count"`
	Language     string    `json:"language"`
	DeletedAt    time.Time `json:"deleted_at"`
	CreatedAt    time.Time `json:"created_at"`
}

// TrashRestoreResponse reports a bulk trash restore.
type TrashRestoreResponse struct {
	Restored int                `json:"restored"`
	Failed   []BatchDeleteError `json:"failed,omitempty"`
}
