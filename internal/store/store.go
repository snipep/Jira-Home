// Package store is the data-access layer: it owns the *sql.DB, the embedded
// schema, and every query the app issues. Handlers never see raw SQL.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaFS embed.FS

// Store wraps the database connection. SQLite allows only one writer at a
// time anyway, so we cap the pool at a single connection — that also avoids
// the classic gotcha where PRAGMA settings only apply to the connection that
// issued them.
type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	schema, err := schemaFS.ReadFile("schema.sql")
	if err != nil {
		return nil, fmt.Errorf("read schema: %w", err)
	}
	if _, err := db.Exec(string(schema)); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := ensureColumn(db, "sprint", "auto_complete", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		db.Close()
		return nil, fmt.Errorf("ensure auto_complete column: %w", err)
	}
	if err := migratePriorityLevels(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate priority levels: %w", err)
	}
	if err := migrateStatusCategories(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate status categories: %w", err)
	}
	if err := migrateSprintIssueCategories(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate sprint_issue categories: %w", err)
	}
	// Runs after migrateSprintIssueCategories, which rebuilds this table on
	// old databases without this column — adding it first would just have it
	// dropped again by that rebuild.
	if err := migrateRemovedByCompletion(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate removed_by_completion: %w", err)
	}

	st := &Store{db: db}
	if err := st.removeUnusedSeedType("Story"); err != nil {
		db.Close()
		return nil, fmt.Errorf("remove Story type: %w", err)
	}
	if err := st.ensureRetiredStatus(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ensure retired status: %w", err)
	}
	return st, nil
}

// Ping verifies the database is reachable.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// ensureColumn adds a column to an existing table if it's missing. schema.sql
// only ever runs CREATE TABLE IF NOT EXISTS, which no-ops against a table
// that already exists — so a new column added to the schema wouldn't
// otherwise reach a database created before it existed. This is the one
// deliberate exception to "no migration framework": additive only, no down
// path, safe to run on every startup.
func ensureColumn(db *sql.DB, table, column, ddl string) error {
	exists, err := hasColumn(db, table, column)
	if err != nil || exists {
		return err
	}
	_, err = db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + ddl)
	return err
}

func hasColumn(db *sql.DB, table, column string) (bool, error) {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// migrateRemovedByCompletion adds sprint_issue.removed_by_completion for
// databases that predate it, and backfills a best-effort value for rows
// already closed out under the old code — which recorded a departure
// (removed_at + status_category_at_removal) without distinguishing
// CompleteSprint's own carryover from a manual mid-sprint move. CompleteSprint
// only ever closes out todo/in_progress/retired-category rows — a finished
// issue is left in place (see CompleteSprint) — so a pre-existing removal in
// one of those categories backfills to "carried over" (1); a 'done' one can
// only have come from a manual move, since CompleteSprint never touches a
// finished issue's membership, so it backfills to 0. This can still
// misclassify a manual mid-sprint move of an unfinished issue as a carryover
// for data that predates this column (nothing recorded which one it was),
// but it preserves already-completed sprints' report accuracy for the far
// more common case. Every removal recorded from here on is exact — see
// MoveIssueInput.CompletionCarryOver.
func migrateRemovedByCompletion(db *sql.DB) error {
	exists, err := hasColumn(db, "sprint_issue", "removed_by_completion")
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE sprint_issue ADD COLUMN removed_by_completion INTEGER NOT NULL DEFAULT 0`); err != nil {
		return err
	}
	_, err = db.Exec(`
		UPDATE sprint_issue SET removed_by_completion = 1
		WHERE removed_at IS NOT NULL AND status_category_at_removal IN ('todo', 'in_progress', 'retired')`)
	return err
}

// migratePriorityLevels widens the issue.priority CHECK constraint from
// four levels (low/medium/high/urgent) to Jira's five (lowest/low/medium/
// high/highest), mapping old 'urgent' rows to 'highest'. Unlike a new
// column, a CHECK constraint is baked into the table's definition at
// CREATE TABLE time — schema.sql re-running CREATE TABLE IF NOT EXISTS
// can't touch it on a database that already has the old one, and SQLite
// has no ALTER TABLE for constraints. This follows SQLite's own documented
// procedure for that case: rebuild the table under a new name, copy the
// data across (translating the one changed value), drop the old one, and
// rename — a second deliberate exception to "no migration framework",
// still additive in spirit (no data is lost, only 'urgent' is renamed).
// A fresh database created from the current schema.sql already has the
// five-level constraint, so this is a no-op for it.
func migratePriorityLevels(db *sql.DB) error {
	var tableSQL string
	err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'issue'`).Scan(&tableSQL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // issue table doesn't exist yet (shouldn't happen post-schema-apply, but harmless)
	}
	if err != nil {
		return err
	}
	if strings.Contains(tableSQL, "'highest'") {
		return nil // already on the five-level constraint
	}

	if _, err := db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer db.Exec(`PRAGMA foreign_keys = ON`)

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`
		CREATE TABLE issue_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL REFERENCES project(id) ON DELETE CASCADE,
			issue_number INTEGER NOT NULL,
			issue_type_id INTEGER NOT NULL REFERENCES issue_type(id),
			parent_id INTEGER REFERENCES issue_new(id) ON DELETE SET NULL,
			summary TEXT NOT NULL,
			description TEXT,
			status_id INTEGER NOT NULL REFERENCES status(id),
			priority TEXT NOT NULL DEFAULT 'medium' CHECK (priority IN ('lowest','low','medium','high','highest')),
			story_points INTEGER,
			due_date TEXT,
			sprint_id INTEGER REFERENCES sprint(id) ON DELETE SET NULL,
			position REAL NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			updated_at TEXT NOT NULL DEFAULT (datetime('now')),
			UNIQUE (project_id, issue_number)
		)`); err != nil {
		return fmt.Errorf("create issue_new: %w", err)
	}
	if _, err := tx.Exec(`
		INSERT INTO issue_new
		SELECT id, project_id, issue_number, issue_type_id, parent_id, summary, description, status_id,
			CASE priority WHEN 'urgent' THEN 'highest' ELSE priority END,
			story_points, due_date, sprint_id, position, created_at, updated_at
		FROM issue`); err != nil {
		return fmt.Errorf("copy issue rows: %w", err)
	}
	if _, err := tx.Exec(`DROP TABLE issue`); err != nil {
		return fmt.Errorf("drop old issue table: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE issue_new RENAME TO issue`); err != nil {
		return fmt.Errorf("rename issue_new: %w", err)
	}
	// Indexes are dropped along with the table they're on; schema.sql's
	// CREATE INDEX IF NOT EXISTS already ran earlier this same startup,
	// before the table it targeted was replaced, so they need redoing here.
	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS idx_issue_project ON issue(project_id)`,
		`CREATE INDEX IF NOT EXISTS idx_issue_sprint  ON issue(sprint_id)`,
		`CREATE INDEX IF NOT EXISTS idx_issue_status  ON issue(status_id)`,
		`CREATE INDEX IF NOT EXISTS idx_issue_parent  ON issue(parent_id)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("recreate index: %w", err)
		}
	}
	return tx.Commit()
}

// migrateStatusCategories widens the status.category CHECK constraint to add
// 'retired' (Retired/Invalid tickets), following the same rebuild procedure
// as migratePriorityLevels since a CHECK can't be altered additively. No
// existing row's category changes — this only makes the new value legal for
// rows inserted afterward (ensureRetiredStatus below adds the seeded one).
func migrateStatusCategories(db *sql.DB) error {
	var tableSQL string
	err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'status'`).Scan(&tableSQL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.Contains(tableSQL, "'retired'") {
		return nil // already widened
	}

	if _, err := db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer db.Exec(`PRAGMA foreign_keys = ON`)

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`
		CREATE TABLE status_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			category TEXT NOT NULL DEFAULT 'todo' CHECK (category IN ('todo','in_progress','done','retired')),
			sort_order INTEGER NOT NULL DEFAULT 0
		)`); err != nil {
		return fmt.Errorf("create status_new: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO status_new SELECT id, name, category, sort_order FROM status`); err != nil {
		return fmt.Errorf("copy status rows: %w", err)
	}
	if _, err := tx.Exec(`DROP TABLE status`); err != nil {
		return fmt.Errorf("drop old status table: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE status_new RENAME TO status`); err != nil {
		return fmt.Errorf("rename status_new: %w", err)
	}
	return tx.Commit()
}

// migrateSprintIssueCategories widens sprint_issue.status_category_at_removal
// the same way, so a retired issue leaving a sprint (see CompleteSprint) can
// record 'retired' as its departure category.
func migrateSprintIssueCategories(db *sql.DB) error {
	var tableSQL string
	err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'sprint_issue'`).Scan(&tableSQL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if strings.Contains(tableSQL, "'retired'") {
		return nil
	}

	if _, err := db.Exec(`PRAGMA foreign_keys = OFF`); err != nil {
		return err
	}
	defer db.Exec(`PRAGMA foreign_keys = ON`)

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`
		CREATE TABLE sprint_issue_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			sprint_id INTEGER NOT NULL REFERENCES sprint(id) ON DELETE CASCADE,
			issue_id INTEGER NOT NULL REFERENCES issue(id) ON DELETE CASCADE,
			added_at TEXT NOT NULL DEFAULT (datetime('now')),
			removed_at TEXT,
			status_category_at_removal TEXT CHECK (status_category_at_removal IN ('todo','in_progress','done','retired'))
		)`); err != nil {
		return fmt.Errorf("create sprint_issue_new: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO sprint_issue_new SELECT id, sprint_id, issue_id, added_at, removed_at, status_category_at_removal FROM sprint_issue`); err != nil {
		return fmt.Errorf("copy sprint_issue rows: %w", err)
	}
	if _, err := tx.Exec(`DROP TABLE sprint_issue`); err != nil {
		return fmt.Errorf("drop old sprint_issue table: %w", err)
	}
	if _, err := tx.Exec(`ALTER TABLE sprint_issue_new RENAME TO sprint_issue`); err != nil {
		return fmt.Errorf("rename sprint_issue_new: %w", err)
	}
	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS idx_sprint_issue_sprint ON sprint_issue(sprint_id)`,
		`CREATE INDEX IF NOT EXISTS idx_sprint_issue_issue  ON sprint_issue(issue_id)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("recreate index: %w", err)
		}
	}
	return tx.Commit()
}

// removeUnusedSeedType deletes a previously-seeded issue type that's no
// longer part of the default set (Story, dropped for the Epic > Task/Bug >
// Subtask hierarchy) — but only if nothing has come to depend on it. Same
// "never destroy data" rule as ensureColumn: if it's in use, this silently
// leaves it for the user to resolve by hand in Settings.
func (s *Store) removeUnusedSeedType(name string) error {
	t, err := s.GetIssueTypeByName(name)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	_ = s.DeleteIssueType(t.ID) // ignore failure — still in use, leave it alone
	return nil
}

// ensureRetiredStatus seeds a "Retired" status (category 'retired') for
// databases created before that category existed, placed immediately before
// the first Done-category column so it lands where the design calls for
// without disturbing any custom statuses/reordering the user has already
// made — every status at or after that position shifts down by one. A no-op
// once any retired-category status exists (seeded or user-renamed/created).
func (s *Store) ensureRetiredStatus() error {
	var existing int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM status WHERE category = 'retired'`).Scan(&existing); err != nil {
		return fmt.Errorf("check retired status: %w", err)
	}
	if existing > 0 {
		return nil
	}

	var doneOrder sql.NullInt64
	err := s.db.QueryRow(`SELECT MIN(sort_order) FROM status WHERE category = 'done'`).Scan(&doneOrder)
	if err != nil {
		return fmt.Errorf("find done order: %w", err)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	insertOrder := int64(0)
	if doneOrder.Valid {
		insertOrder = doneOrder.Int64
		if _, err := tx.Exec(`UPDATE status SET sort_order = sort_order + 1 WHERE sort_order >= ?`, insertOrder); err != nil {
			return fmt.Errorf("shift statuses for retired: %w", err)
		}
	} else {
		var maxOrder int64
		if err := tx.QueryRow(`SELECT COALESCE(MAX(sort_order), 0) FROM status`).Scan(&maxOrder); err != nil {
			return fmt.Errorf("max sort order: %w", err)
		}
		insertOrder = maxOrder + 1
	}
	if _, err := tx.Exec(`INSERT INTO status (name, category, sort_order) VALUES ('Retired', 'retired', ?)`, insertOrder); err != nil {
		return fmt.Errorf("insert retired status: %w", err)
	}
	return tx.Commit()
}

func (s *Store) Close() error {
	return s.db.Close()
}
