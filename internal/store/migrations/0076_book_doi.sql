-- Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
-- A chapter's registered parent is evidence, never another job identifier.
ALTER TABLE work_requests ADD COLUMN book_doi TEXT;
