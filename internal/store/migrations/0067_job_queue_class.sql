-- Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
-- The daemon-assigned scheduling class of a job, and when the job last joined
-- the queue. The class only orders eligible jobs against each other; it is not
-- a rights, budget or policy input (ADR-0032).
--
-- Jobs that already exist take the middle class. Their origin was never
-- recorded in one place, and a guess could put a researcher's own request
-- behind bulk work.
ALTER TABLE jobs ADD COLUMN queue_class TEXT NOT NULL DEFAULT 'normal'
  CHECK (queue_class IN ('interactive', 'normal', 'background'));

-- NULL on a job from before this migration: its created_at stands in.
ALTER TABLE jobs ADD COLUMN enqueued_at TEXT;
