-- Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
-- The 404 propagation retries a live delivery request takes before its first
-- successful poll, counted apart from consecutive_poll_failures. The two
-- series used to share that one counter, so ordinary transient failures spent
-- the propagation budget, and a reconciliation listing outage could not tell
-- how much of the run was propagation. The count resets wherever
-- consecutive_poll_failures resets, so it never exceeds it.
ALTER TABLE delivery_requests ADD COLUMN not_found_propagation_retries INTEGER NOT NULL DEFAULT 0;

-- A failure run already under way keeps the schedule the shared counter gave
-- it. Before a first success the old rule took a propagation retry only while
-- the counter stood below the three-retry budget, backed off on the counter,
-- and discounted three from a listing outage's backoff. A count of
-- min(failures, 3) reproduces each of those decisions until a success or a
-- reset clears both counters. After a first success propagation never applied,
-- so those runs keep a count of zero.
UPDATE delivery_requests SET not_found_propagation_retries = MIN(consecutive_poll_failures, 3)
WHERE COALESCE(last_successful_poll_at, '') = '';
