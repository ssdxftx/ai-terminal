package db

import (
	"database/sql"
	"errors"

	"modernc.org/sqlite"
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

// CreateJobLimited inserts a running job only when the per-user running
// limit and the global running limit still have room. The check and insert
// happen in one SQLite statement so concurrent processes cannot overshoot.
// Terminal history is intentionally excluded from the global count so old
// rows cannot permanently exhaust the quota for every user.
func (s *Store) CreateJobLimited(id, sandbox, command string, createdAt int64, owner JobOwner, maxUser, maxTotal int) (bool, error) {
	res, err := s.db.Exec(`INSERT INTO jobs(id, sandbox, command, status, created_at, user_id, key_id)
		SELECT ?,?,?,?,?,?,?
		WHERE (SELECT COUNT(*) FROM jobs WHERE status = 'running' AND user_id = ?) < ?
		  AND (SELECT COUNT(*) FROM jobs WHERE status = 'running') < ?`,
		id, sandbox, command, "running", createdAt, owner.UserID, owner.KeyID, owner.UserID, maxUser, maxTotal)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// FinishJob marks a job finished successfully.
func (s *Store) FinishJob(id string, exitCode int64, finishedAt int64) error {
	_, err := s.SetJobFinished(id, "finished", exitCode, finishedAt)
	return err
}

// SetJobFinished updates a job's terminal status and exit code. It reports
// whether the row was still running and transitioned; false with a nil error
// means another caller already finalized the job.
func (s *Store) SetJobFinished(id, status string, exitCode int64, finishedAt int64) (bool, error) {
	// Never overwrite a terminal state. A delayed exit marker or a reconciler
	// must not turn a killed/failed job back into finished.
	res, err := s.db.Exec(`UPDATE jobs SET status=?, exit_code=?, finished_at=? WHERE id=? AND status='running'`,
		status, exitCode, finishedAt, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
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

// JobRuntimeFile identifies the control-created runtime file inode for a job
// so shared-mount files cannot be attributed to a job by name alone.
type JobRuntimeFile struct {
	Ext string
	Dev int64
	Ino int64
}

// SetJobRuntimeFile records the inode identity for a job runtime file.
func (s *Store) SetJobRuntimeFile(jobID, ext string, dev, ino int64) error {
	_, err := s.db.Exec(`INSERT INTO job_runtime_files(job_id, ext, dev, ino) VALUES(?,?,?,?)
		ON CONFLICT(job_id, ext) DO UPDATE SET dev=excluded.dev, ino=excluded.ino`,
		jobID, ext, dev, ino)
	return err
}

// DeleteJobRuntimeFiles removes stored inode identities for a job.
func (s *Store) DeleteJobRuntimeFiles(jobID string) error {
	_, err := s.db.Exec(`DELETE FROM job_runtime_files WHERE job_id = ?`, jobID)
	return err
}

// ListJobRuntimeFiles returns all recorded job runtime file identities keyed by
// job id and extension.
func (s *Store) ListJobRuntimeFiles() (map[string]map[string]JobRuntimeFile, error) {
	rows, err := s.db.Query(`SELECT job_id, ext, dev, ino FROM job_runtime_files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]map[string]JobRuntimeFile)
	for rows.Next() {
		var id string
		var f JobRuntimeFile
		if err := rows.Scan(&id, &f.Ext, &f.Dev, &f.Ino); err != nil {
			return nil, err
		}
		if out[id] == nil {
			out[id] = make(map[string]JobRuntimeFile)
		}
		out[id][f.Ext] = f
	}
	return out, rows.Err()
}

// DeleteJob removes a job row.
func (s *Store) DeleteJob(id string) error {
	if _, err := s.db.Exec(`DELETE FROM job_runtime_files WHERE job_id = ?`, id); err != nil {
		return err
	}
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

// ListJobsForUserAll returns every retained job row for a user. Account
// cleanup uses it to find running jobs without scanning terminal history.
func (s *Store) ListJobsForUserAll(userID int64) ([]*Job, error) {
	return s.queryJobs(`SELECT `+jobColumns+` FROM jobs WHERE user_id = ? ORDER BY created_at DESC`, userID)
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

// CountJobs reports the total number of job rows.
func (s *Store) CountJobs() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&n)
	return n, err
}

// CountJobsForUser reports the total number of jobs owned by a user.
func (s *Store) CountJobsForUser(userID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE user_id = ?`, userID).Scan(&n)
	return n, err
}

// CountRunningJobs reports how many background jobs are still running.
func (s *Store) CountRunningJobs() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE status = 'running'`).Scan(&n)
	return n, err
}

// CountRunningJobsForUser reports how many background jobs owned by a user
// are still running. Finished jobs are intentionally excluded so retained
// history does not block new work.
func (s *Store) CountRunningJobsForUser(userID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE status = 'running' AND user_id = ?`, userID).Scan(&n)
	return n, err
}

// IsUniqueViolation reports whether err is a SQLite uniqueness failure.
func IsUniqueViolation(err error) bool {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return false
	}
	// SQLITE_CONSTRAINT_PRIMARYKEY and SQLITE_CONSTRAINT_UNIQUE.
	return se.Code() == 1555 || se.Code() == 2067
}

// ListRunningJobsForUser returns running jobs owned by userID.
func (s *Store) ListRunningJobsForUser(userID int64) ([]*Job, error) {
	return s.queryJobs(`SELECT `+jobColumns+` FROM jobs WHERE user_id = ? AND status = 'running' ORDER BY created_at ASC, id ASC`, userID)
}

// ListRunningJobs returns running jobs for reconciliation.
func (s *Store) ListRunningJobs(limit int) ([]*Job, error) {
	return s.ListRunningJobsAfter(0, "", limit)
}

// ListRunningJobsAfter returns the next page of running jobs using keyset
// pagination. Offset pagination would skip rows when earlier rows are marked
// failed during reconciliation.
func (s *Store) ListRunningJobsAfter(createdAt int64, id string, limit int) ([]*Job, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	return s.queryJobs(`SELECT `+jobColumns+` FROM jobs
		WHERE status = 'running' AND (created_at > ? OR (created_at = ? AND id > ?))
		ORDER BY created_at ASC, id ASC LIMIT ?`, createdAt, createdAt, id, limit)
}

// ListFinishedJobsBefore returns terminal jobs finished before cutoff for
// bounded cleanup. Running jobs are intentionally excluded.
func (s *Store) ListFinishedJobsBefore(cutoff int64, limit int) ([]*Job, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	return s.queryJobs(`SELECT `+jobColumns+` FROM jobs
		WHERE status != 'running' AND finished_at IS NOT NULL AND finished_at < ?
		ORDER BY finished_at ASC LIMIT ?`, cutoff, limit)
}

// ListFinishedJobsForUserBefore returns terminal jobs owned by userID that
// finished before cutoff.
func (s *Store) ListFinishedJobsForUserBefore(userID, cutoff int64, limit int) ([]*Job, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	return s.queryJobs(`SELECT `+jobColumns+` FROM jobs
		WHERE user_id = ? AND status != 'running' AND finished_at IS NOT NULL AND finished_at < ?
		ORDER BY finished_at ASC LIMIT ?`, userID, cutoff, limit)
}

// FailRunningJobs marks every running job as failed and returns their ids.
func (s *Store) FailRunningJobs(sandbox string, exitCode int64, finishedAt int64) ([]string, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id FROM jobs WHERE sandbox = ? AND status = 'running'`, sandbox)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if _, err := tx.Exec(`UPDATE jobs SET status = 'failed', exit_code = ?, finished_at = ? WHERE sandbox = ? AND status = 'running'`,
		exitCode, finishedAt, sandbox); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

// ListJobIDsForUser returns all job ids owned by a user. Per-user storage
// accounting must see every retained job file, not just the newest page.
func (s *Store) ListJobIDsForUser(userID int64) ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM jobs WHERE user_id = ? ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ListJobIDs returns every retained job id. Runtime cleanup uses it to find
// files whose database row has already been removed.
func (s *Store) ListJobIDs() ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM jobs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// CountFinishedJobsForUser reports how many terminal jobs a user retains.
func (s *Store) CountFinishedJobsForUser(userID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE user_id = ? AND status != 'running'`, userID).Scan(&n)
	return n, err
}

// ListExcessFinishedJobsForUser returns terminal jobs beyond the newest keep
// rows. History cleanup uses it to bound per-user storage accounting work.
func (s *Store) ListExcessFinishedJobsForUser(userID int64, keep int) ([]string, error) {
	if keep < 0 {
		keep = 0
	}
	rows, err := s.db.Query(`SELECT id FROM jobs
		WHERE user_id = ? AND status != 'running'
		ORDER BY created_at DESC LIMIT -1 OFFSET ?`, userID, keep)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
