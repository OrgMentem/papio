-- Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
-- The journal a requested work appeared in, as a metadata source reported it
-- while resolving the work's own DOI. Reporting data only (papio access-gaps):
-- it is not part of the work's identity, so it lives beside work_requests and
-- no identity, validation, or delivery query reads it. No URL is stored.
-- Requests made before this migration have no row until they resolve again.
CREATE TABLE work_request_venues (
  work_request_id TEXT PRIMARY KEY REFERENCES work_requests(id) ON DELETE CASCADE,
  container       TEXT NOT NULL DEFAULT '',
  issn            TEXT NOT NULL DEFAULT '',
  source          TEXT NOT NULL,
  observed_at     TEXT NOT NULL,
  CHECK (container <> '' OR issn <> '')
);
