package plan

import (
	"math"
	"slices"
	"testing"
)

func TestPlan_FreesAndTotal(t *testing.T) {
	const caveat = "Clones, snapshots and later changes can make that less."
	nas, shelf := &Destination{Name: "nas", Need: 5 * gib}, &Destination{Name: "shelf", Need: 7 * gib}
	p := &Plan{Destinations: []*Destination{nas, shelf}, Undecided: []Candidate{{}}, Entries: []Entry{
		{DestinationName: "nas", Allocated: gib, Logical: 9 * gib, Needs: 2 * gib},
		{DestinationName: "shelf", Allocated: 4 * gib, Needs: 7 * gib},
		{DestinationName: "nas", Allocated: 2 * gib, Needs: 3 * gib}}}
	p.Undecided[0].Allocated = 100 * gib
	for d, want := range map[*Destination]string{
		nas:   "Removing the originals later would free about 3.0 GiB on the source.",
		shelf: "Removing the originals later would free about 4.0 GiB on the source.",
	} {
		if got := p.Frees(d); got != want {
			t.Errorf("%s: %q", d.Name, got)
		}
	}
	if got := p.Total(); !slices.Equal(got, []string{"Together: needs 12 GiB at the destinations, would free about 7.0 GiB on the source.", caveat}) {
		t.Errorf("total %q", got)
	}

	p.Entries[0].Allocated, nas.Need = math.MaxInt64, math.MaxInt64
	if got := p.Total(); !slices.Equal(got, []string{"Together: needs 8.0 EiB at the destinations, would free about 8.0 EiB on the source.", caveat}) {
		t.Errorf("total of huge sizes %q", got)
	}
	p.Entries = nil
	if got := p.Total(); got != nil {
		t.Errorf("total without entries %q", got)
	}
}
