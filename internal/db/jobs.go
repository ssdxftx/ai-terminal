package db

import (
	"database/sql"
	"errors"
	"strings"
)

// Job records a background command.
type Job struct {
	ID         string `json:"id"`
	Sandbox    string `json:"sandbox"`
	Command    string `json:"command"`
	Status     string `json:"status"`
	ExitCode   *int64 `json:"exit_code"`
	CreatedAt  int64  `json:"created_at"`
	FinishedAt *int64 `json:"finished_at"`
	UserID     *int64 `json:"user_id,omitempty"`
	KeyID      *int64 `json:"key_id,omitempty"`
}

// JobOwner identifies the user and key that started a background job.
type JobOwner struct {
	UserID *int64
	KeyID  *int64
}

// CreateJob inserts a background job row.
func (s *Store) CreateJob(id, sandbox, command string, createdAt int64, owner JobOwner) error {
	_, err := s.db.Exec(`INSERT INTO jobs(id, sandbox, command, status, created_at, user_id, key_id)
		VALUES(?,?,?,?,?,?,?)`, id, sandbox, command, "running", createdAt, owner.UserID, owner.KeyID)
	return err
}

// FinishJob marks a job finished successfully.
func (s *Store) FinishJob(id string, exitCode int64, finishedAt int64) error {
	return s.SetJobFinished(id, "finished", exitCode, finishedAt)
}

// SetJobFinished updates a job's terminal status and exit code.
func (s *Store) SetJobFinished(id, status string, exitCode int64, finishedAt int64) error {
	_, err := s.db.Exec(`UPDATE jobs SET status=?, exit_code=?, finished_at=? WHERE id=?`,
		status, exitCode, finishedAt, id)
	return err
}

const jobColumns = `id, sandbox, command, status, exit_code, created_at, finished_at, user_id, key_id`

func scanJob(sc interface{ Scan(dest ...any) error }) (*Job, error) {
	var j Job
	var exit, fin, user, key sql.NullInt64
	err := sc.Scan(&j.ID, &j.Sandbox, &j.Command, &j.Status, &exit, &j.CreatedAt, &fin, &user, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if exit.Valid {
		v := exit.Int64
		j.ExitCode = &v
	}
	if fin.Valid {
		v := fin.Int64
		j.FinishedAt = &v
	}
	if user.Valid {
		v := user.Int64
		j.UserID = &v
	}
	if key.Valid {
		v := key.Int64
		j.KeyID = &v
	}
	return &j, nil
}

// GetJob fetches a job row.
func (s *Store) GetJob(id string) (*Job, error) {
	return scanJob(s.db.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, id))
}

// DeleteJob removes a job row.
func (s *Store) DeleteJob(id string) error {
	_, err := s.db.Exec(`DELETE FROM jobs WHERE id = ?`, id)
	return err
}

func normalizeJobLimit(limit int) int {
	if limit <= 0 || limit > 200 {
		return 50
	}
	return limit
}

// ListJobs returns recent jobs visible to administrators.
func (s *Store) ListJobs(limit int) ([]*Job, error) {
	return s.queryJobs(`SELECT `+jobColumns+` FROM jobs ORDER BY created_at DESC LIMIT ?`, normalizeJobLimit(limit))
}

// ListJobsForUser returns recent jobs owned by a user.
func (s *Store) ListJobsForUser(userID int64, limit int) ([]*Job, error) {
	return s.queryJobs(`SELECT `+jobColumns+` FROM jobs WHERE user_id = ? ORDER BY created_at DESC LIMIT ?`,
		userID, normalizeJobLimit(limit))
}

func (s *Store) queryJobs(query string, args ...any) ([]*Job, error) {
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// CountRunningJobs reports how many background jobs are still running.
func (s *Store) CountRunningJobs() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE status = 'running'`).Scan(&n)
	return n, err
}

// IsUniqueViolation reports whether err is a SQLite uniqueness failure.
func IsUniqueViolation(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unique constraint")
}
