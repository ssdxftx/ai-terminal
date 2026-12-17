package db

import (
	"database/sql"
	"errors"
	"time"
)

// Session is a panel login session identified by a hashed token.
type Session struct {
	TokenHash string
	UserID    int64
	CreatedAt int64
	ExpiresAt int64
}

const maxSessionsPerUserDB = 64

var (
	ErrSessionLimit      = errors.New("too many active sessions")
	ErrCredentialChanged = errors.New("password changed during login")
)

// CreateSession stores a new session, enforcing a per-user cap atomically.
func (s *Store) CreateSession(tokenHash string, userID int64, ttl time.Duration) error {
	return s.createSession(tokenHash, userID, "", ttl)
}

// CreateSessionForPassword only inserts the session if the user's password
// hash still matches the one verified by the login handler. This closes the
// race where a password is rotated between bcrypt verification and INSERT.
func (s *Store) CreateSessionForPassword(tokenHash string, userID int64, expectedHash string, ttl time.Duration) error {
	return s.createSession(tokenHash, userID, expectedHash, ttl)
}

func (s *Store) createSession(tokenHash string, userID int64, expectedHash string, ttl time.Duration) error {
	now := time.Now()
	unixNow := now.Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, unixNow); err != nil {
		return err
	}
	query := `INSERT INTO sessions(token_hash, user_id, created_at, expires_at)
		SELECT ?,?,?,? WHERE (SELECT COUNT(*) FROM sessions WHERE user_id = ? AND expires_at > ?) < ?`
	args := []any{tokenHash, userID, unixNow, now.Add(ttl).Unix(), userID, unixNow, maxSessionsPerUserDB}
	if expectedHash != "" {
		query += ` AND EXISTS(SELECT 1 FROM users WHERE id = ? AND password_hash = ?)`
		args = append(args, userID, expectedHash)
	}
	res, err := tx.Exec(query, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		if expectedHash != "" {
			var current string
			qerr := tx.QueryRow(`SELECT password_hash FROM users WHERE id = ?`, userID).Scan(&current)
			if errors.Is(qerr, sql.ErrNoRows) {
				return ErrCredentialChanged
			}
			if qerr == nil && current != expectedHash {
				return ErrCredentialChanged
			}
		}
		return ErrSessionLimit
	}
	return tx.Commit()
}

// GetSession returns a non-expired session, deleting it when expired.
func (s *Store) GetSession(tokenHash string) (*Session, error) {
	var sess Session
	err := s.db.QueryRow(`SELECT token_hash, user_id, created_at, expires_at FROM sessions WHERE token_hash = ?`,
		tokenHash).Scan(&sess.TokenHash, &sess.UserID, &sess.CreatedAt, &sess.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if sess.ExpiresAt <= time.Now().Unix() {
		_ = s.DeleteSession(tokenHash)
		return nil, ErrNotFound
	}
	return &sess, nil
}

// GetSessionUser returns the account for a non-expired session in one query.
func (s *Store) GetSessionUser(tokenHash string) (*User, error) {
	var u User
	var last sql.NullInt64
	var expires int64
	err := s.db.QueryRow(`SELECT u.id, u.username, u.password_hash, u.role, u.created_at, u.last_login_at, s.expires_at
		FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token_hash = ?`, tokenHash).
		Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.CreatedAt, &last, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if expires <= time.Now().Unix() {
		_ = s.DeleteSession(tokenHash)
		return nil, ErrNotFound
	}
	if last.Valid {
		v := last.Int64
		u.LastLoginAt = &v
	}
	return &u, nil
}

// DeleteSession removes a session.
func (s *Store) DeleteSession(tokenHash string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// DeleteUserSessions removes all sessions for an account.
func (s *Store) DeleteUserSessions(userID int64) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

// CleanupExpiredSessions deletes expired sessions.
func (s *Store) CleanupExpiredSessions() error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, time.Now().Unix())
	return err
}

// ChangePasswordAtomic updates the password, revokes every old session and
// inserts the replacement session in one transaction. expectedHash prevents a
// request that authenticated before a concurrent reset from overwriting the
// administrator's new credential.
func (s *Store) ChangePasswordAtomic(userID int64, expectedHash, passwordHash, tokenHash string, expiresAt int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE users SET password_hash = ? WHERE id = ? AND password_hash = ?`,
		passwordHash, userID, expectedHash)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrCredentialChanged
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, userID); err != nil {
		return err
	}
	// A password change is a credential rotation. Revoke API keys created
	// under the old credential instead of leaving them valid indefinitely.
	if _, err := tx.Exec(`DELETE FROM mcp_keys WHERE user_id = ?`, userID); err != nil {
		return err
	}
	now := time.Now().Unix()
	if _, err := tx.Exec(`INSERT INTO sessions(token_hash, user_id, created_at, expires_at) VALUES(?,?,?,?)`,
		tokenHash, userID, now, expiresAt); err != nil {
		return err
	}
	return tx.Commit()
}

// GetSessionOwner returns the persisted owner of a runtime session. The owner
// is stored in the database, outside the sandbox-writable runtime directory.
func (s *Store) GetSessionOwner(sessionID string) (int64, error) {
	var userID int64
	err := s.db.QueryRow(`SELECT user_id FROM session_owners WHERE session_id = ?`, sessionID).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return userID, err
}

// SetSessionOwner records or replaces the owner of a runtime session.
func (s *Store) SetSessionOwner(sessionID string, userID int64) error {
	_, err := s.db.Exec(`INSERT INTO session_owners(session_id, user_id, updated_at) VALUES(?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET user_id = excluded.user_id, updated_at = excluded.updated_at`,
		sessionID, userID, time.Now().Unix())
	return err
}

// ListSessionOwnersForUser returns runtime session ids owned by a user. It is
// used before account deletion so the manager can terminate the shells.
func (s *Store) ListSessionOwnersForUser(userID int64) ([]string, error) {
	rows, err := s.db.Query(`SELECT session_id FROM session_owners WHERE user_id = ?`, userID)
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

// ListSessionOwnersBefore returns owner rows not updated since cutoff.
func (s *Store) ListSessionOwnersBefore(cutoff int64, limit int) ([]string, error) {
	if limit <= 0 || limit > 1000 {
		limit = 256
	}
	rows, err := s.db.Query(`SELECT session_id FROM session_owners WHERE updated_at < ? ORDER BY updated_at ASC LIMIT ?`, cutoff, limit)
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

// DeleteSessionOwner removes ownership metadata for a closed session.
func (s *Store) DeleteSessionOwner(sessionID string) error {
	_, err := s.db.Exec(`DELETE FROM session_owners WHERE session_id = ?`, sessionID)
	return err
}

// DeleteAllSessionOwners clears ownership records after a sandbox reset or
// when the runtime session directory has been removed.
func (s *Store) DeleteAllSessionOwners() error {
	_, err := s.db.Exec(`DELETE FROM session_owners`)
	return err
}
