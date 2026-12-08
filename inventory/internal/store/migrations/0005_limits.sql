-- Purchase limits (slice d, d3). Each event chooses one when it is created:
-- up to max_per_order tickets a hold, or one ticket per account. Neither
-- means the hold's own cap of 10. Inventory checks the limit at the hold.
ALTER TABLE event_inventory
    ADD COLUMN max_per_order   int CHECK (max_per_order BETWEEN 1 AND 50),
    ADD COLUMN one_per_account boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT event_inventory_one_limit CHECK (NOT (one_per_account AND max_per_order IS NOT NULL));

-- A hold copies its event's one_per_account, so the index below can see it.
ALTER TABLE holds ADD COLUMN one_per_account boolean NOT NULL DEFAULT false;

-- One per account: at most one active or bought hold per buyer and event.
-- Concurrent holds by one buyer queue on this index; all but one fail.
CREATE UNIQUE INDEX holds_one_per_account ON holds (event_id, buyer_id)
    WHERE one_per_account AND status IN ('held', 'confirmed');
