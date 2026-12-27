-- Only new identity reviews have evidence for the exact quarantined bytes.
ALTER TABLE human_actions ADD COLUMN review_evidence TEXT;
