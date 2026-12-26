-- Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
-- A forgotten job keeps its row as a tombstone: the id, its request id and its
-- timestamps, without the work it named.
ALTER TABLE jobs ADD COLUMN forgotten_at TEXT;
CREATE INDEX jobs_forgotten ON jobs(forgotten_at) WHERE forgotten_at IS NOT NULL;
