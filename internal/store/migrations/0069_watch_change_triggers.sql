-- Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
-- A row marks a Zotero backfill watch that also runs when the Zotero library
-- changes. seen_through is the newest item age a change run has looked at, so
-- a change run takes only items added after it. A change run never touches
-- watches.last_run_at: the timed cadence stays the floor. A separate table
-- keeps the strict watch IPC result shapes unchanged.
CREATE TABLE watch_change_triggers (
  watch_id INTEGER PRIMARY KEY REFERENCES watches(id) ON DELETE CASCADE,
  seen_through TEXT NOT NULL,
  last_trigger TEXT NOT NULL DEFAULT '' CHECK (last_trigger IN ('', 'change', 'cadence', 'manual')),
  last_change_run_at TEXT,
  last_change_error TEXT NOT NULL DEFAULT ''
);
