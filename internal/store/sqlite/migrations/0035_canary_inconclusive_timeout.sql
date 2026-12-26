-- How long an inconclusive canary may hold its weight (ADR-0011 item 2), in
-- nanoseconds; 0 means the 10-minute default. Additive: v1.4.0 ignores it.
ALTER TABLE target_bindings ADD COLUMN canary_inconclusive_timeout INTEGER NOT NULL DEFAULT 0;
