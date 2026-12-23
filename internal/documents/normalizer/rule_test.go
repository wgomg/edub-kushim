package normalizer

import (
	"math"
	"testing"
)

func TestFirstPageTarget(t *testing.T) {
	tests := []struct {
		name       string
		page0      Size
		rotation   int
		userUnit   float64
		prevailing Size
		want       *Size
	}{
		{"trigger at four times both axes", Size{W: 400, H: 400}, 0, 0, Size{W: 100, H: 100}, &Size{W: 100, H: 100}},
		{"no trigger below the factor", Size{W: 399, H: 399}, 0, 0, Size{W: 100, H: 100}, nil},
		{"no trigger on one axis only", Size{W: 400, H: 100}, 0, 0, Size{W: 100, H: 100}, nil},
		{"no trigger for a smaller first page", Size{W: 50, H: 50}, 0, 0, Size{W: 100, H: 100}, nil},
		{"rotation skips the page", Size{W: 400, H: 400}, 90, 0, Size{W: 100, H: 100}, nil},
		{"negative rotation skips the page", Size{W: 400, H: 400}, -90, 0, Size{W: 100, H: 100}, nil},
		{"full turn rotation is unrotated", Size{W: 400, H: 400}, 360, 0, Size{W: 100, H: 100}, &Size{W: 100, H: 100}},
		{"non-default user unit skips the page", Size{W: 400, H: 400}, 0, 2, Size{W: 100, H: 100}, nil},
		{"user unit one is the default", Size{W: 400, H: 400}, 0, 1, Size{W: 100, H: 100}, &Size{W: 100, H: 100}},
		{"absent user unit reads as zero", Size{W: 400, H: 400}, 0, 0, Size{W: 100, H: 100}, &Size{W: 100, H: 100}},
		{"nan first page is never a target", Size{W: math.NaN(), H: 400}, 0, 0, Size{W: 100, H: 100}, nil},
		{"infinite prevailing is never a target", Size{W: 400, H: 400}, 0, 0, Size{W: math.Inf(1), H: 100}, nil},
		{"zero prevailing is never a target", Size{W: 400, H: 400}, 0, 0, Size{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := firstPageTarget(tt.page0, tt.rotation, tt.userUnit, tt.prevailing)
			switch {
			case tt.want == nil && got != nil:
				t.Fatalf("firstPageTarget(%v, rot %d, uu %v, prevailing %v) = %v, want nil", tt.page0, tt.rotation, tt.userUnit, tt.prevailing, *got)
			case tt.want != nil && got == nil:
				t.Fatalf("firstPageTarget(%v, rot %d, uu %v, prevailing %v) = nil, want %v", tt.page0, tt.rotation, tt.userUnit, tt.prevailing, *tt.want)
			case tt.want != nil && *got != *tt.want:
				t.Fatalf("firstPageTarget(%v, rot %d, uu %v, prevailing %v) = %v, want %v", tt.page0, tt.rotation, tt.userUnit, tt.prevailing, *got, *tt.want)
			}
		})
	}
}

func TestPageTally_Mode(t *testing.T) {
	tests := []struct {
		name   string
		sizes  []Size
		want   Size
		wantOK bool
	}{
		{"majority size wins", []Size{{100, 100}, {100, 100}, {200, 200}}, Size{100, 100}, true},
		{"tie goes to the earliest bucket", []Size{{200, 200}, {100, 100}, {100, 100}, {200, 200}}, Size{200, 200}, true},
		{"degenerate sizes are ignored", []Size{{}, {100, 100}}, Size{100, 100}, true},
		{"only degenerate sizes leave no mode", []Size{{}, {0, 100}, {math.Inf(1), 5}}, Size{}, false},
		{"empty tally has no mode", nil, Size{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tally := &pageTally{}
			for _, s := range tt.sizes {
				tally.add(s)
			}
			got, ok := tally.mode()
			if ok != tt.wantOK {
				t.Fatalf("mode ok = %v, want %v", ok, tt.wantOK)
			}
			if ok && got != tt.want {
				t.Fatalf("mode = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPageTally_Decisive(t *testing.T) {
	t.Run("tie with remaining pages is not decisive", func(t *testing.T) {
		tally := &pageTally{}
		tally.add(Size{100, 100})
		tally.add(Size{100, 100})
		tally.add(Size{200, 200})
		tally.add(Size{200, 200})
		if tally.decisive(1) {
			t.Fatal("a tied leader with pages remaining must not be decisive")
		}
	})

	t.Run("leader ahead of rival plus remaining is decisive", func(t *testing.T) {
		tally := &pageTally{}
		for range 3 {
			tally.add(Size{100, 100})
		}
		for range 2 {
			tally.add(Size{200, 200})
		}
		if !tally.decisive(0) {
			t.Fatal("leader(3) > rival(2) + 0 must be decisive")
		}
		if tally.decisive(1) {
			t.Fatal("leader(3) > rival(2) + 1 must not be decisive")
		}
	})

	t.Run("leader switch updates the rival", func(t *testing.T) {
		tally := &pageTally{}
		for range 3 {
			tally.add(Size{100, 100})
		}
		for range 4 {
			tally.add(Size{200, 200})
		}
		mode, ok := tally.mode()
		if !ok || mode != (Size{200, 200}) {
			t.Fatalf("mode = %v (ok %v), want 200x200 after the switch", mode, ok)
		}
		if !tally.decisive(0) {
			t.Fatal("leader(4) > rival(3) + 0 must be decisive after the switch")
		}
		if tally.decisive(1) {
			t.Fatal("leader(4) > rival(3) + 1 must not be decisive after the switch")
		}
	})
}

func TestPageTally_DecisiveStopMatchesFullScan(t *testing.T) {
	// A uniform document: the scan must stop once the leader cannot be displaced (292 > 583-292) and the
	// stopped scan must report the same mode a full scan would.
	const restPages = 583

	full := &pageTally{}
	for range restPages {
		full.add(Size{432, 648})
	}
	wantMode, wantOK := full.mode()
	if !wantOK {
		t.Fatal("full scan lost the mode")
	}

	stopped := &pageTally{}
	stoppedAt := -1
	for i := range restPages {
		stopped.add(Size{432, 648})
		if stopped.decisive(restPages - 1 - i) {
			stoppedAt = i
			break
		}
	}
	if stoppedAt < 0 {
		t.Fatal("decisive never fired on a uniform document")
	}
	if stoppedAt != 291 {
		t.Fatalf("decisive fired after page index %d, want 291 (the 292nd of %d pages)", stoppedAt, restPages)
	}
	gotMode, ok := stopped.mode()
	if !ok || gotMode != wantMode {
		t.Fatalf("stopped-scan mode %v (ok %v) != full-scan mode %v", gotMode, ok, wantMode)
	}
}
