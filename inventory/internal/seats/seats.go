// Package seats expands a seat-map layout into individual seats.
package seats

import (
	"fmt"

	"github.com/listerineh/ticketmesh/inventory/internal/events"
)

// Seat is one sellable seat. ID is stable and human-readable:
// <section>-<row>-<number>, for example "floor-A-7".
type Seat struct {
	ID         string
	Section    string
	Row        string
	Number     int
	PriceCents int
}

// Expand returns every seat in the map, in layout order.
func Expand(m events.SeatMap) []Seat {
	var out []Seat
	for _, s := range m.Sections {
		for _, r := range s.Rows {
			for n := 1; n <= r.Seats; n++ {
				out = append(out, Seat{
					ID:         fmt.Sprintf("%s-%s-%d", s.ID, r.Label, n),
					Section:    s.ID,
					Row:        r.Label,
					Number:     n,
					PriceCents: s.PriceCents,
				})
			}
		}
	}
	return out
}
