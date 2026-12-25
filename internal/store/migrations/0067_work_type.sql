-- Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
-- What the DOI's own Crossref record says the requested work is: its type
-- ('book-chapter', 'monograph', ...), the containing book's title for a part
-- of a book, and the book's ISBN. The ISBN stays out of identifiers, because
-- it names the whole book and not the requested chapter. NULL work_type means
-- the lookup has not completed; 'unknown' means Crossref has no typed record.
ALTER TABLE work_requests ADD COLUMN work_type TEXT;
ALTER TABLE work_requests ADD COLUMN book_title TEXT;
ALTER TABLE work_requests ADD COLUMN book_isbn TEXT;
