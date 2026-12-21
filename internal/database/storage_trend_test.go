package database

import (
	"context"
	"testing"
)

func TestStorageTrendDailyBoundedWindow(t *testing.T) {
	client := NewTestClient(t)
	ctx := context.Background()
	for _, tbl := range []string{"document_tag", "document_people", "document"} {
		if _, err := client.DB().ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
			t.Fatalf("clear %s: %v", tbl, err)
		}
	}

	// 370 ingest days, one byte each, push the oldest days past the 365-day window
	for g := 1; g <= 370; g++ {
		id := CreateUniqueDocument(t, client.Queries, "trend history")
		if _, err := client.DB().ExecContext(ctx,
			"UPDATE document SET created_at = CURRENT_TIMESTAMP - ($1::int * interval '1 day'), file_size = 1 WHERE id = $2",
			g, id); err != nil {
			t.Fatalf("backdate history doc %d: %v", g, err)
		}
	}
	today := CreateUniqueDocument(t, client.Queries, "trend today")
	if _, err := client.DB().ExecContext(ctx,
		"UPDATE document SET file_size = 5 WHERE id = $1", today); err != nil {
		t.Fatalf("size today doc: %v", err)
	}

	rows, err := client.Queries.StorageTrendDaily(ctx)
	if err != nil {
		t.Fatalf("storage trend: %v", err)
	}
	if len(rows) != 365 {
		t.Fatalf("expected the 365-day ingest-day window, got %d rows", len(rows))
	}

	var dailySum int64
	for _, row := range rows {
		dailySum += row.DailyBytes
	}
	if dailySum != 369 {
		t.Fatalf("returned daily bytes = %d, want the 365 in-window days only (369)", dailySum)
	}
	// the window drops the six oldest days but each row's cumulative still
	// covers all history up to that day: the oldest returned row totals the
	// six dropped bytes plus its own, and today's row is the full library
	if rows[0].CumulativeBytes != 7 {
		t.Fatalf("oldest row cumulative = %d, want 7", rows[0].CumulativeBytes)
	}
	if got := rows[len(rows)-1].CumulativeBytes; got != 375 {
		t.Fatalf("today row cumulative = %d, want 375", got)
	}

	agg, err := client.Queries.DocumentAggregates(ctx)
	if err != nil {
		t.Fatalf("aggregates: %v", err)
	}
	if agg.TotalBytes != 375 {
		t.Fatalf("aggregate total bytes = %d, want 375", agg.TotalBytes)
	}
}
