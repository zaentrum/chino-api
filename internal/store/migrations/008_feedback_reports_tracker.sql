-- feedback_reports.tracker: the tracker a fingerprint's ticket was filed in
-- (16.C26), openproject or gitlab, as the Secret zaentrum-feedback's kind
-- said then. Every row of before is OpenProject's. A recurrence joins its
-- ticket only where the row is of the tracker reports go into now: a work
-- package's number is no GitLab issue's, so after a switch the same failure
-- opens a new ticket and the row is re-pointed.
BEGIN;

ALTER TABLE feedback_reports
  ADD COLUMN IF NOT EXISTS tracker text NOT NULL DEFAULT 'openproject';

COMMIT;
