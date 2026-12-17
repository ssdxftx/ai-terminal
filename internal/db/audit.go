package db

import (
	"context"
	"time"
	"unicode/utf8"
)

// AuditLog is a single recorded event.
type AuditLog struct {
	ID        int64  `json:"id"`
	UserID    *int64 `json:"user_id"`
	KeyID     *int64 `json:"key_id"`
	Action    string `json:"action"`
	Detail    string `json:"detail"`
	IP        string `json:"ip"`
	CreatedAt int64  `json:"created_at"`
}

// AddAudit appends an audit event.
func (s *Store) AddAudit(userID, keyID *int64, action, detail, ip string) error {
	action = truncateBytes(action, 128)
	detail = truncateBytes(detail, 4096)
	ip = truncateBytes(ip, 128)
	_, err := s.db.Exec(`INSERT INTO audit_logs(user_id, key_id, action, detail, ip, created_at) VALUES(?,?,?,?,?,?)`,
		userID, keyID, action, detail, ip, time.Now().Unix())
	return err
}

func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 0 {
		return ""
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// DeleteAuditBefore removes audit rows older than the given unix time in
// bounded batches so a large retention purge cannot hold the SQLite writer for
// an unbounded time.
func (s *Store) DeleteAuditBefore(cutoff int64) (int64, error) {
	return s.DeleteAuditBeforeContext(context.Background(), cutoff)
}

// DeleteAuditBeforeContext removes old audit rows in bounded batches and stops
// promptly when ctx is canceled during shutdown.
func (s *Store) DeleteAuditBeforeContext(ctx context.Context, cutoff int64) (int64, error) {
	var total int64
	for i := 0; i < 1000; i++ {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		res, err := s.db.ExecContext(ctx, `DELETE FROM audit_logs WHERE id IN (
			SELECT id FROM audit_logs WHERE created_at < ? ORDER BY id LIMIT 1000)`, cutoff)
		if err != nil {
			return total, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < 1000 {
			break
		}
	}
	return total, nil
}

// ListAuditBefore returns events older than beforeID using keyset pagination.
func (s *Store) ListAuditBefore(beforeID int64, limit int) ([]*AuditLog, error) {
	// Callers use limit+1 as a has-more probe, so allow up to 1001 here.
	if limit <= 0 || limit > 1001 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT id, user_id, key_id, action, detail, ip, created_at
		FROM audit_logs WHERE id < ? ORDER BY id DESC LIMIT ?`, beforeID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AuditLog
	for rows.Next() {
		var a AuditLog
		if err := rows.Scan(&a.ID, &a.UserID, &a.KeyID, &a.Action, &a.Detail, &a.IP, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &a)
	}
	return out, rows.Err()
}

// ListAudit returns the most recent events.
func (s *Store) ListAudit(limit, offset int) ([]*AuditLog, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	if offset > 100000 {
		offset = 100000
	}
	rows, err := s.db.Query(`SELECT id, user_id, key_id, action, detail, ip, created_at
		FROM audit_logs ORDER BY id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AuditLog
	for rows.Next() {
		var a AuditLog
		if err := rows.Scan(&a.ID, &a.UserID, &a.KeyID, &a.Action, &a.Detail, &a.IP, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &a)
	}
	return out, rows.Err()
}
