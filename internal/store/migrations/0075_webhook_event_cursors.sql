-- Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

-- A subscription starts at the current tail. Its cursor advances in the
-- transaction that queues webhook legs, never in response to an HTTP result.
CREATE TABLE webhook_event_cursors (
  kind TEXT PRIMARY KEY,
  endpoint_hash BLOB NOT NULL,
  after_seq INTEGER NOT NULL
);
CREATE INDEX notification_intents_webhook_due
  ON notification_intents(available_at, id) WHERE webhook_state = 'pending';

-- One acknowledgement per campaign batch, one completion per campaign.
-- The manifest and the activity log cannot commit together. The daemon
-- reconciles acknowledgements from the manifest after a restart.
CREATE UNIQUE INDEX events_campaign_milestones
  ON events(json_extract(detail_json, '$.campaign_id'), kind,
            coalesce(json_extract(detail_json, '$.batch_id'), ''))
  WHERE kind IN ('campaign.chunk_submitted', 'campaign.completed');
