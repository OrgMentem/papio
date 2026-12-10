-- Copyright 2026 OrgMentem. Licensed under MIT.
-- Route memory (dev/plans/agent-actions-v2/spec.md section 8.2). One row for
-- each job whose route order can teach papio something about an institution
-- profile and a DOI registrant prefix: the publisher-first offer, or the
-- library route that followed a publisher refusal. A row is written in the
-- same transaction as the event that chose that route. A validated main
-- artifact of the job (job_artifacts) is what makes the row evidence: the
-- newest validated row for a profile and prefix decides whether the library
-- route goes first. No URL, host or page data is stored.

CREATE TABLE route_memory_witnesses (
  job_id              TEXT PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE,
  institution_profile TEXT NOT NULL CHECK (length(institution_profile) BETWEEN 1 AND 256),
  doi_prefix          TEXT NOT NULL CHECK (length(doi_prefix) BETWEEN 4 AND 64),
  route               TEXT NOT NULL CHECK (route IN ('publisher_first','library_after_publisher_refusal')),
  updated_at          TEXT NOT NULL
);
CREATE INDEX route_memory_witnesses_by_key
  ON route_memory_witnesses(institution_profile, doi_prefix);
