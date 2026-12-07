-- feedback_reports.tracker: which tracker a fingerprint's ticket was filed
-- in (16.C26): openproject, or for a GitLab project "gitlab:" and a SHA-256
-- of its address and project. Every row of before is OpenProject's. A
-- recurrence joins its ticket only where the row is of the tracker reports
-- go into now: a work package's number is no GitLab issue's, and one
-- project's #7 is not another's, so after a switch the same failure opens a
-- new ticket and the row is re-pointed.
BEGIN;

ALTER TABLE feedback_reports
  ADD COLUMN IF NOT EXISTS tracker text NOT NULL DEFAULT 'openproject';

COMMIT;
