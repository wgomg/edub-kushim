package consumption

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/wgomg/edub-kushim/internal/task"
	"github.com/wgomg/edub-kushim/internal/testutil"
)

func TestConsumerProcessEpubFile(t *testing.T) {
	consumer, cfg, client, cleanup := setupConsumerTest(t)
	defer cleanup()

	epubPath := filepath.Join(cfg.Storage.ConsumptionDir, "test-book.epub")
	testutil.CreateMinimalEpub(t, epubPath, "Hello from EPUB")

	file, err := FileFromPath(epubPath)
	testutil.AssertNoError(t, err, "file from path")
	testutil.AssertEqual(t, file.MimeType, "application/epub+zip", "original type")

	docID := uuid.New().String()
	processed, err := consumer.Process(context.Background(), file, docID, "", task.NoopProgress)
	testutil.AssertNoError(t, err, "process epub")

	t.Run("document record created", func(t *testing.T) {
		doc, err := client.GetDocument(context.Background(), docID)
		testutil.AssertNoError(t, err, "get document")
		testutil.AssertEqual(t, doc.OriginalType, "application/epub+zip", "original type")
	})

	t.Run("original stored with epub extension", func(t *testing.T) {
		if processed.StorageOriginalPath == nil {
			t.Fatal("expected original path")
		}
		if !strings.HasSuffix(*processed.StorageOriginalPath, ".epub") {
			t.Errorf("original should have .epub extension, got: %s", *processed.StorageOriginalPath)
		}
	})

	t.Run("processed stored as pdf", func(t *testing.T) {
		if processed.StorageProcessedPath == nil {
			t.Fatal("expected processed path")
		}
		if !strings.HasSuffix(*processed.StorageProcessedPath, ".pdf") {
			t.Errorf("processed should have .pdf extension, got: %s", *processed.StorageProcessedPath)
		}
	})

	t.Run("text content present", func(t *testing.T) {
		doc, _ := client.GetDocument(context.Background(), docID)
		if !doc.TextContent.Valid || doc.TextContent.String == "" {
			t.Fatal("expected text content")
		}
	})

	t.Run("page count is 1", func(t *testing.T) {
		doc, _ := client.GetDocument(context.Background(), docID)
		if doc.PageCount != 1 {
			t.Errorf("expected page count 1, got %d", doc.PageCount)
		}
	})
}

func TestConsumerProcessEpubFileConverterDisabled(t *testing.T) {
	consumer, cfg, _, cleanup := setupConsumerTest(t)
	defer cleanup()

	consumer.config.Consumer.Converter.Enabled = false

	epubPath := filepath.Join(cfg.Storage.ConsumptionDir, "disabled-converter.epub")
	testutil.CreateMinimalEpub(t, epubPath, "Hello from EPUB")

	file, err := FileFromPath(epubPath)
	testutil.AssertNoError(t, err, "file from path")

	docID := uuid.New().String()
	processed, err := consumer.Process(context.Background(), file, docID, "", task.NoopProgress)
	testutil.AssertNoError(t, err, "process epub with converter disabled")

	t.Run("processed stored as pdf despite disabled converter", func(t *testing.T) {
		if processed.StorageProcessedPath == nil {
			t.Fatal("expected processed path")
		}
		if !strings.HasSuffix(*processed.StorageProcessedPath, ".pdf") {
			t.Errorf("processed should have .pdf extension, got: %s", *processed.StorageProcessedPath)
		}
	})

	t.Run("original stored with epub extension", func(t *testing.T) {
		if processed.StorageOriginalPath == nil {
			t.Fatal("expected original path")
		}
		if !strings.HasSuffix(*processed.StorageOriginalPath, ".epub") {
			t.Errorf("original should have .epub extension, got: %s", *processed.StorageOriginalPath)
		}
	})
}
