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

// CreateSession stores a new session.
func (s *Store) CreateSession(tokenHash string, userID int64, ttl time.Duration) error {
	now := time.Now()
	_, err := s.db.Exec(`INSERT INTO sessions(token_hash, user_id, created_at, expires_at) VALUES(?,?,?,?)`,
		tokenHash, userID, now.Unix(), now.Add(ttl).Unix())
	return err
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
