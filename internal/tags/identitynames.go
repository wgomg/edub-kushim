package tags

import (
	"slices"
	"strconv"
	"strings"

	"github.com/aaaton/golem/v4"
	"github.com/aaaton/golem/v4/dicts/en"
	"github.com/blevesearch/snowballstem"
	"github.com/blevesearch/snowballstem/english"
	"github.com/wgomg/edub-kushim/internal/textnorm"
	"github.com/wgomg/edub-kushim/internal/types"
)

var ordinalWordDigits = map[string]string{
	"first": "1st", "second": "2nd", "third": "3rd", "fourth": "4th",
	"fifth": "5th", "sixth": "6th", "seventh": "7th", "eighth": "8th",
	"ninth": "9th", "tenth": "10th", "eleventh": "11th", "twelfth": "12th",
	"thirteenth": "13th", "fourteenth": "14th", "fifteenth": "15th",
	"sixteenth": "16th", "seventeenth": "17th", "eighteenth": "18th",
	"nineteenth": "19th", "twentieth": "20th", "thirtieth": "30th",
	"fortieth": "40th", "fiftieth": "50th", "sixtieth": "60th",
	"seventieth": "70th", "eightieth": "80th", "ninetieth": "90th",
	"hundredth": "100th",
}

var lemmatizer = newEnglishLemmatizer()

func newEnglishLemmatizer() *golem.Lemmatizer {
	l, err := golem.New(en.New())
	if err != nil {
		return nil
	}
	return l
}

// HouseForm applies the house form to a name (docs/specs/tags/canonical-form.md §3.2 M1): ordinal
// words become digits and Roman numerals become digits. Style rewrites are written directly, never
// proposed.
func HouseForm(name string) string {
	tokens := strings.Fields(name)
	changed := false
	for i, token := range tokens {
		converted := houseFormToken(token)
		if converted != token {
			tokens[i] = converted
			changed = true
		}
	}
	if !changed {
		return name
	}
	return strings.Join(tokens, " ")
}

func houseFormToken(token string) string {
	if digit, ok := ordinalWordDigits[token]; ok {
		return digit
	}
	if isEnglishWord(token) {
		return token
	}
	if n, ok := parseRoman(token); ok {
		return strconv.Itoa(n)
	}
	return token
}

var romanDigits = map[byte]int{
	'i': 1, 'v': 5, 'x': 10, 'l': 50, 'c': 100, 'd': 500, 'm': 1000,
}

var romanRenders = []struct {
	value int
	text  string
}{
	{1000, "m"}, {900, "cm"}, {500, "d"}, {400, "cd"},
	{100, "c"}, {90, "xc"}, {50, "l"}, {40, "xl"},
	{10, "x"}, {9, "ix"}, {5, "v"}, {4, "iv"}, {1, "i"},
}

func parseRoman(s string) (int, bool) {
	if len(s) < 2 {
		return 0, false
	}
	total := 0
	prev := 0
	for i := len(s) - 1; i >= 0; i-- {
		value, ok := romanDigits[s[i]]
		if !ok {
			return 0, false
		}
		if value < prev {
			total -= value
		} else {
			total += value
			prev = value
		}
	}
	if total < 1 || total > 3999 {
		return 0, false
	}
	if renderRoman(total) != s {
		return 0, false
	}
	return total, true
}

func renderRoman(n int) string {
	var sb strings.Builder
	for _, r := range romanRenders {
		for n >= r.value {
			sb.WriteString(r.text)
			n -= r.value
		}
	}
	return sb.String()
}

// Key is the house-form key equality (docs/specs/tags/canonical-form.md §3.2 M3): style variants
// collapse onto one key without judging.
func Key(name string) string {
	return HouseForm(name)
}

// StoredName returns the name the store persists for a raw candidate: the house form over the normalized
// name. It is the single recipe for the store's name namespace, so the identity plan, the tag table,
// and the composition journal key a name identically.
func StoredName(raw string) string {
	return HouseForm(textnorm.NormalizeTag(raw))
}

// VariantClass reports the deterministic variant class relating two store-normalized names: "orthographic"
// when the pinned spelling table maps both to one form while the originals differ, "inverted" when they
// hold the same token multiset in a different order, and "tokenization" when their ordered tokens concatenate
// to the same string (afro american beside afroamerican); an empty result means no class holds. Normalization
// turns hyphens into spaces before any write boundary, so the tokenization class compares concatenation only,
// and a near-concatenation that differs by a letter (blackamerica beside black american) stays judged. It
// never consults the store, and callers pass names already normalized at their write boundaries. Plurals,
// mixed-language spellings, and morphological or function-word inversions (history of anarchism beside
// anarchist history) stay judged, as does any pair the transform table does not reach (D23).
func VariantClass(a, b string) string {
	if a == b {
		return ""
	}
	at, bt := strings.Fields(a), strings.Fields(b)
	if sameTokenMultiset(at, bt) {
		return "inverted"
	}
	if orthographicForm(a) == orthographicForm(b) {
		return "orthographic"
	}
	if sameConcatenation(a, b) {
		return "tokenization"
	}
	return ""
}

// orthographicSuffixes is the pinned spelling-variant table VariantClass applies per token, each pair
// mapping a non-canonical token onto its canonical form; a token the table does not reach stays unchanged.
// The -our/-or pair (labour→labor, colour→color, neighbour→neighbor) is store-anchored at the seam, so a
// collision the table could mispair (four/for, tour/tor) folds only when the anchor form is a promoted
// store value.
var orthographicSuffixes = []struct{ suffix, canonical string }{
	{"isation", "ization"},
	{"yse", "yze"},
	{"ogue", "og"},
	{"our", "or"},
}

func orthographicForm(name string) string {
	tokens := strings.Fields(name)
	for i, token := range tokens {
		for _, t := range orthographicSuffixes {
			if before, ok := strings.CutSuffix(token, t.suffix); ok {
				tokens[i] = before + t.canonical
				break
			}
		}
	}
	return strings.Join(tokens, " ")
}

func sameTokenMultiset(a, b []string) bool {
	as := slices.Clone(a)
	bs := slices.Clone(b)
	slices.Sort(as)
	slices.Sort(bs)
	return slices.Equal(as, bs)
}

// sameConcatenation reports whether two names' space-stripped byte streams match exactly: the tokenization
// class, where removing the spaces leaves an identical sequence. Names arrive normalized, so a space is the
// only separator the comparison skips, and it never allocates. Callers use it both as the class predicate
// and as the cheap cross-arity prune before VariantClass.
func sameConcatenation(a, b string) bool {
	i, j := 0, 0
	for {
		for i < len(a) && a[i] == ' ' {
			i++
		}
		for j < len(b) && b[j] == ' ' {
			j++
		}
		if i == len(a) || j == len(b) {
			return i == len(a) && j == len(b)
		}
		if a[i] != b[j] {
			return false
		}
		i++
		j++
	}
}

// VariantKey returns a normalized name's three pinned variant signatures: its orthographic canonical
// form, its sorted token multiset, and its token concatenation. Two distinct names are a pinned variant
// pair (VariantClass != "") exactly when they share one of these keys, so a caller comparing one name against
// a large name set can index the set's keys once and probe in O(1) instead of running the per-pair transforms
// for every comparison.
func VariantKey(name string) (orthographic, multiset, concatenation string) {
	tokens := strings.Fields(name)
	concatenation = strings.Join(tokens, "")
	slices.Sort(tokens)
	return orthographicForm(name), strings.Join(tokens, "\x00"), concatenation
}

// Signature is a name's lemma and stem signatures (docs/specs/tags/canonical-form.md §3.2 M2). They
// are evidence only; the stemmer's output is never written to the store.
type Signature struct {
	Lemmas string
	Stems  string
}

// ComputeSignature computes a name's lemma and stem signatures.
func ComputeSignature(name string) Signature {
	tokens := strings.Fields(name)
	lemmas := make([]string, len(tokens))
	stems := make([]string, len(tokens))
	for i, token := range tokens {
		lemmas[i] = lemmaOf(token)
		stems[i] = stemOf(token)
	}
	return Signature{
		Lemmas: strings.Join(lemmas, " "),
		Stems:  strings.Join(stems, " "),
	}
}

// ShapeRelatedTo reports whether the two signatures agree on lemmas or
// on stems.
func (s Signature) ShapeRelatedTo(other Signature) bool {
	return s.Lemmas == other.Lemmas || s.Stems == other.Stems
}

// NameIndex caches the keys and shape signatures of a set of names so
// shape comparisons do not recompute them.
type NameIndex struct {
	keys  map[string]string
	shape map[string]Signature
}

// NewNameIndex indexes the given names.
func NewNameIndex(names []string) *NameIndex {
	ix := &NameIndex{
		keys:  make(map[string]string, len(names)),
		shape: make(map[string]Signature, len(names)),
	}
	for _, name := range names {
		ix.ensure(name)
	}
	return ix
}

func (ix *NameIndex) ensure(name string) {
	if _, ok := ix.shape[name]; ok {
		return
	}
	ix.keys[name] = Key(name)
	ix.shape[name] = ComputeSignature(name)
}

// ShapeRelated reports whether two names are shape related: their keys
// differ (key equality is handled earlier) but their lemmas or stems
// agree. Empty and equal names are never related.
func (ix *NameIndex) ShapeRelated(a, b string) bool {
	if a == "" || b == "" || a == b {
		return false
	}
	ix.ensure(a)
	ix.ensure(b)
	if ix.keys[a] == ix.keys[b] {
		return false
	}
	return ix.shape[a].ShapeRelatedTo(ix.shape[b])
}

// distinctNames normalizes each name with normalize and returns the distinct non-empty results in
// first-seen order, the shared input boundary of the name lookups: textnorm.NormalizeTag for the alias and
// held-name reads, StoredName for the reads keyed by the store's namespace (the composition journal). An
// empty or all-empty input yields an empty slice.
func distinctNames(names []string, normalize func(string) string) []string {
	distinct := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		n := normalize(name)
		if n == "" {
			continue
		}
		if _, ok := seen[n]; ok {
			continue
		}
		seen[n] = struct{}{}
		distinct = append(distinct, n)
	}
	return distinct
}

// variantAnchor resolves a name onto a promoted store label related by a pinned deterministic variant
// class (M8), or "" when none is or when two distinct labels are in reach — ambiguity is not a fold.
// Unlike the attested legs it takes the name's pinned variant classes rather than a lexical relation,
// so an orthographic spelling pair (labour/labor), a literal token permutation, or an exact tokenization
// variant (afroamerican beside afro american, across token counts) folds store-anchored.
func variantAnchor(name string, promotedNames map[string]string) string {
	want := tokenCount(name)
	hit := ""
	for _, storeName := range promotedNames {
		if storeName == name {
			continue
		}
		// same-arity labels can match the orthographic and permutation classes; only a concatenation match
		// can reach across token counts, so this prune skips exactly the labels no class can pair
		if tokenCount(storeName) != want && !sameConcatenation(name, storeName) {
			continue
		}
		if VariantClass(name, storeName) == "" {
			continue
		}
		if hit != "" && storeName != hit {
			return ""
		}
		hit = storeName
	}
	return hit
}

// tokenCount counts whitespace-separated tokens without allocating, so the variant scan skips store labels
// of a different arity cheaply before running the variant transforms.
func tokenCount(s string) int {
	if s == "" {
		return 0
	}
	n := 1
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			n++
		}
	}
	return n
}

// PreferCanonical picks the canonical label of a mechanically resolved same-intent pair the judged direction
// did not separate (docs/specs/tags/canonical-form.md §3.3 M8): an exact tokenization variant resolves onto
// its spaced form (the label with more tokens), any other pinned deterministic variant class resolves
// through M4, then the English/house form wins over a non-English one, and only a pair the language step
// cannot separate falls to the deterministic tie-break (M4). It is the deterministic alias resolution step
// the alias machinery reads; a judged same_concept pair without a separating canonical direction never
// reaches it. Arrival order and usage never decide.
func PreferCanonical(a, b string) string {
	if a == b {
		return a
	}
	if class := VariantClass(a, b); class != "" {
		if class != "tokenization" {
			return TieBreak(a, b)
		}
		at, bt := tokenCount(a), tokenCount(b)
		if at != bt {
			if at > bt {
				return a
			}
			return b
		}
		return TieBreak(a, b)
	}
	aEnglish, bEnglish := isEnglishName(a), isEnglishName(b)
	if aEnglish != bEnglish {
		if aEnglish {
			return a
		}
		return b
	}
	return TieBreak(a, b)
}

// CanonicalLoser resolves a same-intent pair's canonical label (winner) and its alias (loser) under J4: a
// judged canonical direction names the winner directly, and a tie or empty direction — every deterministic
// resolution carries none by design — falls to PreferCanonical. Judged callers pass only a direction that
// separated the pair (types.CanonicalSeparates), so a tie never picks a winner lexicographically; every
// alias-application site reads this one rule, so a change to J4 is made once.
func CanonicalLoser(canonical, query, target string) (winner, loser string) {
	switch canonical {
	case types.TagDirectionTarget:
		return target, query
	case types.TagDirectionQuery:
		return query, target
	}
	if PreferCanonical(query, target) == query {
		return query, target
	}
	return target, query
}

// tokenEnglish reports whether one token is English for the language signal: a numeric ordinal is
// language-neutral and counts, a non-ASCII token is never English, and any other token is English when the
// dictionary knows it. Both the direction step and the D27 guard read this one predicate, so they cannot
// disagree about a token.
func tokenEnglish(tok string) bool {
	if isNumericToken(tok) {
		return true
	}
	if hasNonASCII(tok) {
		return false
	}
	return isEnglishWord(tok)
}

// isEnglishName reports whether every token of a name is English per tokenEnglish; an empty name is not
// English. It is the language signal the birth-time direction step reads.
func isEnglishName(name string) bool {
	fields := strings.Fields(name)
	if len(fields) == 0 {
		return false
	}
	for _, tok := range fields {
		if !tokenEnglish(tok) {
			return false
		}
	}
	return true
}

// DetectNonEnglish reports whether a name has any token that is not English per tokenEnglish; it is the
// complement of isEnglishName over non-empty names. It is a candidate signal, not a verdict — the judged
// translation pass confirms it and returns English jargon unchanged.
func DetectNonEnglish(name string) bool {
	fields := strings.Fields(name)
	if len(fields) == 0 {
		return false
	}
	for _, tok := range fields {
		if !tokenEnglish(tok) {
			return true
		}
	}
	return false
}

func hasNonASCII(tok string) bool {
	for _, r := range tok {
		if r > 127 {
			return true
		}
	}
	return false
}

// splitNumericToken splits a leading digit run from its trailing suffix, the one place the numeric-token
// shape is parsed.
func splitNumericToken(tok string) (digits int, suffix string) {
	for digits < len(tok) && tok[digits] >= '0' && tok[digits] <= '9' {
		digits++
	}
	return digits, tok[digits:]
}

// isNumericToken reports whether a token is a run of digits optionally carrying an English ordinal
// suffix (19th, 3rd), which the English-word check must not treat as foreign.
func isNumericToken(tok string) bool {
	digits, suffix := splitNumericToken(tok)
	if digits == 0 {
		return false
	}
	return suffix == "" || isOrdinalSuffix(suffix)
}

// isOrdinalSuffix reports whether a digit run's trailing letters are an English ordinal suffix, the one
// place the suffix set lives.
func isOrdinalSuffix(suffix string) bool {
	switch suffix {
	case "st", "nd", "rd", "th":
		return true
	}
	return false
}

// AllPartsPromoted reports whether every part names a promoted store label: the established-value proxy
// the composition decision's reconstructibility signal reads. Promotion implies a live extension, so a
// promoted label is already past the recurrence floor, while a provisional part below it is not treated
// as a store intersection. promotedNames maps Key(storeName) to the promoted store's name; an empty
// part list reports true.
func AllPartsPromoted(parts []string, promotedNames map[string]string) bool {
	for _, part := range parts {
		if _, ok := promotedNames[Key(part)]; !ok {
			return false
		}
	}
	return true
}

// boundedEditDistance returns the Levenshtein distance between a and b,
// capped at morphographicMaxDistance: any larger distance reads as the
// bound plus one, which no caller can mistake for a hit. The length and
// row bounds prune most store candidates before the matrix fills.
func boundedEditDistance(a, b string) int {
	if len(a) < len(b) {
		a, b = b, a
	}
	if len(a)-len(b) > morphographicMaxDistance {
		return morphographicMaxDistance + 1
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		best := cur[0]
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if cur[j] < best {
				best = cur[j]
			}
		}
		if best > morphographicMaxDistance {
			return morphographicMaxDistance + 1
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

func isLowerASCII(token string) bool {
	for i := 0; i < len(token); i++ {
		if token[i] < 'a' || token[i] > 'z' {
			return false
		}
	}
	return true
}

// TieBreak is the deterministic tie-break for labels the direction criteria do not separate
// (docs/specs/tags/canonical-form.md §3.2 M4): the lexicographically smaller name wins.
func TieBreak(a, b string) string {
	if a <= b {
		return a
	}
	return b
}

func lemmaOf(token string) string {
	if lemmatizer == nil {
		return token
	}
	return lemmatizer.Lemma(token)
}

func isEnglishWord(token string) bool {
	if lemmatizer == nil {
		return false
	}
	return lemmatizer.InDict(token)
}

func stemOf(token string) string {
	env := snowballstem.NewEnv(token)
	english.Stem(env)
	return env.Current()
}
