package store

import "testing"

// setupTestStore opens an in-memory database with the project's default
// seed data (statuses, issue types) already applied by Open.
func setupTestStore(t *testing.T) (*Store, int64) {
	t.Helper()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	project, err := s.CreateProject("TST", "Test Project", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	return s, project.ID
}

func createTaskUnderNewEpic(t *testing.T, s *Store, projectID int64, summary string) int64 {
	t.Helper()
	epicType, err := s.GetIssueTypeByName("Epic")
	if err != nil {
		t.Fatalf("get epic type: %v", err)
	}
	taskType, err := s.GetIssueTypeByName("Task")
	if err != nil {
		t.Fatalf("get task type: %v", err)
	}
	epic, err := s.CreateIssue(projectID, NewIssueInput{IssueTypeID: epicType.ID, Summary: summary + " epic"})
	if err != nil {
		t.Fatalf("create epic: %v", err)
	}
	task, err := s.CreateIssue(projectID, NewIssueInput{IssueTypeID: taskType.ID, Summary: summary, ParentID: &epic.ID})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	return task.ID
}

// TestSprintReport_ManuallyRemovedIssueExcluded reproduces the reported bug:
// an issue added to a sprint and then manually moved back to the backlog
// (while the sprint is still active, well before completion) must not show
// up in that sprint's completed report — it was never part of the sprint's
// final scope. Only issues still in the sprint at completion time (finished,
// or carried over unfinished/retired by CompleteSprint) belong in the report.
func TestSprintReport_ManuallyRemovedIssueExcluded(t *testing.T) {
	s, projectID := setupTestStore(t)

	sprint, err := s.CreateSprint(projectID, "Sprint 1", "", "2026-01-01", "2026-01-14", false)
	if err != nil {
		t.Fatalf("create sprint: %v", err)
	}
	if err := s.StartSprint(sprint.ID); err != nil {
		t.Fatalf("start sprint: %v", err)
	}

	stayingID := createTaskUnderNewEpic(t, s, projectID, "staying issue")
	movedID := createTaskUnderNewEpic(t, s, projectID, "moved issue")

	if err := s.MoveIssue(stayingID, MoveIssueInput{SprintID: &sprint.ID}); err != nil {
		t.Fatalf("add staying issue to sprint: %v", err)
	}
	if err := s.MoveIssue(movedID, MoveIssueInput{SprintID: &sprint.ID}); err != nil {
		t.Fatalf("add moved issue to sprint: %v", err)
	}

	// User changes their mind mid-sprint and moves it back to the backlog.
	if err := s.MoveIssue(movedID, MoveIssueInput{ClearSprint: true}); err != nil {
		t.Fatalf("move issue back to backlog: %v", err)
	}

	doneStatus, err := s.GetStatusByName("Done")
	if err != nil {
		t.Fatalf("get done status: %v", err)
	}
	if err := s.MoveIssue(stayingID, MoveIssueInput{StatusID: &doneStatus.ID}); err != nil {
		t.Fatalf("finish staying issue: %v", err)
	}

	if err := s.CompleteSprint(sprint.ID); err != nil {
		t.Fatalf("complete sprint: %v", err)
	}

	rows, err := s.SprintReport(sprint.ID)
	if err != nil {
		t.Fatalf("sprint report: %v", err)
	}

	if len(rows) != 1 {
		t.Fatalf("expected 1 row in report (only the staying issue), got %d: %+v", len(rows), rows)
	}
	if rows[0].Issue.ID != stayingID {
		t.Fatalf("expected report to contain the staying issue (id %d), got issue id %d", stayingID, rows[0].Issue.ID)
	}
	if !rows[0].Completed {
		t.Fatalf("expected staying issue to be marked completed")
	}
}

// TestSprintReport_CarriedOverUnfinishedIssueIncluded confirms the existing,
// desired behavior stays intact: an issue still in the sprint when it
// completes, but unfinished, is carried over to the backlog by CompleteSprint
// and must still appear in the report as incomplete.
func TestSprintReport_CarriedOverUnfinishedIssueIncluded(t *testing.T) {
	s, projectID := setupTestStore(t)

	sprint, err := s.CreateSprint(projectID, "Sprint 1", "", "2026-01-01", "2026-01-14", false)
	if err != nil {
		t.Fatalf("create sprint: %v", err)
	}
	if err := s.StartSprint(sprint.ID); err != nil {
		t.Fatalf("start sprint: %v", err)
	}

	unfinishedID := createTaskUnderNewEpic(t, s, projectID, "unfinished issue")
	if err := s.MoveIssue(unfinishedID, MoveIssueInput{SprintID: &sprint.ID}); err != nil {
		t.Fatalf("add issue to sprint: %v", err)
	}

	if err := s.CompleteSprint(sprint.ID); err != nil {
		t.Fatalf("complete sprint: %v", err)
	}

	rows, err := s.SprintReport(sprint.ID)
	if err != nil {
		t.Fatalf("sprint report: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row in report, got %d: %+v", len(rows), rows)
	}
	if rows[0].Completed {
		t.Fatalf("expected carried-over issue to be marked incomplete")
	}
}
