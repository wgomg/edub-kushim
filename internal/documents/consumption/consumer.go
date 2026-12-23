// Package consumption is the document intake: scanning the consumption directory into batches of consume,
// enrich and thumbnail tasks, the consumer that turns a file into a stored, searchable document (conversion,
// first-page normalization, extraction, OCR, optimization, checksums, placement), the failure routing
// to errors and quarantine, and the thumbnail task handlers. Polling windows and reclaim behavior are
// configuration; the queue drives the handlers.
package consumption

import (
	"context"
	"crypto/sha512"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/wgomg/edub-kushim/internal/config"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/documents/converter"
	mime "github.com/wgomg/edub-kushim/internal/documents/mime"
	"github.com/wgomg/edub-kushim/internal/documents/ocr"
	"github.com/wgomg/edub-kushim/internal/documents/pdfoptimizer"
	"github.com/wgomg/edub-kushim/internal/documents/storage"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/tools"
)

// runner is an interface covering the subset of *tools.Runner methods that
// Consumer.Process depends on. *tools.Runner satisfies it automatically.
// This extraction exists solely to allow mock implementations in tests.
type runner interface {
	ExtractText(ctx context.Context, path string, mimeType string) (*tools.TextExtractionResult, error)
	OCR(ctx context.Context, docId, path string, mode ocr.Mode, languages []string) (*tools.OCRResult, error)
	DetectLanguages(ctx context.Context, documentID, path string) ([]string, error)
	OptimizePdf(ctx context.Context, docId, path string) (*tools.PdfOptimizationResult, error)
	ConvertToPdf(ctx context.Context, path string, mimeType string) (*string, error)
	NormalizePdf(ctx context.Context, documentID, path string) (*string, error)
}

var _ runner = (*tools.Runner)(nil)

const commitTxTimeout = 30 * time.Second

// Consumer turns one file into a stored document: dedup check, conversion of EPUB and office files to PDF
// when needed, normalization of a grossly oversized first page when one is detected, text extraction with
// OCR fallback for empty text, PDF optimization, checksums, placement into the storage layout, and the
// document row committed in one transaction. Failures move the original into errors, or quarantine it
// through the task-discard path.
type Consumer struct {
	config      *config.Config
	logger      *log.Logger
	client      *database.Client
	runner      runner
	pageCounter func(path string) int
}

// File is one file moving through the pipeline: its identity (checksums, MIME type, dates), its temporary
// derivatives (normalized, OCR, optimized and converted PDFs), its eventual storage paths, the extracted
// text, and the language set OCR should narrow to — seeded from a previous attempt's payload and replaced
// by a fresh detection.
type File struct {
	Name                 string
	OriginalPath         string
	OCRTmpPath           *string
	OptimizedPdfTmpPath  *string
	ConvertedPdfTmpPath  *string
	NormalizedPdfTmpPath *string
	StorageProcessedPath *string
	StorageOriginalPath  *string
	DocumentID           string
	DocumentDbId         sql.NullInt64
	MD5Checksum          string
	SHA512Checksum       string
	Text                 sql.NullString
	MimeType             string
	Date                 time.Time
	FileSize             int64
	PageCount            int
	DetectedLanguages    []string
}

// NewConsumer wires the consumer with the real tool runner; the optimizer
// fallback and the converter binary are verified present at construction,
// failing fast with install hints.
func NewConsumer(cfg *config.Config, logger *log.Logger, client *database.Client) (*Consumer, error) {
	if cfg.Consumer.PdfOptimizer.Fallback != "" {
		if _, err := pdfoptimizer.NewPdfOptimizer(logger, config.ToolConfig{
			Command: cfg.Consumer.PdfOptimizer.Fallback,
			Timeout: 30 * time.Second,
		}); err != nil {
			return nil, fmt.Errorf(
				"pdfoptimizer.fallback %q not available: %w — "+
					"install it or set pdfoptimizer.fallback to \"\" (empty) to disable",
				cfg.Consumer.PdfOptimizer.Fallback, err)
		}
	}
	if cfg.Consumer.Converter.Enabled {
		if _, err := converter.NewDocumentConverter(
			logger,
			config.ToolConfig{
				Command: cfg.Consumer.Converter.Binary,
				Timeout: time.Duration(cfg.Consumer.Converter.Timeout) * time.Second,
			},
			cfg.Consumer.Converter.Binary,
		); err != nil {
			return nil, fmt.Errorf("converter binary %q not available: %w — install libreoffice (see install hints) or set consumer.converter.binary", cfg.Consumer.Converter.Binary, err)
		}
	}
	return &Consumer{
		config:      cfg,
		logger:      logger,
		client:      client,
		runner:      tools.NewRunner(logger, cfg, []string{"converter", "textextractor", "ocr", "ocrlangdetect", "pdfoptimizer"}),
		pageCounter: ocr.CountPages,
	}, nil
}

// NewConsumerWithRunner injects the runner; tests use it with mocks, and
// no tool availability is verified.
func NewConsumerWithRunner(cfg *config.Config, logger *log.Logger, client *database.Client, runner runner) (*Consumer, error) {
	return &Consumer{
		config:      cfg,
		logger:      logger,
		client:      client,
		runner:      runner,
		pageCounter: ocr.CountPages,
	}, nil
}

// Process consumes one file end to end and returns it enriched with the storage paths, document row id and
// extracted text. Every failure moves the original into errors and wraps the cause in a task error carrying
// the document id; after placement, the row commit and the file moves are one transaction rolled back
// together on failure. documentID is the caller's UUID, used in paths and logs. taskID names the consume
// task the detected language set is parked on; it may be empty, in which case the set is not persisted.
// report must be non-nil; pass task.NoopProgress to report nothing.
func (c *Consumer) Process(ctx context.Context, file File, documentID, taskID string, report task.ProgressFunc) (File, error) {
	start := time.Now()
	c.logger.Info(documentID, "starting consumption for file %s", file.OriginalPath)

	defer func() {
		elapsed := time.Since(start)
		if file.StorageProcessedPath != nil {
			c.logger.Info(documentID, "finished consumption %s in %s -> %s", file.OriginalPath, log.HumanDuration(elapsed), *file.StorageProcessedPath)
		} else {
			c.logger.Info(documentID, "finished consumption %s in %s (skipped)", file.OriginalPath, log.HumanDuration(elapsed))
		}
	}()

	// temp derivatives live only for this call; clean whatever is left on every return, early errors included
	defer func() {
		for _, tmp := range []*string{
			file.OCRTmpPath,
			file.OptimizedPdfTmpPath,
			file.ConvertedPdfTmpPath,
			file.NormalizedPdfTmpPath,
		} {
			if tmp == nil {
				continue
			}
			if err := CleanUp(*tmp); err != nil {
				c.logger.Debug(documentID, "failed to clean up temp file %s: %v", *tmp, err)
			}
		}
	}()

	report("duplicate-check", "", 0)
	duplicated, err := c.isDuplicate(ctx, file.OriginalPath)
	if err != nil {
		MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
		return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to check for duplicate: %v", err)}
	}

	if duplicated {
		MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "duplicate", c.logger, &documentID)
		return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("file is a duplicate, skipping")}
	}

	file, err = c.convertToPdf(ctx, file, documentID, report)
	if err != nil {
		MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
		return file, &task.Error{ReqID: documentID, Err: err}
	}

	report("normalize-first-page", "", 0)
	file = c.normalizeFirstPage(ctx, file, documentID)

	file, err = c.extractText(ctx, file, documentID, taskID, report)
	if err != nil {
		MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
		return file, &task.Error{ReqID: documentID, Err: err}
	}

	datePath := filepath.Join(
		strconv.Itoa(file.Date.Year()),
		fmt.Sprintf("%02d", file.Date.Month()),
		fmt.Sprintf("%02d", file.Date.Day()),
		fmt.Sprintf("%02d", file.Date.Hour()),
	)

	storePath := filepath.Join(
		c.config.Storage.StorageDir,
		storage.DirProcessed,
		datePath,
	)
	file.StorageProcessedPath = &storePath

	storeOriginalPath := filepath.Join(
		c.config.Storage.StorageDir,
		storage.DirOriginal,
		datePath,
	)
	file.StorageOriginalPath = &storeOriginalPath

	processedExt := ".pdf"
	origExt := filepath.Ext(file.OriginalPath)
	if origExt == "" {
		origExt = ".pdf"
	}
	if file.ConvertedPdfTmpPath != nil {
		processedExt = ".pdf"
	} else if file.OCRTmpPath == nil && file.OptimizedPdfTmpPath == nil {
		if !mime.IsPDF(file.MimeType) && !mime.IsImage(file.MimeType) {
			processedExt = origExt
		}
	}
	processedFileName := documentID + processedExt
	originalFileName := documentID + origExt

	fullOriginalPath := filepath.Join(
		*file.StorageOriginalPath,
		originalFileName,
	)
	file.StorageOriginalPath = &fullOriginalPath

	fullStoragePath := filepath.Join(
		*file.StorageProcessedPath,
		processedFileName,
	)
	file.StorageProcessedPath = &fullStoragePath

	report("place", "", 0)
	if file.OCRTmpPath != nil {
		c.logger.Debug(
			documentID,
			"Moving OCR file from %s to %s",
			*file.OCRTmpPath,
			*file.StorageProcessedPath,
		)
		if err := MoveFile(*file.OCRTmpPath, *file.StorageProcessedPath); err != nil {
			MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
			return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to move OCR processed file: %w", err)}
		}
		c.logger.Debug(
			documentID,
			"Moving original file from %s to %s",
			file.OriginalPath,
			*file.StorageOriginalPath,
		)
		if err := CopyFile(file.OriginalPath, *file.StorageOriginalPath); err != nil {
			c.logger.Error(documentID, "Failed to move original file, cleaning up OCR file")
			if removeErr := RemoveFile(*file.StorageProcessedPath); removeErr != nil {
				c.logger.Error(documentID, "failed to clean up OCR file: %v", removeErr)
			}
			MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
			return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to move original file: %w", err)}
		}
	} else if file.OptimizedPdfTmpPath != nil {
		c.logger.Debug(documentID,
			"Copying original file from %s to %s", file.OriginalPath, *file.StorageOriginalPath)
		if err := CopyFile(file.OriginalPath, *file.StorageOriginalPath); err != nil {
			MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
			return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to copy original file: %w", err)}
		}

		c.logger.Debug(documentID,
			"Moving optimized file from %s to %s", *file.OptimizedPdfTmpPath, *file.StorageProcessedPath)
		if err := MoveFile(*file.OptimizedPdfTmpPath, *file.StorageProcessedPath); err != nil {
			if removeErr := RemoveFile(*file.StorageOriginalPath); removeErr != nil {
				c.logger.Error(documentID, "failed to clean up original file post-move error: %v", removeErr)
			}
			MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
			return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to move optimized file: %w", err)}
		}
	} else if file.ConvertedPdfTmpPath != nil {
		c.logger.Debug(documentID,
			"Copying original file from %s to %s", file.OriginalPath, *file.StorageOriginalPath)
		if err := CopyFile(file.OriginalPath, *file.StorageOriginalPath); err != nil {
			MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
			return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to copy original file: %w", err)}
		}

		c.logger.Debug(documentID,
			"Moving converted file from %s to %s", *file.ConvertedPdfTmpPath, *file.StorageProcessedPath)
		if err := MoveFile(*file.ConvertedPdfTmpPath, *file.StorageProcessedPath); err != nil {
			if removeErr := RemoveFile(*file.StorageOriginalPath); removeErr != nil {
				c.logger.Error(documentID, "failed to clean up original file post-move error: %v", removeErr)
			}
			MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
			return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to move converted file: %w", err)}
		}
	} else if file.NormalizedPdfTmpPath != nil {
		c.logger.Debug(documentID,
			"Moving normalized file from %s to %s", *file.NormalizedPdfTmpPath, *file.StorageProcessedPath)
		if err := MoveFile(*file.NormalizedPdfTmpPath, *file.StorageProcessedPath); err != nil {
			MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
			return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to move normalized file: %w", err)}
		}
		c.logger.Debug(documentID,
			"Copying original file from %s to %s", file.OriginalPath, *file.StorageOriginalPath)
		if err := CopyFile(file.OriginalPath, *file.StorageOriginalPath); err != nil {
			if removeErr := RemoveFile(*file.StorageProcessedPath); removeErr != nil {
				c.logger.Error(documentID, "failed to clean up processed file post-copy error: %v", removeErr)
			}
			MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
			return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to copy original file to originals storage: %w", err)}
		}
	} else {
		// no derivative was produced — use the original for both
		c.logger.Debug(documentID,
			"Copying original file from %s to %s (no optimized version)", file.OriginalPath, *file.StorageProcessedPath)
		if err := CopyFile(file.OriginalPath, *file.StorageProcessedPath); err != nil {
			MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
			return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to copy original file to processed storage: %w", err)}
		}
		c.logger.Debug(documentID,
			"Copying original file from %s to %s", file.OriginalPath, *file.StorageOriginalPath)
		if err := CopyFile(file.OriginalPath, *file.StorageOriginalPath); err != nil {
			if removeErr := RemoveFile(*file.StorageProcessedPath); removeErr != nil {
				c.logger.Error(documentID, "failed to clean up processed file post-copy error: %v", removeErr)
			}
			MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
			return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to copy original file to originals storage: %w", err)}
		}
	}

	report("commit", "", 0)
	txCtx, txCancel := context.WithTimeout(ctx, commitTxTimeout)
	defer txCancel()
	txStart := time.Now()
	c.logger.Debug(documentID, "tx: begin (pool %s)", formatDBStats(c.client.DB().Stats()))

	tx, err := c.client.BeginTx(txCtx, nil)
	if err != nil {
		err = annotateTxTimeout(err, formatDBStats(c.client.DB().Stats()), time.Since(txStart))
		if removeErr := RemoveFile(*file.StorageProcessedPath); removeErr != nil {
			c.logger.Error(documentID, "failed to clean up processed file: %v", removeErr)
		}
		if removeErr := RemoveFile(*file.StorageOriginalPath); removeErr != nil {
			c.logger.Error(documentID, "failed to clean up original file: %v", removeErr)
		}
		MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
		return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to begin database transaction: %w", err)}
	}
	defer func() {
		if err != nil {
			tx.Rollback()
			if file.StorageProcessedPath != nil {
				if removeErr := RemoveFile(*file.StorageProcessedPath); removeErr != nil {
					c.logger.Error(documentID, "failed to clean up processed storage file: %v", removeErr)
				}
			}
			if file.StorageOriginalPath != nil {
				if removeErr := RemoveFile(*file.StorageOriginalPath); removeErr != nil {
					c.logger.Error(documentID, "failed to clean up original storage file: %v", removeErr)
				}
			}
		}
	}()

	tq := c.client.WithTx(tx)
	processedSize := int64(0)
	if info, err := os.Stat(*file.StorageProcessedPath); err == nil {
		processedSize = info.Size()
	}
	documentDbId, err := tq.CreateDocument(txCtx, database.CreateDocumentParams{
		DocumentID:     documentID,
		Title:          file.Name,
		Md5Checksum:    file.MD5Checksum,
		Sha512Checksum: file.SHA512Checksum,
		OriginalType:   file.MimeType,
		FileSize:       file.FileSize,
		ProcessedSize:  processedSize,
		OriginalPath:   "",
		StoragePath:    *file.StorageProcessedPath,
		TextContent:    file.Text,
		TextHash:       sql.NullString{String: storage.SHA256Hex(file.Text.String), Valid: file.Text.Valid},
		PageCount:      int32(file.PageCount),
		WordCount:      int32(len(strings.Fields(file.Text.String))),
		CharCount:      int32(utf8.RuneCountInString(file.Text.String)),
	})
	if err != nil {
		err = annotateTxTimeout(err, formatDBStats(c.client.DB().Stats()), time.Since(txStart))
		MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
		return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to create document record: %w", err)}
	}

	c.logger.Debug(documentID, "Created document with ID: %d", documentDbId)

	file.DocumentID = documentID
	file.DocumentDbId = sql.NullInt64{Int64: documentDbId, Valid: true}

	err = tq.UpdateDocumentPaths(txCtx, database.UpdateDocumentPathsParams{
		OriginalPath: *file.StorageOriginalPath,
		StoragePath:  *file.StorageProcessedPath,
		DocumentID:   documentID,
	})
	if err != nil {
		err = annotateTxTimeout(err, formatDBStats(c.client.DB().Stats()), time.Since(txStart))
		MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
		return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to update storage path: %w", err)}
	}

	c.logger.Debug(documentID, "Committing transaction")
	if err := tx.Commit(); err != nil {
		err = annotateTxTimeout(err, formatDBStats(c.client.DB().Stats()), time.Since(txStart))
		c.logger.Error(documentID, "Transaction commit failed: %v", err)
		c.logger.Error(documentID, "Attempting to rollback file operations")
		if removeErr := RemoveFile(*file.StorageProcessedPath); removeErr != nil {
			c.logger.Error(
				documentID,
				"Failed to rollback processed file after commit failure: %v",
				removeErr,
			)
		}
		if removeErr := RemoveFile(*file.StorageOriginalPath); removeErr != nil {
			c.logger.Error(
				documentID,
				"Failed to rollback original file after commit failure: %v",
				removeErr,
			)
		}
		MoveFailedFile(c.config.Storage.StorageDir, file.OriginalPath, "", c.logger, &documentID)
		return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("failed to commit transaction: %w", err)}
	} else {
		if removeErr := RemoveFile(file.OriginalPath); removeErr != nil {
			c.logger.Error(
				documentID,
				"Failed to remove original file from inbox after successful processing: %v",
				removeErr,
			)
		}
	}

	return file, nil
}

func formatDBStats(s sql.DBStats) string {
	return fmt.Sprintf(
		"open=%d inUse=%d idle=%d waitCount=%d waitDuration=%s maxIdleClosed=%d maxLifetimeClosed=%d",
		s.MaxOpenConnections, s.InUse, s.Idle, s.WaitCount, s.WaitDuration, s.MaxIdleClosed, s.MaxLifetimeClosed,
	)
}

func annotateTxTimeout(err error, stats string, elapsed time.Duration) error {
	if !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w [tx deadline exceeded; elapsed %s; pool %s]", err, elapsed, stats)
}

// MoveFailedFile moves a failed original into the storage layout's errors
// directory (errors/duplicated for the duplicate kind), renaming it with a
// fresh UUID prefix. Move failures are logged, never propagated.
func MoveFailedFile(storageDir, originalPath, errType string, logger *log.Logger, docID *string) {
	id := ""
	if docID != nil {
		id = *docID
	}
	baseName := filepath.Base(originalPath)
	uuidStr := uuid.New().String()
	destName := uuidStr + "-" + baseName

	var destDir string
	if errType == "duplicate" {
		destDir = filepath.Join(storageDir, storage.DirErrors, storage.DirErrorsDuplicates)
	} else {
		destDir = filepath.Join(storageDir, storage.DirErrors)
	}

	if err := os.MkdirAll(destDir, 0755); err != nil {
		logger.Error(id, "Failed to create error directory %s: %v", destDir, err)
		return
	}

	destPath := filepath.Join(destDir, destName)
	if err := MoveFile(originalPath, destPath); err != nil {
		logger.Error(id, "Failed to move failed file %s to %s: %v", originalPath, destPath, err)
		return
	}

	logger.Info(id, "Moved failed file to %s", destPath)
}

type consumePayload struct {
	FilePath string `json:"file_path"`
}

// QuarantineFailedFiles moves the originals of a batch's permanently failed consume tasks out of the
// consumption directory. The tasks are named by the ids the reclamation just failed plus the batch's
// attempts-exhausted failed consume rows, so the classification never reads the error text; the second
// source covers a run that died between its reset and its quarantine. An empty batchID skips both the
// batch-scoped sources, which is what the global stale sweep uses when it already holds the full identity
// set. Per-file failures are logged and continue, and the first payload or unmarshal failure is returned.
func QuarantineFailedFiles(ctx context.Context, queries *database.Queries, storageDir string, logger *log.Logger, batchID string, maxRetries int32, failedTaskIDs []string) error {
	type payloadRow struct {
		taskID  string
		payload *json.RawMessage
	}

	var candidates []payloadRow
	if len(failedTaskIDs) > 0 {
		rows, err := queries.GetConsumeTaskPayloadsByIDs(ctx, failedTaskIDs)
		if err != nil {
			return fmt.Errorf("get quarantined consume task payloads: %w", err)
		}
		for _, row := range rows {
			candidates = append(candidates, payloadRow{taskID: row.TaskID, payload: row.Payload})
		}
	}

	if batchID != "" {
		residue, err := queries.GetPermanentlyFailedConsumeTaskPayloads(ctx, database.GetPermanentlyFailedConsumeTaskPayloadsParams{
			BatchID:  sql.NullString{String: batchID, Valid: true},
			Attempts: maxRetries,
		})
		if err != nil {
			return fmt.Errorf("get permanently failed consume task payloads: %w", err)
		}
		for _, row := range residue {
			candidates = append(candidates, payloadRow{taskID: row.TaskID, payload: row.Payload})
		}
	}

	var firstErr error
	seen := make(map[string]struct{}, len(candidates))
	for _, row := range candidates {
		if _, ok := seen[row.taskID]; ok {
			continue
		}
		seen[row.taskID] = struct{}{}
		if row.payload == nil {
			continue
		}
		var p consumePayload
		if err := json.Unmarshal(*row.payload, &p); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("unmarshal payload for task %s: %w", row.taskID, err)
			}
			continue
		}

		if p.FilePath != "" {
			MoveFailedFile(storageDir, p.FilePath, "", logger, nil)
		}
	}

	return firstErr
}

func (c *Consumer) isDuplicate(ctx context.Context, path string) (bool, error) {
	md5sum, err := storage.CalculateMD5(path)
	if err != nil {
		return false, err
	}

	dupCtx, dupCancel := context.WithTimeout(ctx, 5*time.Second)
	defer dupCancel()

	md5Result, err := c.client.GetDocumentByMD5Checksum(dupCtx, md5sum)
	if err != nil {
		return false, err
	}

	if len(md5Result) == 0 {
		return false, nil
	}

	sha512sum, err := calculateSHA512(path)
	if err != nil {
		return false, err
	}

	_, err = c.client.GetDocumentBySHA512Checksum(dupCtx, sha512sum)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

func calculateSHA512(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("failed to open file: %w", err)
	}
	defer file.Close()

	hasher := sha512.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", fmt.Errorf("failed to calculate SHA512: %w", err)
	}

	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func (c *Consumer) convertToPdf(ctx context.Context, file File, documentID string, report task.ProgressFunc) (File, error) {
	// EPUB conversion is built into kushim (MuPDF), so consumer.converter.enabled — the LibreOffice binary
	// gate — does not apply to it; only office documents pass through that gate
	if !mime.IsEPUB(file.MimeType) {
		if !c.config.Consumer.Converter.Enabled {
			return file, nil
		}
		if !mime.IsOfficeDoc(file.MimeType) {
			return file, nil
		}
	}

	report("convert", "", 0)
	convertedPath, err := c.runner.ConvertToPdf(ctx, file.OriginalPath, file.MimeType)
	if err != nil {
		return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("document conversion failed: %w", err)}
	}

	c.logger.Debug(documentID, "converted %s to PDF at %s", file.Name, *convertedPath)
	file.ConvertedPdfTmpPath = convertedPath

	return file, nil
}

// normalizeFirstPage rescales a grossly oversized first page of a PDF into a temp working copy that every
// later stage reads in place of the original. Failure is non-fatal: the stage logs and the original path
// stays in use, matching an optimizer failure.
func (c *Consumer) normalizeFirstPage(ctx context.Context, file File, documentID string) File {
	if !mime.IsPDF(file.MimeType) {
		return file
	}

	normalizedPath, err := c.runner.NormalizePdf(ctx, documentID, file.OriginalPath)
	if err != nil {
		c.logger.Error(documentID, "first-page normalization failed for %s: %v — continuing with original geometry", file.Name, err)
		return file
	}
	if normalizedPath == nil {
		return file
	}

	c.logger.Info(documentID, "normalized oversized first page of %s into %s", file.Name, *normalizedPath)
	file.NormalizedPdfTmpPath = normalizedPath
	return file
}

func (c *Consumer) extractText(ctx context.Context, file File, documentID, taskID string, report task.ProgressFunc) (File, error) {
	memBefore := log.ReadMemSnapshot()

	extractPath := file.OriginalPath
	extractMimeType := file.MimeType
	if file.NormalizedPdfTmpPath != nil {
		extractPath = *file.NormalizedPdfTmpPath
		extractMimeType = mime.PDF
	} else if file.ConvertedPdfTmpPath != nil {
		extractPath = *file.ConvertedPdfTmpPath
		extractMimeType = mime.PDF
	}

	if mime.IsPDF(extractMimeType) {
		file.PageCount = c.pageCounter(extractPath)
	}

	if mime.IsImage(file.MimeType) {
		c.logger.Info(documentID, "image file %s, proceeding directly to OCR", file.Name)
		file.PageCount = 1
		return c.ocrAndReextract(ctx, file, documentID, taskID, memBefore, memBefore, report, ocr.ModeMissingText)
	}

	report("extract-text", "", 0)
	extractResult, err := c.runner.ExtractText(ctx, extractPath, extractMimeType)
	memAfterExtract := log.ReadMemSnapshot()
	c.logger.Debug(documentID, "extractText: %s", log.FormatMemDelta(memBefore, memAfterExtract))
	if err != nil {
		return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("text extraction failed: %w", err)}
	}

	const minTextDensityRatio = 0.001
	extractFileSize := file.FileSize
	if info, err := os.Stat(extractPath); err == nil {
		extractFileSize = info.Size()
	}
	if extractResult.Text != nil && *extractResult.Text != "" && !extractResult.Garbled &&
		float64(len(*extractResult.Text))/float64(extractFileSize) >= minTextDensityRatio {
		file.Text = sql.NullString{String: *extractResult.Text, Valid: true}

		if mime.IsPDF(extractMimeType) {
			c.logger.Debug(documentID, "optimizePdf: entering for %s", extractPath)
			report("optimize", "", 0)
			optimizationResult, err := c.runner.OptimizePdf(ctx, documentID, extractPath)
			memAfterOpt := log.ReadMemSnapshot()
			c.logger.Debug(documentID, "optimizePdf: %s", log.FormatMemDelta(memAfterExtract, memAfterOpt))
			if err != nil {
				c.logger.Info(documentID, "optimization failed for %s, using original: %v", file.Name, err)
			} else {
				file.OptimizedPdfTmpPath = optimizationResult.TmpPath
			}
		}

		return file, nil
	}

	if extractResult.Text != nil && *extractResult.Text != "" && !mime.IsPDF(extractMimeType) {
		if extractResult.Garbled {
			c.logger.Warn(documentID, "%s: garbled text from %s cannot be OCR'd, storing it as extracted", file.Name, extractMimeType)
		}
		file.Text = sql.NullString{String: *extractResult.Text, Valid: true}
		return file, nil
	}

	if extractResult.Garbled {
		c.logger.Info(documentID, "garbled text in %s could not be repaired, forcing OCR", file.Name)
		return c.ocrAndReextract(ctx, file, documentID, taskID, memAfterExtract, memBefore, report, ocr.ModeForce)
	}

	c.logger.Info(documentID, "no text extracted from %s, OCR needed", file.Name)
	return c.ocrAndReextract(ctx, file, documentID, taskID, memAfterExtract, memBefore, report, ocr.ModeMissingText)
}

func (c *Consumer) ocrAndReextract(ctx context.Context, file File, documentID, taskID string, memBeforeOCR, memBeforeAll log.MemSnapshot, report task.ProgressFunc, mode ocr.Mode) (File, error) {
	ocrInputPath := file.OriginalPath
	if file.NormalizedPdfTmpPath != nil {
		ocrInputPath = *file.NormalizedPdfTmpPath
	} else if file.ConvertedPdfTmpPath != nil {
		ocrInputPath = *file.ConvertedPdfTmpPath
	}

	languages := file.DetectedLanguages
	if len(languages) == 0 {
		detected, err := c.runner.DetectLanguages(ctx, documentID, ocrInputPath)
		if err != nil {
			c.logger.Warn(documentID, "pre-OCR language detection failed, using the full language list: %v", err)
		} else if len(detected) > 0 {
			languages = detected
			file.DetectedLanguages = detected
			c.persistDetectedLanguages(ctx, taskID, detected)
		}
	}

	// Per-page progress is deferred to a follow-up plan: the internal-ocr
	// subprocess streams "OCR page N/M" lines to the logs every 10 pages, but
	// they are not wired into the progress callback yet. Report the step with
	// the page total so the job doesn't look stale.
	if file.PageCount > 0 {
		report("ocr", fmt.Sprintf("page 0/%d", file.PageCount), 0)
	} else {
		report("ocr", "", 0)
	}
	ocrResult, err := c.runner.OCR(ctx, documentID, ocrInputPath, mode, languages)
	memAfterOCR := log.ReadMemSnapshot()
	c.logger.Debug(documentID, "OCR: %s (RSS now %s)", log.FormatMemDelta(memBeforeOCR, memAfterOCR), log.FormatBytes(memAfterOCR.RSS))
	if err != nil {
		c.logger.Error(documentID, "OCR failed for %s: %v", file.Name, err)
		return file, &task.Error{ReqID: documentID, Err: err}
	}
	if file.PageCount > 0 {
		report("ocr", fmt.Sprintf("page %d/%d", file.PageCount, file.PageCount), 100)
	}

	extractResult, err := c.runner.ExtractText(ctx, *ocrResult.TmpPath, mime.PDF)
	memAfterFinal := log.ReadMemSnapshot()
	c.logger.Debug(documentID, "extractText (post-OCR): %s", log.FormatMemDelta(memAfterOCR, memAfterFinal))
	if err != nil {
		return file, &task.Error{ReqID: documentID, Err: fmt.Errorf("text extraction failed for ocrd file: %w", err)}
	}

	if extractResult.Text != nil && *extractResult.Text != "" {
		if extractResult.Garbled {
			c.logger.Warn(documentID, "OCR output for %s is still garbled; check that consumer.ocr.languages matches the document", file.Name)
		}
		file.Text = sql.NullString{String: *extractResult.Text, Valid: true}
	} else {
		file.Text = sql.NullString{Valid: false}
	}
	file.OCRTmpPath = ocrResult.TmpPath

	c.logger.Debug(documentID, "extractText complete: RSS %s (total delta: %s)",
		log.FormatBytes(memAfterFinal.RSS),
		log.FormatMemDelta(memBeforeAll, memAfterFinal))

	return file, nil
}

// persistDetectedLanguages parks the detected language set on the consume task's payload so a retry reuses
// it without a second vision call. The write is best-effort: a task id with no running row (direct CLI
// runs) or a failed write only costs a repeated detection.
func (c *Consumer) persistDetectedLanguages(ctx context.Context, taskID string, languages []string) {
	if taskID == "" {
		return
	}

	payload, err := json.Marshal(languages)
	if err != nil {
		c.logger.Debug("", "marshal detected languages: %v", err)
		return
	}

	rows, err := c.client.UpdateTaskPayloadLanguages(ctx, database.UpdateTaskPayloadLanguagesParams{
		Languages: payload,
		TaskID:    taskID,
	})
	if err != nil {
		c.logger.Debug("", "persist detected languages for task %s: %v", taskID, err)
		return
	}
	if rows == 0 {
		c.logger.Debug("", "detected languages not persisted: task %s is not running", taskID)
	}
}
