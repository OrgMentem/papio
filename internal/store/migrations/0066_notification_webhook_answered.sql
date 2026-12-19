-- Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
-- Record whether any attempt on a webhook leg got an HTTP answer (429 or
-- 503). The receiver saw that request and may have committed it before it
-- answered, so a leg whose retry window expires after such an answer settles
-- failed, an unknown outcome, not undelivered. Only undelivered lets a
-- replay resend the event under a fresh delivery key.
ALTER TABLE notification_intents ADD COLUMN webhook_answered INTEGER NOT NULL DEFAULT 0;

-- Rows from earlier routers have no such mark. Their only record of each
-- attempt is the notify.webhook_failed audit event, which names the row by
-- its category, event kind, aggregate key, and phase (generations of one
-- event share these) and the attempt by its cause. An attempt that never
-- sent the request has a cause naming a DNS, TLS certificate, or connection
-- failure. A row that ever failed (webhook_first_failed_at is set) proves it
-- was never answered only when audits exist for it and every one of them
-- names such a cause; any other row is marked answered.
UPDATE notification_intents SET webhook_answered = 1
WHERE COALESCE(webhook_first_failed_at, '') <> ''
  AND (
    NOT EXISTS (
      SELECT 1 FROM events e
      WHERE e.kind = 'notify.webhook_failed'
        AND json_extract(e.detail_json, '$.category') = notification_intents.category
        AND json_extract(e.detail_json, '$.event_kind') = notification_intents.event_kind
        AND json_extract(e.detail_json, '$.aggregate_key') = notification_intents.aggregate_key
        AND json_extract(e.detail_json, '$.phase') = notification_intents.phase)
    OR EXISTS (
      SELECT 1 FROM events e
      WHERE e.kind = 'notify.webhook_failed'
        AND json_extract(e.detail_json, '$.category') = notification_intents.category
        AND json_extract(e.detail_json, '$.event_kind') = notification_intents.event_kind
        AND json_extract(e.detail_json, '$.aggregate_key') = notification_intents.aggregate_key
        AND json_extract(e.detail_json, '$.phase') = notification_intents.phase
        AND NOT (COALESCE(json_extract(e.detail_json, '$.cause'), '') GLOB 'DNS lookup failed*'
              OR COALESCE(json_extract(e.detail_json, '$.cause'), '') GLOB 'TLS certificate rejected*'
              OR COALESCE(json_extract(e.detail_json, '$.cause'), '') GLOB 'connection failed*')));

-- An earlier router settled every expired retry window failed, so a leg that
-- never sent its request reads as an unknown outcome and is never retried.
-- Another settled it undelivered even after a 429 or 503 answer. Settle each
-- expired leg again: undelivered when it was never answered and its expiry
-- was audited, failed otherwise.
UPDATE notification_intents
SET webhook_state = CASE
    WHEN webhook_answered = 0 AND EXISTS (
      SELECT 1 FROM events e
      WHERE e.kind = 'notify.webhook_failed'
        AND json_extract(e.detail_json, '$.category') = notification_intents.category
        AND json_extract(e.detail_json, '$.event_kind') = notification_intents.event_kind
        AND json_extract(e.detail_json, '$.aggregate_key') = notification_intents.aggregate_key
        AND json_extract(e.detail_json, '$.phase') = notification_intents.phase
        AND COALESCE(json_extract(e.detail_json, '$.cause'), '') GLOB '*; retry window expired')
    THEN 'undelivered' ELSE 'failed' END
WHERE webhook_state IN ('failed', 'undelivered')
  AND COALESCE(webhook_first_failed_at, '') <> '';
