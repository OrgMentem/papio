-- Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
-- Zotero tags a watch puts on the papers it queues, as a JSON string array.
-- They are copied into each job's policy at submission, so editing a watch
-- changes only the papers it queues afterwards.
ALTER TABLE watches ADD COLUMN import_tags_json TEXT NOT NULL DEFAULT '[]';
