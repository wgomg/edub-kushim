package curation

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/wgomg/edub-kushim/internal/errs"
	"github.com/wgomg/edub-kushim/internal/tags"
)

// SiblingSnapshot is the latest measurement run's containment readings with the run identity they came from;
// Absent marks the zero-data state (no measurement run yet), where the list is empty by definition rather
// than a store with no siblings.
type SiblingSnapshot struct {
	RunID      string
	SnapshotAt time.Time
	Absent     bool
	Readings   []tags.Sibling
}

// ListSiblings returns the latest measurement run's containment readings for the review surface, the
// review band first so the pairs a human should weigh come before the firm ones. The filter text keeps
// only the pairs whose either name contains it, case-insensitively; empty text keeps every pair. Only
// the run's overlap records are read and, under the current cuts, nothing is written.
func (s *Tag) ListSiblings(ctx context.Context, text string) (SiblingSnapshot, error) {
	snap, err := tags.NewStore(s.client.Queries).SiblingWorklist(ctx)
	if err != nil {
		return SiblingSnapshot{}, errs.FromDB(err, "list sibling readings")
	}

	out := SiblingSnapshot{Absent: snap.Absent, Readings: snap.Worklists.Siblings}
	if !snap.Absent {
		out.RunID = snap.RunID.String()
		out.SnapshotAt = snap.SnapshotAt
	}
	out.Readings = slices.DeleteFunc(out.Readings, func(pair tags.Sibling) bool {
		return !siblingNameMatches(pair, text)
	})
	sort.SliceStable(out.Readings, func(i, j int) bool { return out.Readings[i].Gray && !out.Readings[j].Gray })
	return out, nil
}

// siblingNameMatches reports whether either name in the pair contains text, case-insensitively; empty
// text matches every pair.
func siblingNameMatches(pair tags.Sibling, text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(strings.ToLower(pair.A), lower) || strings.Contains(strings.ToLower(pair.B), lower)
}
