// Package normalizer rescales a PDF whose first page is grossly larger than the rest of the document
// onto the document's prevailing page size before any other consumer reads it.
package normalizer

import "math"

// Size is a page's width and height in points.
type Size struct {
	W, H float64
}

// oversizeFactor is the multiple of the prevailing page size, on both axes, above which a first page is
// treated as grossly oversized. Four sits above the 2-3x fold-out band while staying well below what a
// sane document declares; it is deliberately a constant, not configuration.
const oversizeFactor = 4.0

// firstPageTarget decides whether page 0 is grossly oversized relative to the document's prevailing page
// size and, if so, returns that prevailing size to rescale it onto; nil means no normalization applies. A
// page 0 or prevailing size that is rotated, not finite and positive, or not at least oversizeFactor times
// as large on both axes is never a target.
func firstPageTarget(page0 Size, page0Rotation int, page0UserUnit float64, prevailing Size) *Size {
	if ((page0Rotation%360)+360)%360 != 0 {
		return nil
	}
	if page0UserUnit != 0 && page0UserUnit != 1 {
		return nil
	}
	if !positiveFinite(page0) || !positiveFinite(prevailing) {
		return nil
	}

	if page0.W >= oversizeFactor*prevailing.W && page0.H >= oversizeFactor*prevailing.H {
		target := prevailing
		return &target
	}
	return nil
}

// positiveFinite reports whether a page size is usable for bucketing and comparison: dimensions that are
// strictly positive and finite, excluding zero, infinite and NaN sizes from broken or hostile page boxes.
func positiveFinite(s Size) bool {
	return s.W > 0 && s.H > 0 && !math.IsInf(s.W, 0) && !math.IsInf(s.H, 0)
}

// bucket groups pages of one size, rounded to 0.01 pt; first-seen order breaks mode ties.
type bucket struct {
	size  Size
	count int
}

// pageTally accumulates bucketed page sizes in streaming fashion so a scan can stop as soon as the modal
// size is settled. leader is one of the buckets holding the maximum count and rival is the largest count
// among the other buckets; both are maintained incrementally so decisiveness costs O(1) per page.
type pageTally struct {
	buckets map[[2]int64]*bucket
	order   []*bucket
	leader  *bucket
	rival   int
}

// add records one page size, ignoring degenerate sizes that cannot be a valid prevailing page size.
func (t *pageTally) add(s Size) {
	if !positiveFinite(s) {
		return
	}
	key := [2]int64{int64(math.Round(s.W * 100)), int64(math.Round(s.H * 100))}
	b, ok := t.buckets[key]
	if !ok {
		if t.buckets == nil {
			t.buckets = make(map[[2]int64]*bucket)
		}
		b = &bucket{size: Size{W: float64(key[0]) / 100, H: float64(key[1]) / 100}}
		t.buckets[key] = b
		t.order = append(t.order, b)
	}
	b.count++

	switch {
	case t.leader == nil:
		t.leader = b
	case b == t.leader:
	case b.count > t.leader.count:
		t.rival = t.leader.count
		t.leader = b
	case b.count > t.rival:
		t.rival = b.count
	}
}

// mode returns the prevailing (modal) page size and whether any valid page size was recorded, ties going
// to the earliest first-seen bucket.
func (t *pageTally) mode() (Size, bool) {
	var best *bucket
	for _, b := range t.order {
		if best == nil || b.count > best.count {
			best = b
		}
	}
	if best == nil {
		return Size{}, false
	}
	return best.size, true
}

// decisive reports whether the leader's count exceeds the rival's count plus the remaining unscanned pages,
// so no later page can beat or tie it and the modal size is final.
func (t *pageTally) decisive(remaining int) bool {
	return t.leader != nil && t.leader.count > t.rival+remaining
}
