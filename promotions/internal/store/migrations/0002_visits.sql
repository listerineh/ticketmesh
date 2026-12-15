-- Phase 15 slice (b), C17: where a code leads, and its visits.

-- The event's slug, from catalog.event.published, so a visit can send the
-- visitor to the event's own address (/events/{slug}). NULL for an event
-- recorded before this migration whose message has left the stream; a code
-- of such an event answers 404 to a visit.
ALTER TABLE published_events
    ADD COLUMN slug text CHECK (slug IS NULL OR slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$');

-- One row per code, visitor and UTC day (slice b's decision 3). The visitor
-- is a SHA-256 of TicketStudio's random visitor id, never an IP.
CREATE TABLE referral_visits (
    code         text COLLATE "C" NOT NULL REFERENCES referrals (code),
    day          date NOT NULL,
    visitor_hash text NOT NULL CHECK (visitor_hash ~ '^[0-9a-f]{64}$'),
    PRIMARY KEY (code, day, visitor_hash)
);
