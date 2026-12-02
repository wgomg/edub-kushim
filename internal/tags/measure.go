package tags

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/log"
	"github.com/wgomg/edub-kushim/internal/task"
)

// Runner runs measurement sweeps over the tag store: one Run snapshots the
// promoted tags under a repeatable-read transaction, records evidence
// readings for every tag and pair (alias-collapsed through the reader),
// derives the review worklists, and persists the readings in the same
// transaction.
type Runner struct {
	client   *database.Client
	reader   *ExtensionReader
	keepRuns int
}

// NewRunner wires the measurement sweep; aliases resolves tag aliases so
// every reading is recorded under canonical names, and keepRuns bounds the
// substrate by run count after every run, zero-work ones included (zero keeps
// every run).
func NewRunner(client *database.Client, aliases AliasResolver, keepRuns int) *Runner {
	return &Runner{
		client:   client,
		reader:   NewExtensionReader(aliases),
		keepRuns: keepRuns,
	}
}

// MeasureTaskHandler runs one measurement sweep as a blocking task; the report it returns is stored as the
// task result.
type MeasureTaskHandler struct {
	runner *Runner
	logger *log.Logger
}

// NewMeasureTaskHandler wires the handler to the measurement runner and the logger.
func NewMeasureTaskHandler(runner *Runner, logger *log.Logger) *MeasureTaskHandler {
	return &MeasureTaskHandler{runner: runner, logger: logger}
}

// Handle runs the measurement sweep under the maintenance lock the caller holds and returns its serialized
// report; the sweep writes versioned evidence, so the lock is a precondition.
func (h *MeasureTaskHandler) Handle(ctx context.Context, _ task.Task) (json.RawMessage, error) {
	count, err := h.runner.client.Queries.CountTags(ctx)
	if err != nil {
		return nil, fmt.Errorf("count tags: %w", err)
	}
	h.logger.Info("", "tag measure run starting: %d tags in store", count)

	report, err := h.runner.Run(ctx, uuid.New())
	if err != nil {
		return nil, fmt.Errorf("tag measure: %w", err)
	}

	raw, err := json.Marshal(report)
	if err != nil {
		return nil, fmt.Errorf("marshal tag measure report: %w", err)
	}
	h.logger.Info("", "tag measure run %s: snapshot=%s rule_set=%s tags=%d pruned_rows=%d operators=%v states=%v skipped=%v worklists=%+v",
		report.RunID, report.SnapshotAt.Format(time.RFC3339), report.RuleSetVersion, report.Tags,
		report.PrunedRows, report.Operators, report.States, report.Skipped, report.Worklists)
	return raw, nil
}

// Report is one measurement sweep's serialized summary; a skipped sweep reports ZeroWork.
type Report struct {
	RunID          string         `json:"run_id"`
	SnapshotAt     time.Time      `json:"snapshot_at"`
	RuleSetVersion string         `json:"rule_set_version"`
	ZeroWork       bool           `json:"zero_work"`
	Tags           int            `json:"tags"`
	PrunedRows     int64          `json:"pruned_rows"`
	Operators      map[string]int `json:"operators"`
	States         map[string]int `json:"states"`
	Skipped        map[string]int `json:"skipped"`
	Worklists      WorklistCounts `json:"worklists"`
}

// WorklistCounts tallies the derived review worklists, gray entries
// (review needed) counted apart from firm ones.
type WorklistCounts struct {
	Twins          int `json:"twins"`
	TwinsGray      int `json:"twins_gray"`
	CompoundSplits int `json:"compound_splits"`
	CompoundsGray  int `json:"compounds_gray"`
	Siblings       int `json:"siblings"`
	SiblingsGray   int `json:"siblings_gray"`
}

// Run records one measurement sweep, or reports ZeroWork when the store is unchanged since the last completed
// run under the current rule set. Both paths enforce the retention window, so a lowered keepRuns takes effect
// without waiting for a store mutation.
func (r *Runner) Run(ctx context.Context, runID uuid.UUID) (*Report, error) {
	proceed, err := r.open(ctx)
	if err != nil {
		return nil, err
	}

	var report *Report
	if !proceed {
		report, err = r.zeroWorkReport(ctx, runID)
	} else {
		report, err = r.sweep(ctx, runID)
		if err != nil {
			return nil, RearmStoreSignal(ctx, r.client, SignalMeasureChanged, err)
		}
	}
	if err != nil {
		return nil, err
	}
	if err := r.prune(ctx, report); err != nil {
		return nil, err
	}
	return report, nil
}

// prune enforces keepRuns after the sweep's snapshot transaction has closed, so the retention delete never
// extends it. A zero-work pass prunes as well: the bound belongs to the store, not to its activity. keepRuns
// at or below zero disables pruning.
func (r *Runner) prune(ctx context.Context, report *Report) error {
	if r.keepRuns <= 0 {
		return nil
	}
	pruned, err := r.client.Queries.PruneTagMeasurements(ctx, int32(r.keepRuns))
	if err != nil {
		return fmt.Errorf("prune measurement runs: %w", err)
	}
	report.PrunedRows = pruned
	return nil
}

// open begins the measurement's opening gate: it reports whether the store changed since the last completed
// sweep under the current rule set. The flag's clear commits before the sweep opens, and a rule-set change
// re-measures even when no mutation re-armed the flag.
func (r *Runner) open(ctx context.Context) (bool, error) {
	changed, err := OpenStoreSignal(ctx, r.client, SignalMeasureChanged)
	if err != nil {
		return false, err
	}
	if changed {
		return true, nil
	}
	run, err := r.client.Queries.LatestTagWorklistRun(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("latest tag worklist run: %w", err)
	}
	return errors.Is(err, sql.ErrNoRows) || run.RuleSetVersion != RuleSetVersion, nil
}

func (r *Runner) zeroWorkReport(ctx context.Context, runID uuid.UUID) (*Report, error) {
	tags, err := r.client.Queries.CountTags(ctx)
	if err != nil {
		return nil, fmt.Errorf("count tags: %w", err)
	}
	snapshotAt, err := r.client.Queries.SnapshotNow(ctx)
	if err != nil {
		return nil, fmt.Errorf("read snapshot instant: %w", err)
	}
	return &Report{
		RunID:          runID.String(),
		SnapshotAt:     snapshotAt,
		RuleSetVersion: RuleSetVersion,
		ZeroWork:       true,
		Tags:           int(tags),
	}, nil
}

func (r *Runner) sweep(ctx context.Context, runID uuid.UUID) (*Report, error) {
	tx, err := r.client.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, fmt.Errorf("begin tag measure transaction: %w", err)
	}
	defer tx.Rollback()

	q := r.client.Queries.WithTx(tx)
	store := NewStore(q)

	snapshotAt, err := q.SnapshotNow(ctx)
	if err != nil {
		return nil, fmt.Errorf("read snapshot instant: %w", err)
	}
	snap, err := store.LoadSnapshot(ctx)
	if err != nil {
		return nil, err
	}

	report := &Report{
		SnapshotAt:     snapshotAt,
		RuleSetVersion: RuleSetVersion,
		Tags:           len(snap.Tags),
		Operators:      map[string]int{},
		States:         map[string]int{},
		Skipped:        map[string]int{},
	}

	records, err := r.build(ctx, store, snap, report)
	if err != nil {
		return nil, err
	}

	worklists := DeriveWorklists(records)
	for _, t := range worklists.Twins {
		if t.Gray {
			report.Worklists.TwinsGray++
		} else {
			report.Worklists.Twins++
		}
	}
	for _, c := range worklists.CompoundSplits {
		if c.Gray {
			report.Worklists.CompoundsGray++
		} else {
			report.Worklists.CompoundSplits++
		}
	}
	for _, s := range worklists.Siblings {
		if s.Gray {
			report.Worklists.SiblingsGray++
		} else {
			report.Worklists.Siblings++
		}
	}

	if err := store.InsertRecords(ctx, runID, snapshotAt, RuleSetVersion, records); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit tag measure transaction: %w", err)
	}

	report.RunID = runID.String()
	return report, nil
}

func (r *Runner) build(ctx context.Context, store *Store, snap *Snapshot, report *Report) ([]Record, error) {
	records := make([]Record, 0, len(snap.Tags)+len(snap.Pairs))

	seenLabel := make(map[string]bool, len(snap.Tags))
	for _, t := range snap.Tags {
		label := r.reader.Canonical(t.Name)
		if seenLabel[label] {
			report.Skipped["alias_collapsed"]++
			continue
		}
		seenLabel[label] = true
		mass := snap.MassOf(t.ID)
		records = append(records, Record{
			Operator: OperatorMass,
			Operands: []string{label},
			Numbers: map[string]any{
				NumberMass:        mass,
				NumberProvisional: t.Provisional,
			},
			State: stateForMass(mass),
		})
	}

	pairs := make([]Pair, 0, len(snap.Pairs))
	for p := range snap.Pairs {
		pairs = append(pairs, p)
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].A != pairs[j].A {
			return pairs[i].A < pairs[j].A
		}
		return pairs[i].B < pairs[j].B
	})
	for _, p := range pairs {
		tagA, okA := snap.Tag(p.A)
		tagB, okB := snap.Tag(p.B)
		if !okA || !okB {
			continue
		}
		labelA := r.reader.Canonical(tagA.Name)
		labelB := r.reader.Canonical(tagB.Name)
		if labelA == labelB {
			report.Skipped["alias_collapsed"]++
			continue
		}
		reading := NewOverlapReading(labelA, labelB, snap.MassOf(p.A), snap.MassOf(p.B), snap.Intersection(p.A, p.B))
		records = append(records, Record{
			Operator: OperatorOverlap,
			Operands: []string{labelA, labelB},
			Numbers: map[string]any{
				NumberIntersection:       reading.Intersection,
				NumberUnion:              reading.Union,
				NumberJaccard:            reading.Jaccard,
				NumberOverlapCoefficient: reading.OverlapCoefficient,
				NumberContainmentA:       reading.ContainmentA,
				NumberContainmentB:       reading.ContainmentB,
				NumberMassA:              reading.MassA,
				NumberMassB:              reading.MassB,
			},
			State: reading.State,
		})
	}

	compounds := r.compounds(snap, report)
	reconstructibility, err := r.reconstructibility(ctx, store, snap, compounds)
	if err != nil {
		return nil, err
	}
	records = append(records, reconstructibility...)
	records = append(records, partCoverageRecords(snap, compounds)...)

	for _, rec := range records {
		report.Operators[string(rec.Operator)]++
		report.States[string(rec.State)]++
	}
	return records, nil
}

type compound struct {
	tag   Tag
	label string
	parts []string
}

func (r *Runner) compounds(snap *Snapshot, report *Report) []compound {
	out := make([]compound, 0, len(snap.Tags))
	for _, t := range snap.Tags {
		switch ClassifyShape(t.Name) {
		case ShapeCompound:
			// the retrospective decomposition mirrors the gate's coarsest in-order cover over store values:
			// a contiguous segment already a store tag is preferred whole over its atomization. A compound
			// whose words no store span covers keeps its content words, so the measurement still reports it.
			content := DeriveParts(t.Name)
			resolve := func(span string) (string, bool) {
				if _, ok := snap.TagByName(span); ok {
					return span, true
				}
				return "", false
			}
			parts := GreedyCover(content, resolve, true)
			if len(parts) == 0 {
				parts = content
			}
			out = append(out, compound{tag: t, label: r.reader.Canonical(t.Name), parts: parts})
		case ShapeTooLong:
			report.Skipped["too_long"]++
		case ShapeNonEnglish:
			report.Skipped["non_english"]++
		case ShapeNoParts:
			report.Skipped["no_parts"]++
		}
	}
	return out
}

func (r *Runner) reconstructibility(ctx context.Context, store *Store, snap *Snapshot, compounds []compound) ([]Record, error) {
	var compoundIDs, partIDs []int64
	parts := make([]map[string]Tag, len(compounds))
	for i, c := range compounds {
		parts[i] = make(map[string]Tag, len(c.parts))
		for _, part := range c.parts {
			tag, ok := snap.TagByName(part)
			if !ok {
				continue
			}
			parts[i][part] = tag
			compoundIDs = append(compoundIDs, c.tag.ID)
			partIDs = append(partIDs, tag.ID)
		}
	}

	intersections, err := store.CompoundIntersections(ctx, compoundIDs, partIDs)
	if err != nil {
		return nil, err
	}

	records := make([]Record, 0, len(compounds))
	for i, c := range compounds {
		missing := len(c.parts) - len(parts[i])
		reading := NewReconstructibilityReading(c.label, c.parts, snap.MassOf(c.tag.ID), 0, 0)
		if missing == 0 {
			counts := intersections[c.tag.ID]
			reading = NewReconstructibilityReading(c.label, c.parts, snap.MassOf(c.tag.ID),
				counts.PartsIntersection, counts.Both)
		}
		records = append(records, Record{
			Operator: OperatorReconstructibility,
			Operands: append([]string{c.label}, c.parts...),
			Numbers: map[string]any{
				NumberCompoundMass:      reading.CompoundMass,
				NumberPartsIntersection: reading.PartsIntersection,
				NumberBoth:              reading.Both,
				NumberExcess:            reading.Excess,
				NumberDeficit:           reading.Deficit,
				NumberExcessRatio:       reading.ExcessRatio,
				NumberDeficitRatio:      reading.DeficitRatio,
				NumberPartCount:         len(c.parts),
				NumberMissingParts:      missing,
			},
			State:   reading.State,
			Caveats: []string{CaveatNoAdjectiveFolding},
		})
	}
	return records, nil
}

func partCoverageRecords(snap *Snapshot, compounds []compound) []Record {
	productivity := partProductivity(compounds)
	records := make([]Record, 0, len(compounds))
	for _, c := range compounds {
		for _, part := range c.parts {
			tag, exists := snap.TagByName(part)
			var partMass, inCompound int64
			if exists {
				partMass = snap.MassOf(tag.ID)
				inCompound = snap.Intersection(c.tag.ID, tag.ID)
			}
			reading := NewPartCoverageReading(c.label, part, snap.MassOf(c.tag.ID), partMass, inCompound, productivity[part])
			records = append(records, Record{
				Operator: OperatorPartCoverage,
				Operands: []string{c.label, part},
				Numbers: map[string]any{
					NumberCompoundMass: reading.CompoundMass,
					NumberPartMass:     reading.PartMass,
					NumberInCompound:   reading.InCompound,
					NumberCoverage:     reading.Coverage,
					NumberProductivity: reading.Productivity,
					NumberPartExists:   exists,
				},
				State: reading.State,
			})
		}
	}
	return records
}

func partProductivity(compounds []compound) map[string]int64 {
	out := make(map[string]int64)
	for _, c := range compounds {
		seen := make(map[string]struct{}, len(c.parts))
		for _, part := range c.parts {
			if _, ok := seen[part]; ok {
				continue
			}
			seen[part] = struct{}{}
			out[part]++
		}
	}
	return out
}

// AliasResolver resolves a tag name to its canonical (alias-collapsed)
// form; the curation tag service is the production implementation.
type AliasResolver interface {
	Resolve(name string) string
}

// SelfAliasResolver maps every name to itself; NewExtensionReader uses it
// when no alias resolver is provided.
type SelfAliasResolver struct{}

// Resolve maps a name to itself.
func (SelfAliasResolver) Resolve(name string) string { return name }

// ExtensionReader canonicalizes tag names through the alias resolver
// before readings are recorded, so aliased names collapse onto their
// canonical form in the measurement vocabulary.
type ExtensionReader struct {
	aliases AliasResolver
}

// NewExtensionReader wires the reader; a nil resolver falls back to the
// identity mapping.
func NewExtensionReader(aliases AliasResolver) *ExtensionReader {
	if aliases == nil {
		aliases = SelfAliasResolver{}
	}
	return &ExtensionReader{aliases: aliases}
}

// Canonical resolves a name through the alias resolver.
func (r *ExtensionReader) Canonical(name string) string { return r.aliases.Resolve(name) }
