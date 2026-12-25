-- Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
-- PMCID joins the identifier kinds a work request may carry. SQLite cannot
-- widen a CHECK in place, so the table is rebuilt with every row, raw value and
-- provenance preserved. Nothing references identifiers, so no foreign key
-- follows the rename.
CREATE TABLE identifiers_0067 (
  work_request_id TEXT NOT NULL REFERENCES work_requests(id) ON DELETE CASCADE,
  kind            TEXT NOT NULL CHECK (kind IN ('doi','pmid','pmcid','arxiv','isbn','openalex')),
  value           TEXT NOT NULL,
  raw             TEXT NOT NULL,
  provenance      TEXT NOT NULL DEFAULT 'unattested' CHECK (provenance IN ('unattested','submitted','verified','adopted')),
  PRIMARY KEY (work_request_id, kind)
);
INSERT INTO identifiers_0067 (work_request_id, kind, value, raw, provenance)
SELECT work_request_id, kind, value, raw, provenance FROM identifiers;
DROP TABLE identifiers;
ALTER TABLE identifiers_0067 RENAME TO identifiers;
CREATE INDEX identifiers_by_value ON identifiers(kind, value);
