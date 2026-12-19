-- Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
-- The 404 propagation retries a live delivery request takes before its first
-- successful poll, counted apart from consecutive_poll_failures. The two
-- series used to share that one counter, so ordinary transient failures spent
-- the propagation budget, and a reconciliation listing outage could not tell
-- how much of the run was propagation. The count resets wherever
-- consecutive_poll_failures resets, so it never exceeds it.
ALTER TABLE delivery_requests ADD COLUMN not_found_propagation_retries INTEGER NOT NULL DEFAULT 0;

-- A row upgraded mid-series: its latest failure was a propagation retry, and
-- the old rule took one only while the shared counter stood below the
-- three-retry budget, so the counter bounds the retries already taken.
UPDATE delivery_requests SET not_found_propagation_retries = consecutive_poll_failures
WHERE last_poll_error_class = 'not_found_propagation_delay';
