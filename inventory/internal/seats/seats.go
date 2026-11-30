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

// Zone is a standing area sold by quantity (v2 layouts).
type Zone struct {
	ID         string
	PriceCents int
	Capacity   int
}

// Expand returns every seat in the map, in layout order: v1 sections, or the
// seated blocks of a v2 layout. Removed seats are skipped and the others keep
// their numbers, so a seat id never changes when the layout loses a seat.
func Expand(m events.SeatMap) []Seat {
	var out []Seat
	add := func(block string, price int, rows []events.Row) {
		for _, r := range rows {
			removed := map[int]bool{}
			for _, n := range r.Removed {
				removed[n] = true
			}
			for n := 1; n <= r.Seats; n++ {
				if removed[n] {
					continue
				}
				out = append(out, Seat{
					ID:         fmt.Sprintf("%s-%s-%d", block, r.Label, n),
					Section:    block,
					Row:        r.Label,
					Number:     n,
					PriceCents: price,
				})
			}
		}
	}
	for _, s := range m.Sections {
		add(s.ID, s.PriceCents, s.Rows)
	}
	for _, b := range m.Blocks {
		if b.Kind == "seated" {
			add(b.ID, b.PriceCents, b.Rows)
		}
	}
	return out
}

// Zones returns the standing zones of a v2 layout.
func Zones(m events.SeatMap) []Zone {
	var out []Zone
	for _, b := range m.Blocks {
		if b.Kind == "standing" {
			out = append(out, Zone{ID: b.ID, PriceCents: b.PriceCents, Capacity: b.Capacity})
		}
	}
	return out
}
