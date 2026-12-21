-- C20 lists every business, the newest first, a page at a time over
-- (created_at, id): this index answers each page without a sort.
CREATE INDEX businesses_newest ON businesses (created_at DESC, id DESC);
