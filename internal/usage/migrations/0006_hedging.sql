-- Phase 15 tail latency (DESIGN §14.9, §12.2).
--
-- usage_events.hedge is 'primary' or 'hedge' for a request whose hedge
-- started (the attempt that served it), '' otherwise; hedge_delay_ms is
-- the delay after which the hedge started. hedge_overhead_cost_usd is the
-- estimated part of overhead_cost_usd: the input cost of an attempt
-- canceled because the other answered first after it reached its
-- upstream. Rows written before this migration read as not hedged.
-- cache_status gains the value 'coalesced' (a stream served from an
-- identical concurrent request's upstream stream); it is a text column,
-- so that needs no change here.
ALTER TABLE usage_events
    ADD COLUMN IF NOT EXISTS hedge                   text             NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS hedge_delay_ms          double precision NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS hedge_overhead_cost_usd numeric(38, 15)  NOT NULL DEFAULT 0;
