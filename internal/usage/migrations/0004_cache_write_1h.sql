-- Phase 12 prompt caching (DESIGN §11.4, §12.1).
--
-- usage_events.cache_write_1h_tokens counts the input tokens written to
-- Anthropic's prompt cache with the 1-hour lifetime, billed at the
-- deployment's cache_write_1h price; cache_write_tokens keeps the other
-- (5-minute) writes. The pricing snapshot gains cache_write_1h. Rows
-- written before this migration read as no 1-hour writes.
ALTER TABLE usage_events
    ADD COLUMN IF NOT EXISTS cache_write_1h_tokens bigint NOT NULL DEFAULT 0;
