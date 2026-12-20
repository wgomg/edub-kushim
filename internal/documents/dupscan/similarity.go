package dupscan

import (
	"cmp"
	"slices"
	"unicode"
	"unicode/utf8"
)

const (
	// shingleSize is the word-token count of a shingle: five words keep accidental collisions rare while
	// surviving local edits, so copies with OCR noise or light revisions still overlap.
	shingleSize = 5
	// minhashRows is the one-permutation signature sample count over the hashed shingle space.
	minhashRows = 128
	// minhashBits is log2(minhashRows): the number of high signature bits that pick a bucket.
	minhashBits = 7
	// minhashShift is the number of high bits that pick a bucket; the remaining low bits are the value.
	minhashShift = 64 - minhashBits
	// minhashValueMask keeps the high-value bits that form each bucket's signature value.
	minhashValueMask = (uint64(1) << minhashShift) - 1
	// lshBands and lshBandSize partition the signature: two signatures sharing one band are candidates.
	lshBands    = 32
	lshBandSize = 4
	// rollingBase is the odd multiplier of the polynomial rolling shingle hash.
	rollingBase = uint64(0x9e3779b185ebca87)
	// fnvOffset64 and fnvPrime64 are the FNV-1a properties of the per-token hash.
	fnvOffset64 = uint64(14695981039346656037)
	fnvPrime64  = uint64(1099511628211)
)

func mix64(x uint64) uint64 {
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	x *= 0xc4ceb9fe1a85ec53
	x ^= x >> 33
	return x
}

func isASCIIAlnum(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

// forEachTokenHash calls fn with the FNV-1a hash of each token of text: maximal runs of lowercase Unicode
// letters and digits. ASCII input takes the byte fast path; other runes are lowercased and folded as their
// UTF-8 bytes, so non-Latin scripts tokenize the same way Latin text does.
func forEachTokenHash(text string, fn func(uint64)) {
	var tok uint64
	active := false
	flush := func() {
		fn(tok)
		active = false
	}
	for i := 0; i < len(text); {
		b := text[i]
		if b < 0x80 {
			if isASCIIAlnum(b) {
				if b >= 'A' && b <= 'Z' {
					b += 'a' - 'A'
				}
				if !active {
					tok = fnvOffset64
					active = true
				}
				tok ^= uint64(b)
				tok *= fnvPrime64
				i++
				continue
			}
			if active {
				flush()
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		i += size
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			r = unicode.ToLower(r)
			if !active {
				tok = fnvOffset64
				active = true
			}
			var scratch [utf8.UTFMax]byte
			for _, c := range utf8.AppendRune(scratch[:0], r) {
				tok ^= uint64(c)
				tok *= fnvPrime64
			}
			continue
		}
		if active {
			flush()
		}
	}
	if active {
		flush()
	}
}

// rollingShingles hashes every run of shingleSize token hashes with a polynomial rolling hash, so a text
// is summarized in one pass without materializing its token slice; emit receives each complete shingle's
// unmixed rolling hash.
type rollingShingles struct {
	ring    [shingleSize]uint64
	n       int
	h       uint64
	basePow uint64
}

func newRollingShingles() *rollingShingles {
	r := &rollingShingles{}
	pow := uint64(1)
	for range shingleSize - 1 {
		pow *= rollingBase
	}
	r.basePow = pow
	return r
}

// add folds the next token hash into the rolling window and calls emit once per complete shingle.
func (r *rollingShingles) add(tok uint64, emit func(uint64)) {
	if r.n >= shingleSize {
		old := r.ring[r.n%shingleSize]
		r.h = (r.h-old*r.basePow)*rollingBase + tok
		r.ring[r.n%shingleSize] = tok
		r.n++
		emit(r.h)
		return
	}
	r.h = r.h*rollingBase + tok
	r.ring[r.n%shingleSize] = tok
	r.n++
	if r.n == shingleSize {
		emit(r.h)
	}
}

// exactShingleSet returns the sorted unique mixed hashes of every shingle of text: the exact set the
// verification scores against, independent of the MinHash banding that proposed the pair.
func exactShingleSet(text string) []uint64 {
	roller := newRollingShingles()
	var out []uint64
	emit := func(h uint64) {
		out = append(out, mix64(h))
	}
	forEachTokenHash(text, func(tok uint64) {
		roller.add(tok, emit)
	})
	if len(out) == 0 {
		return out
	}
	slices.Sort(out)
	w := 1
	for i := 1; i < len(out); i++ {
		if out[i] != out[w-1] {
			out[w] = out[i]
			w++
		}
	}
	return out[:w]
}

// bandKeys builds the document's one-permutation MinHash signature over its shingles and reduces it to the
// lshBands band hashes candidate generation compares. Empty signature buckets are filled by rotating the
// next occupied bucket's value, and a document with no shingles at all seeds its signature from its own
// hash, so two empty documents cannot collide through empty buckets.
func bandKeys(text string, docSeed uint64) [lshBands]uint64 {
	var sig [minhashRows]uint64
	for i := range sig {
		sig[i] = ^uint64(0)
	}
	occupancy := 0
	roller := newRollingShingles()
	emit := func(h uint64) {
		sh := mix64(h)
		bucket := int(sh >> minhashShift)
		v := sh & minhashValueMask
		if v < sig[bucket] {
			if sig[bucket] == ^uint64(0) {
				occupancy++
			}
			sig[bucket] = v
		}
	}
	forEachTokenHash(text, func(tok uint64) {
		roller.add(tok, emit)
	})
	if occupancy < minhashRows {
		raw := sig
		for b := range sig {
			if raw[b] != ^uint64(0) {
				continue
			}
			if occupancy == 0 {
				sig[b] = mix64(docSeed^uint64(b)) & minhashValueMask
				continue
			}
			for offset := 1; offset < minhashRows; offset++ {
				src := raw[(b+offset)%minhashRows]
				if src != ^uint64(0) {
					sig[b] = src
					break
				}
			}
		}
	}
	var bands [lshBands]uint64
	for b := range bands {
		bands[b] = bandHash(&sig, b)
	}
	return bands
}

// bandHash folds one band of the signature into a single hash; identical signatures share the band hash.
func bandHash(sig *[minhashRows]uint64, band int) uint64 {
	h := fnvOffset64
	base := band * lshBandSize
	for r := range lshBandSize {
		h = mix64(h ^ mix64(sig[base+r]+uint64(r)*0x9e3779b97f4a7c15))
	}
	return h
}

// sortedIntersectionCount counts the elements two sorted unique slices share with one two-pointer walk.
func sortedIntersectionCount[T cmp.Ordered](a, b []T) int {
	inter, i, j := 0, 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			inter++
			i++
			j++
		case a[i] < b[j]:
			i++
		default:
			j++
		}
	}
	return inter
}

// jaccardSorted returns the exact Jaccard and containment of two sorted shingle sets; containment divides
// the intersection by the smaller set's size, so a fully embedded copy still reads as similar.
func jaccardSorted(a, b []uint64) (jaccard, containment float64) {
	inter := sortedIntersectionCount(a, b)
	union := len(a) + len(b) - inter
	if union > 0 {
		jaccard = float64(inter) / float64(union)
	}
	smaller := min(len(b), len(a))
	if smaller > 0 {
		containment = float64(inter) / float64(smaller)
	}
	return jaccard, containment
}

// titleTokenSet returns the sorted unique token hashes of a title, the set the title Jaccard signal
// scores.
func titleTokenSet(title string) []uint64 {
	var out []uint64
	forEachTokenHash(title, func(tok uint64) {
		out = append(out, tok)
	})
	slices.Sort(out)
	w := 0
	for _, v := range out {
		if w == 0 || v != out[w-1] {
			out[w] = v
			w++
		}
	}
	return out[:w]
}

// setJaccard returns the Jaccard similarity of two sorted unique token sets, or zero when either is
// empty.
func setJaccard(a, b []uint64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := sortedIntersectionCount(a, b)
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// authorJaccard returns the Jaccard similarity of two sorted author-name lists and whether both documents
// carry author data at all: missing author data is unavailable rather than dissimilar.
func authorJaccard(a, b []string) (float64, bool) {
	if len(a) == 0 || len(b) == 0 {
		return 0, false
	}
	inter := sortedIntersectionCount(a, b)
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0, true
	}
	return float64(inter) / float64(union), true
}

// stringHash64 seeds a document's signature from its identifier: documents with no shingles get a distinct
// random-looking signature instead of a shared empty one.
func stringHash64(s string) uint64 {
	h := fnvOffset64
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	return mix64(h)
}
