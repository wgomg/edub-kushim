package tags

import (
	"context"
	"maps"

	"github.com/wgomg/edub-kushim/internal/database"
	"github.com/wgomg/edub-kushim/internal/log"
)

// RuleExpansion applies the recorded operator split rules to name lists for one emission. It caches every
// rule it has looked up, so a name is queried once however many lists it appears in, and it substitutes each
// distinct name at most once per list expansion, so a rule chained through another rule's parts resolves to
// its final parts while a cyclic rule degrades to the names reached before the cycle repeats instead of
// looping.
type RuleExpansion struct {
	queries    *database.Queries
	logger     *log.Logger
	splitStamp string
	rules      map[string][]string
	queried    map[string]bool
}

// NewRuleExpansion builds an expansion over the given queries, logger and split-rule criteria stamp; the
// stamp is what every applied-rule log line records, and the caller supplies it so this package stays clear
// of the judge's analyzer (ADR 0012). The rule and query caches are owned by the expansion, so callers share
// one across the lists of a single emission.
func NewRuleExpansion(queries *database.Queries, logger *log.Logger, splitStamp string) *RuleExpansion {
	return &RuleExpansion{
		queries:    queries,
		logger:     logger,
		splitStamp: splitStamp,
		rules:      make(map[string][]string),
		queried:    make(map[string]bool),
	}
}

// Expand rewrites a name list under the recorded rules to a fixpoint: a ruled name is replaced in place by
// its recorded parts, first-seen order and deduplicated, and the parts a substitution introduces are checked
// again. Each distinct name is substituted at most once, which bounds the work. The input is returned
// unchanged when no rule applies; a non-nil error is returned only when a rule lookup fails.
func (e *RuleExpansion) Expand(ctx context.Context, names []string, reqID string) ([]string, error) {
	out := names
	substituted := make(map[string]bool)
	for {
		if err := e.prefetch(ctx, out); err != nil {
			return nil, err
		}

		next := make([]string, 0, len(out))
		seen := make(map[string]bool, len(out))
		changed := false
		for _, name := range out {
			key := StoredName(name)
			parts, ruled := e.rules[key]
			if ruled && substituted[key] {
				// a second occurrence of the same stored name is dropped rather than kept: the list must never carry
				// a ruled name whose substitution already happened, or a variant spelling would survive
				continue
			}
			if !ruled {
				if !seen[name] {
					seen[name] = true
					next = append(next, name)
				}
				continue
			}
			substituted[key] = true
			changed = true
			e.logger.Info(reqID, "tag split[%s]: apply operator rule %q → %q",
				e.splitStamp, name, parts)
			for _, part := range parts {
				if seen[part] {
					continue
				}
				seen[part] = true
				next = append(next, part)
			}
		}
		if !changed {
			return out, nil
		}
		out = next
	}
}

// prefetch looks up the recorded rules for every name not yet queried in one batch, so callers expanding
// several lists pay one query per fixpoint wave instead of one per list.
func (e *RuleExpansion) prefetch(ctx context.Context, names []string) error {
	pending := make([]string, 0, len(names))
	pendingKeys := make(map[string]bool, len(names))
	for _, name := range names {
		key := StoredName(name)
		if key == "" || e.queried[key] || pendingKeys[key] {
			continue
		}
		pendingKeys[key] = true
		pending = append(pending, name)
	}
	if len(pending) == 0 {
		return nil
	}
	for _, name := range pending {
		e.queried[StoredName(name)] = true
	}
	rules, err := OperatorSplitsForNames(ctx, e.queries, pending)
	if err != nil {
		return err
	}
	maps.Copy(e.rules, rules)
	return nil
}

// ExpandDerived applies the recorded rules to the names the split gate derives after its entry pass: a
// judged split's components, a kept compound's alongside parts, and the composition rows' parts are emitted
// as the gate decided them, so a rule recorded for one of them would otherwise re-birth the ruled compound
// whole. The alongside map and every row's parts are rewritten in place; the expanded flat list is returned.
// The derived names share the entry pass's query cache and are prefetched together, so the query count does
// not grow with the number of kept compounds. A non-nil error is returned only when a rule lookup fails.
func (e *RuleExpansion) ExpandDerived(ctx context.Context, names []string, alongside map[string][]string, rows []CompositionRow, reqID string) ([]string, error) {
	derived := make([]string, 0, len(names))
	derived = append(derived, names...)
	for _, parts := range alongside {
		derived = append(derived, parts...)
	}
	for _, row := range rows {
		derived = append(derived, row.Parts...)
	}
	if err := e.prefetch(ctx, derived); err != nil {
		return nil, err
	}
	expanded, err := e.Expand(ctx, names, reqID)
	if err != nil {
		return nil, err
	}
	for compound, parts := range alongside {
		expandedParts, err := e.Expand(ctx, parts, reqID)
		if err != nil {
			return nil, err
		}
		alongside[compound] = expandedParts
	}
	for i := range rows {
		expandedParts, err := e.Expand(ctx, rows[i].Parts, reqID)
		if err != nil {
			return nil, err
		}
		rows[i].Parts = expandedParts
	}
	return expanded, nil
}

// RuledParts returns each ruled name's recorded operator split parts, keyed by the store's name recipe and
// expanded to a fixpoint so a chained rule resolves fully. Names without a rule are absent from the result,
// and a non-nil error is returned only when a rule lookup fails. It is the post-identity guard's entry
// point, which must apply the split gate's rules to the names identity resolved; passing every candidate
// name in one call resolves chains shared between names with a single set of rule lookups.
func (e *RuleExpansion) RuledParts(ctx context.Context, names []string, reqID string) (map[string][]string, error) {
	if err := e.prefetch(ctx, names); err != nil {
		return nil, err
	}
	landings := make([]string, 0, len(e.rules))
	for landing := range e.rules {
		landings = append(landings, landing)
	}
	partsByLanding := make(map[string][]string, len(landings))
	for _, landing := range landings {
		parts, err := e.Expand(ctx, []string{landing}, reqID)
		if err != nil {
			return nil, err
		}
		partsByLanding[landing] = parts
	}
	return partsByLanding, nil
}

// OperatorSplitsForNames returns each named candidate's recorded operator split rule: the parts an operator
// chose when splitting that name. The rule is durable rather than version-scoped, because it carries an
// operator decision instead of model evidence, and the emission gate applies it before name classification,
// so a re-emitted name resolves to these parts and never re-enters judgment. Names are normalized to the
// store's name recipe (StoredName), matching the rule table's keys; candidates without a rule are absent from
// the result, and empty input returns an empty map.
func OperatorSplitsForNames(ctx context.Context, q *database.Queries, names []string) (map[string][]string, error) {
	normalized := distinctNames(names, StoredName)
	if len(normalized) == 0 {
		return map[string][]string{}, nil
	}
	rows, err := q.ListTagOperatorSplitsForNames(ctx, normalized)
	if err != nil {
		return nil, err
	}
	rules := make(map[string][]string, len(rows))
	for _, row := range rows {
		rules[row.Candidate] = row.Parts
	}
	return rules, nil
}
