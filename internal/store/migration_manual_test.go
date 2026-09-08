package store

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
)

// TestOpen_MigratesLegacyDatabase simulates a pre-existing database created
// before removed_by_completion existed (and before 'retired' was added to
// the sprint_issue CHECK constraint, forcing the full rebuild path in
// migrateSprintIssueCategories) to make sure upgrading a real user's data
// file doesn't lose the completed sprint history it already has.
func TestOpen_MigratesLegacyDatabase(t *testing.T) {
	path := "/tmp/legacy_test.db"
	os.Remove(path)
	t.Cleanup(func() { os.Remove(path) })

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}

	stmts := []string{
		`CREATE TABLE project (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			key_prefix TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			description TEXT,
			next_issue_number INTEGER NOT NULL DEFAULT 1,
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			updated_at TEXT NOT NULL DEFAULT (datetime('now'))
		)`,
		`CREATE TABLE issue_type (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			color TEXT NOT NULL DEFAULT '#579DFF',
			icon TEXT NOT NULL DEFAULT '✔',
			no_sprint INTEGER NOT NULL DEFAULT 0,
			is_default INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE status (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			category TEXT NOT NULL DEFAULT 'todo' CHECK (category IN ('todo','in_progress','done')),
			sort_order INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE sprint (id INTEGER PRIMARY KEY AUTOINCREMENT, project_id INTEGER NOT NULL REFERENCES project(id) ON DELETE CASCADE, name TEXT NOT NULL, goal TEXT, start_date TEXT, end_date TEXT, state TEXT NOT NULL DEFAULT 'planned')`,
		`CREATE TABLE issue (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL REFERENCES project(id) ON DELETE CASCADE,
			issue_number INTEGER NOT NULL,
			issue_type_id INTEGER NOT NULL REFERENCES issue_type(id),
			parent_id INTEGER REFERENCES issue(id) ON DELETE SET NULL,
			summary TEXT NOT NULL,
			description TEXT,
			status_id INTEGER NOT NULL REFERENCES status(id),
			priority TEXT NOT NULL DEFAULT 'medium' CHECK (priority IN ('low','medium','high','urgent')),
			story_points INTEGER,
			due_date TEXT,
			sprint_id INTEGER REFERENCES sprint(id) ON DELETE SET NULL,
			position REAL NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			updated_at TEXT NOT NULL DEFAULT (datetime('now')),
			UNIQUE (project_id, issue_number)
		)`,
		`CREATE TABLE sprint_issue (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			sprint_id INTEGER NOT NULL REFERENCES sprint(id) ON DELETE CASCADE,
			issue_id INTEGER NOT NULL REFERENCES issue(id) ON DELETE CASCADE,
			added_at TEXT NOT NULL DEFAULT (datetime('now')),
			removed_at TEXT,
			status_category_at_removal TEXT CHECK (status_category_at_removal IN ('todo','in_progress','done'))
		)`,
		`INSERT INTO project (key_prefix, name) VALUES ('LEG', 'Legacy')`,
		`INSERT INTO issue_type (name, no_sprint, is_default) VALUES ('Task', 0, 1)`,
		`INSERT INTO status (name, category) VALUES ('Done', 'done'), ('To Do', 'todo')`,
		`INSERT INTO sprint (project_id, name, state) VALUES (1, 'Old Sprint', 'completed')`,
		// A "done" issue still assigned to this sprint (CompleteSprint leaves
		// finished issues in place, so it was never closed out).
		`INSERT INTO issue (project_id, issue_number, issue_type_id, summary, status_id, sprint_id) VALUES (1, 1, 1, 'finished issue', 1, 1)`,
		`INSERT INTO sprint_issue (sprint_id, issue_id) VALUES (1, 1)`,
		// A historical row closed out in the 'todo' category — under the old
		// code this can only have come from CompleteSprint's own carryover
		// (a manual move of a still-open issue would have been indistinguishable
		// at the time, but todo/in_progress closures were, in practice, always
		// CompleteSprint's doing).
		`INSERT INTO issue (project_id, issue_number, issue_type_id, summary, status_id) VALUES (1, 2, 1, 'carried over issue', 2)`,
		`INSERT INTO sprint_issue (sprint_id, issue_id, removed_at, status_category_at_removal) VALUES (1, 2, datetime('now'), 'todo')`,
		// A historical row closed out in the 'done' category — this can only
		// have come from a manual move, since CompleteSprint never touches a
		// finished issue's membership.
		`INSERT INTO issue (project_id, issue_number, issue_type_id, summary, status_id) VALUES (1, 3, 1, 'manually removed issue', 1)`,
		`INSERT INTO sprint_issue (sprint_id, issue_id, removed_at, status_category_at_removal) VALUES (1, 3, datetime('now'), 'done')`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatalf("open store on legacy db: %v", err)
	}
	defer s.Close()

	rows, err := s.SprintReport(1)
	if err != nil {
		t.Fatalf("sprint report on migrated db: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected the finished issue and the backfilled carryover issue to survive migration, got %d rows: %+v", len(rows), rows)
	}
	got := map[int64]bool{}
	for _, r := range rows {
		got[r.Issue.ID] = true
	}
	if !got[1] {
		t.Errorf("expected still-open 'finished issue' (id 1) in the report")
	}
	if !got[2] {
		t.Errorf("expected backfilled carryover 'carried over issue' (id 2) in the report")
	}
	if got[3] {
		t.Errorf("expected 'manually removed issue' (id 3, closed out as 'done') to stay excluded — that category can only come from a manual move")
	}
	fmt.Println("migration succeeded, pre-existing history preserved")
}
