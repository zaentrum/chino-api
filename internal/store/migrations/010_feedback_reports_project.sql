-- feedback_reports.project_id: for a ticket filed in a GitLab project, the
-- project's numeric id, as GitLab answered the new issue. The tracker's
-- identity names the project by its path, and a project deleted and made
-- again at that path has another id and starts its issue numbers again: a
-- recurrence joins its issue only where the project at the path has the id
-- the row keeps, else it opens a new issue and the row is re-pointed. NULL
-- for OpenProject's rows, and for a GitLab row of before, which so opens a
-- new issue once.
BEGIN;

ALTER TABLE feedback_reports
  ADD COLUMN IF NOT EXISTS project_id bigint;

COMMIT;
