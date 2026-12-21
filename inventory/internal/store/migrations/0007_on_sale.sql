-- Unpublish (F6 slice b, C22). An admin can take a published event off
-- sale: catalog sends catalog.event.unpublished and inventory closes the
-- event (no new holds, its open holds released, sold seats kept). A later
-- catalog.event.published reopens the same seats. state_at is the catalog
-- time of the last publish or unpublish applied, so a message that arrives
-- after a newer one changes nothing.
ALTER TABLE event_inventory
    ADD COLUMN on_sale  boolean NOT NULL DEFAULT true,
    ADD COLUMN state_at timestamptz;
