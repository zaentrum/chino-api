package store

import (
	"context"
	"testing"
)

// 16.C26: a dedup row keeps the tracker its ticket was filed in. A row from
// before the migration is OpenProject's, as every report went there; a row
// re-pointed after a switch takes the tracker it was filed in then, and the
// numeric id of its GitLab project (migration 010), none for OpenProject's.
func Test16C26AReportsRowKeepsItsTracker(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	// The table as it was before 008: no tracker, a row filed in OpenProject.
	if _, err := s.p.Exec(ctx, `ALTER TABLE feedback_reports DROP COLUMN tracker`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.p.Exec(ctx, `DELETE FROM schema_migrations WHERE version = '008_feedback_reports_tracker.sql'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.p.Exec(ctx, `INSERT INTO feedback_reports (fingerprint, work_package_id) VALUES ('before', 7)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	row, err := s.GetFeedbackReport(ctx, "before")
	if err != nil || row == nil || row.Tracker != "openproject" || row.WorkPackageID != 7 {
		t.Fatalf("the row of before: %+v, %v; want OpenProject's #7", row, err)
	}

	if row.ProjectID != 0 {
		t.Errorf("the row of before keeps a project's id: %d", row.ProjectID)
	}
	if err := s.UpsertFeedbackReport(ctx, "before", "gitlab", 3, 42); err != nil {
		t.Fatal(err)
	}
	if n, err := s.BumpFeedbackReport(ctx, "before"); err != nil || n != 2 {
		t.Fatalf("bumped: %d, %v", n, err)
	}
	row, err = s.GetFeedbackReport(ctx, "before")
	if err != nil || row == nil || row.Tracker != "gitlab" || row.WorkPackageID != 3 || row.ProjectID != 42 || row.Count != 2 {
		t.Errorf("re-pointed: %+v, %v; want GitLab's #3 of the project 42, seen twice", row, err)
	}
	// Re-pointed at a ticket of no GitLab project: no id is kept.
	if err := s.UpsertFeedbackReport(ctx, "before", "openproject", 9, 0); err != nil {
		t.Fatal(err)
	}
	if row, err = s.GetFeedbackReport(ctx, "before"); err != nil || row == nil || row.ProjectID != 0 || row.WorkPackageID != 9 {
		t.Errorf("re-pointed at OpenProject: %+v, %v; want #9 and no project's id", row, err)
	}
}
