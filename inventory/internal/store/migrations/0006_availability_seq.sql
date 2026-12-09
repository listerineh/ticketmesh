-- Live availability (C3, TicketStudio slice f, task f2). Every transaction
-- that changes an event's seats or zones bumps this counter as its last
-- statement and publishes what it changed with the new value after commit.
-- The row lock makes commits of one event take numbers in commit order; it
-- is held only from that last statement to the commit. C2 answers the value
-- its state includes, so a client applies the changes after it.
ALTER TABLE event_inventory ADD COLUMN availability_seq bigint NOT NULL DEFAULT 0;
