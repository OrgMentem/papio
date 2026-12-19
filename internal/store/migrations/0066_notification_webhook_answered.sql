-- Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
-- Record whether any attempt on a webhook leg got an HTTP answer (429 or
-- 503). The receiver saw that request and may have committed it before it
-- answered, so a leg whose retry window expires after such an answer settles
-- failed, an unknown outcome, not undelivered. Only undelivered lets a
-- replay resend the event under a fresh delivery key.
ALTER TABLE notification_intents ADD COLUMN webhook_answered INTEGER NOT NULL DEFAULT 0;

-- Earlier routers kept no record of which attempts were answered. Their
-- audit events cannot stand in for one: the retry was committed before its
-- audit was written, so an audit can be missing, and audits do not name the
-- generation they belong to. Every leg that ever failed is therefore taken
-- as answered: a deferred leg settles failed when its window expires.
UPDATE notification_intents SET webhook_answered = 1
WHERE COALESCE(webhook_first_failed_at, '') <> '';

-- An expired leg those routers stored, failed or undelivered, may have been
-- answered too, so its outcome is unknown: it settles failed and no replay
-- resends it under a fresh key.
UPDATE notification_intents SET webhook_state = 'failed'
WHERE webhook_state = 'undelivered';
