package db

import (
	"database/sql"
	"errors"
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
}

// CreateJob inserts a background job row.
func (s *Store) CreateJob(id, sandbox, command string, createdAt int64) error {
	_, err := s.db.Exec(`INSERT INTO jobs(id, sandbox, command, status, created_at) VALUES(?,?,?,?,?)`,
		id, sandbox, command, "running", createdAt)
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

// GetJob fetches a job row.
func (s *Store) GetJob(id string) (*Job, error) {
	var j Job
	var exit, fin sql.NullInt64
	err := s.db.QueryRow(`SELECT id, sandbox, command, status, exit_code, created_at, finished_at FROM jobs WHERE id=?`, id).
		Scan(&j.ID, &j.Sandbox, &j.Command, &j.Status, &exit, &j.CreatedAt, &fin)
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
	return &j, nil
}

// DeleteJob removes a job row.
func (s *Store) DeleteJob(id string) error {
	_, err := s.db.Exec(`DELETE FROM jobs WHERE id = ?`, id)
	return err
}

// ListJobs returns recent jobs.
func (s *Store) ListJobs(limit int) ([]*Job, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT id, sandbox, command, status, exit_code, created_at, finished_at
		FROM jobs ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		var j Job
		var exit, fin sql.NullInt64
		if err := rows.Scan(&j.ID, &j.Sandbox, &j.Command, &j.Status, &exit, &j.CreatedAt, &fin); err != nil {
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
		out = append(out, &j)
	}
	return out, rows.Err()
}
