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
