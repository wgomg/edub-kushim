package tags

import (
	_ "embed"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
)

// ProposedFold proposes the lemma-folded form of a name, or "" when the
// name is already in base form. In-dictionary tokens fold through the
// lemmatizer; a token the dictionary does not know falls back to a
// conservative plural strip, so plurals the dictionary lacks still reach
// the fold gate. A proposed fold is never written unconfirmed; the
// judging body's gate decides.
func ProposedFold(name string) string {
	tokens := strings.Fields(name)
	changed := false
	for i, token := range tokens {
		lemma := lemmaOf(token)
		// unchanged means either a base form or a word outside the
		// dictionary; only the unknown word takes the plural fallback,
		// or known base forms ending in s would propose junk strips
		if lemma == token && !isEnglishWord(token) {
			lemma = pluralStrip(token)
		}
		if lemma != token {
			tokens[i] = lemma
			changed = true
		}
	}
	if !changed {
		return ""
	}
	return strings.Join(tokens, " ")
}

// pluralStrip applies the conservative plural fallback to one token the
// lemmatizer leaves unchanged and does not know (ProposedFold's fallback):
// all lowercase ASCII letters, length ≥ 5, -ies becomes -y and a final -s
// that is not -ss, -us, or -is is dropped. Anything else stands.
func pluralStrip(token string) string {
	if len(token) < 5 || !isLowerASCII(token) {
		return token
	}
	if strings.HasSuffix(token, "ies") {
		return token[:len(token)-3] + "y"
	}
	if strings.HasSuffix(token, "s") && !strings.HasSuffix(token, "ss") &&
		!strings.HasSuffix(token, "us") && !strings.HasSuffix(token, "is") {
		return token[:len(token)-1]
	}
	return token
}

// StoreNames builds the Key(name)-to-name view of a store's names, the
// first name winning when two names share a key. Equality resolution and
// derivational proposals read the same view, so both land on the same
// store row.
func StoreNames(names []string) map[string]string {
	byKey := make(map[string]string, len(names))
	for _, name := range names {
		key := Key(name)
		if _, ok := byKey[key]; !ok {
			byKey[key] = name
		}
	}
	return byKey
}

// StoreNamesOf builds the Key(name)-to-name view of a set of names; it is
// StoreNames for callers that hold the store's names as a set.
func StoreNamesOf(names map[string]struct{}) map[string]string {
	list := make([]string, 0, len(names))
	for name := range names {
		list = append(list, name)
	}
	return StoreNames(list)
}

// ProposedDerivationalFold proposes the noun base of an adjective through the derivational suffix
// transforms, or "" when no transform output is a store value. The proposal is store-anchored: a base
// only exists when the store already holds it, so a confirmed fold always resolves onto that row, and
// two distinct store hits are ambiguity, not a fold. Irregular demonyms outside the transform set stay;
// the judging body's gate decides before anything is applied (docs/specs/tags/atomicity.md §3.1,
// docs/specs/tags/canonical-form.md §3.4). storeNames maps Key(storeName) to the store's name.
func ProposedDerivationalFold(name string, storeNames map[string]string) string {
	if len(strings.Fields(name)) != 1 || len(name) < 6 || !isLowerASCII(name) {
		return ""
	}
	return storeAnchor(derivationalBases(name), storeNames)
}

// storeAnchor resolves candidate bases onto a store view (Key(storeName)→storeName): it returns the store
// name the single base the store holds maps to, or "" when no base hits or two distinct bases hit — two
// hits are ambiguity, not a fold. The attested seam fold and the judged path's derivational proposal share
// this anchoring rule, so both stay store-anchored and ambiguity-safe by construction.
func storeAnchor(bases []string, storeNames map[string]string) string {
	hit := ""
	for _, base := range bases {
		storeName, ok := storeNames[Key(base)]
		if !ok {
			continue
		}
		if hit != "" && storeName != hit {
			return ""
		}
		hit = storeName
	}
	return hit
}

// derivationalBases returns the candidate base forms one suffix pass over
// a name produces; the store decides which of them is real.
func derivationalBases(name string) []string {
	var bases []string
	for _, t := range derivationalSuffixes {
		if before, ok := strings.CutSuffix(name, t.suffix); ok {
			bases = append(bases, before+t.replacement)
		}
	}
	return bases
}

// derivationalSuffixes are the adjective→noun transforms the proposal
// applies, pinned to the observed classes: -an and -n strip
// (chilean→chile, american→america) and -al either strips or takes a final
// s (political→politic, political→politics), whichever the store holds.
var derivationalSuffixes = []struct{ suffix, replacement string }{
	{"an", ""},
	{"n", ""},
	{"al", ""},
	{"al", "s"},
}

// morphographicMaxDistance is the edit-distance bound the morphographic
// proposal allows between a candidate and a single-token store key.
const morphographicMaxDistance = 2

// ProposedMorphologicalFold proposes a single-token store value reachable from an unrecognized
// single-token name by at most morphographicMaxDistance edits (mexican→mexico), or "" when none is,
// when two distinct store values are in reach (ambiguity is not a fold), or when the name is not one
// lowercase-ASCII token of at least six letters. Store-anchored by construction, exactly like the
// derivational proposer: a confirmed fold always resolves onto an existing row, and only single-token
// store keys participate. The judging body's gate decides before anything is applied
// (docs/specs/tags/atomicity.md §3.1). storeNames maps Key(storeName) to the store's name.
func ProposedMorphologicalFold(name string, storeNames map[string]string) string {
	if len(strings.Fields(name)) != 1 || len(name) < 6 || !isLowerASCII(name) {
		return ""
	}
	hit := ""
	for key := range storeNames {
		if len(strings.Fields(key)) != 1 || boundedEditDistance(name, key) > morphographicMaxDistance {
			continue
		}
		if hit != "" && storeNames[key] != hit {
			return ""
		}
		hit = storeNames[key]
	}
	return hit
}

// The proposal classes the relation gate receives as evidence of why the machinery paired a candidate with
// an anchor. They name the proposer that matched, in the order FoldProposal tries them.
const (
	FoldProposalLemma         = "lemma"
	FoldProposalDerivational  = "derivational"
	FoldProposalMorphographic = "morphographic"
)

// FoldProposal returns the fold the deterministic proposers make for name and the proposal class that
// produced it, or an empty fold when none matches. The relation gate records the class as evidence of why
// the pair exists; it is not a verdict.
func FoldProposal(name string, storeNames map[string]string) (fold, source string) {
	if fold := ProposedFold(name); fold != "" && fold != name {
		return fold, FoldProposalLemma
	}
	if fold := ProposedDerivationalFold(name, storeNames); fold != "" && fold != name {
		return fold, FoldProposalDerivational
	}
	if fold := ProposedMorphologicalFold(name, storeNames); fold != "" && fold != name {
		return fold, FoldProposalMorphographic
	}
	return "", ""
}

// RelationGateCriteriaRecord renders the criteria a relation-gate row carries: the judged proposal, the
// deterministic class that produced the pair, and the matcher similarity when the anchor ranked. The
// similarity is omitted when absent rather than recorded as zero.
func RelationGateCriteriaRecord(fold, source string, similarity *float64) json.RawMessage {
	criteria := map[string]any{"proposed_fold": fold, "proposal_source": source}
	if similarity != nil {
		criteria["similarity"] = *similarity
	}
	raw, _ := json.Marshal(criteria)
	return raw
}

// AnchoredFold resolves a split component through the promoted store view. A single-base part folds onto its
// attested base through the shared storeAnchor rule. A part with more than one attested base is
// sense-ambiguous: it folds mechanically only onto its primary-sense base (the attestation table's first
// entry, which preserves WordNet sense order) and only when that base is live — a live non-primary sibling
// sense no longer attracts the fold, and the residue (primary base not live, another base live) is left to
// the phrase-context judged path (ResidualFoldAnchors). A part the attestation table does not reach still
// folds when a promoted store label is a pinned deterministic variant of it (M8 orthographic spelling,
// literal token permutation, or exact tokenization variant), resolved by variantAnchor under the same
// ambiguity-safe rule. The attestation is the point: a pertainym relator links an adjective and a noun
// that denote the same thing, so the seam folds only attested relations or pinned variant classes and
// never infers a fold from bare shape (docs/specs/tags/canonical-form.md V2/J1/M8). Shape-based proposals
// (ProposedDerivationalFold, ProposedMorphologicalFold) still reach the judged identity path's fold gate,
// which confirms them before use; split-component resolution consults this before per-document filtering,
// and births never rename through it. promotedNames maps Key(storeName) to the promoted store's name;
// liveNames is the live store key set the primary-base liveness check reads, which the caller must supply.
// provisional births are absent from promotedNames and so anchor only through the judged identity path.
func AnchoredFold(name string, promotedNames map[string]string, liveNames map[string]struct{}) string {
	bases := attestedBases(name)
	if len(bases) == 0 {
		return variantAnchor(name, promotedNames)
	}
	if len(bases) > 1 {
		if _, live := liveNames[Key(bases[0])]; !live {
			return ""
		}
	}
	if anchor := storeAnchor(bases[:1], promotedNames); anchor != "" {
		return anchor
	}
	return variantAnchor(name, promotedNames)
}

// ResidualFoldAnchors returns the live attested bases of a multi-base part whose primary-sense base is not
// live: the phrase-context fold call's candidate anchors. It returns nil when the part is not
// multi-base, when its primary base is live (the seam folds mechanically), or when no other base is live
// (the part falls to the judged identity path). liveNames is the live store key set.
func ResidualFoldAnchors(name string, liveNames map[string]struct{}) []string {
	bases := attestedBases(name)
	if len(bases) < 2 {
		return nil
	}
	if _, live := liveNames[Key(bases[0])]; live {
		return nil
	}
	var anchors []string
	for _, base := range bases[1:] {
		if _, live := liveNames[Key(base)]; live {
			anchors = append(anchors, base)
		}
	}
	return anchors
}

// PromotedKeys returns the Key set of a Key→name store view, the promoted guard the verdict store reads.
func PromotedKeys(view map[string]string) map[string]struct{} {
	set := make(map[string]struct{}, len(view))
	for key := range view {
		set[key] = struct{}{}
	}
	return set
}

// PromotedGuardKeys returns the Key set of a raw store name set, so a caller holding names rather than a
// Key→name view builds the same promoted guard through one rule.
func PromotedGuardKeys(names map[string]struct{}) map[string]struct{} {
	set := make(map[string]struct{}, len(names))
	for name := range names {
		set[Key(name)] = struct{}{}
	}
	return set
}

// attestedFoldsData is the generated adjective→noun attestation table the split seam folds
// through (docs/specs/tags/canonical-form.md §3.3 J1): the pertainym relation of WordNet's
// relational adjectives, extracted by internal/tags/gen_attested_folds.go. Each non-comment line
// is one `adjective noun` pair; the header carries the source and the WordNet 3.0 notice.
//
//go:embed attested_folds.txt
var attestedFoldsData string

// attestedFolds parses the embedded asset once into the adjective→bases index. Blank and comment lines are
// skipped; a malformed pair fails loudly rather than yielding a partial table, since the asset is generated
// at build time and a bad line means the checked-in data is corrupt.
var attestedFolds = sync.OnceValue(func() map[string][]string {
	table := make(map[string][]string)
	for line := range strings.SplitSeq(attestedFoldsData, "\n") {
		if line == "" || line[0] == '#' {
			continue
		}
		adjective, noun, ok := strings.Cut(line, " ")
		if !ok || adjective == "" || noun == "" {
			panic("tags: malformed attested fold line: " + strconv.Quote(line))
		}
		table[adjective] = append(table[adjective], noun)
	}
	return table
})

// attestedBases returns the noun bases the attestation table relates to a single-token name, nil
// when the table does not attest the name or the name is not one token. A name with multiple bases
// is sense ambiguity the caller resolves against the store.
func attestedBases(name string) []string {
	if len(strings.Fields(name)) != 1 {
		return nil
	}
	return attestedFolds()[strings.ToLower(name)]
}
