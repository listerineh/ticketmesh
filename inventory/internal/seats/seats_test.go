package seats

import (
	"testing"

	"github.com/listerineh/ticketmesh/inventory/internal/events"
)

func TestExpand(t *testing.T) {
	got := Expand(events.SeatMap{Sections: []events.Section{
		{ID: "floor", PriceCents: 12000, Rows: []events.Row{{Label: "A", Seats: 2}, {Label: "B", Seats: 1}}},
		{ID: "balcony", PriceCents: 6000, Rows: []events.Row{{Label: "A", Seats: 1}}},
	}})
	want := []Seat{
		{"floor-A-1", "floor", "A", 1, 12000},
		{"floor-A-2", "floor", "A", 2, 12000},
		{"floor-B-1", "floor", "B", 1, 12000},
		{"balcony-A-1", "balcony", "A", 1, 6000},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d seats, want %d", len(got), len(want))
	}
	ids := map[string]bool{}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("seat %d = %+v, want %+v", i, got[i], want[i])
		}
		ids[got[i].ID] = true
	}
	if len(ids) != len(got) {
		t.Error("seat ids are not unique")
	}
}

func TestExpandV2SkipsRemovedSeatsAndKeepsNumbers(t *testing.T) {
	m := events.SeatMap{Blocks: []events.Block{
		{Kind: "seated", ID: "platea", PriceCents: 3500, Rows: []events.Row{
			{Label: "A", Seats: 4, Gaps: []int{2}, Removed: []int{1, 4}},
		}},
		{Kind: "standing", ID: "pista", PriceCents: 1500, Capacity: 120},
	}}
	got := Expand(m)
	want := []Seat{
		{"platea-A-2", "platea", "A", 2, 3500},
		{"platea-A-3", "platea", "A", 3, 3500},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	zones := Zones(m)
	if len(zones) != 1 || zones[0] != (Zone{ID: "pista", PriceCents: 1500, Capacity: 120}) {
		t.Fatalf("zones = %+v", zones)
	}
}
