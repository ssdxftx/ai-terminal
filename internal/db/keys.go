package db

import (
	"database/sql"
	"errors"
	"time"
)

// MCPKey is a hashed API key granting a subset of MCP tools.
type MCPKey struct {
	ID          int64
	UserID      int64
	Name        string
	KeyPrefix   string
	KeyHash     string
	Permissions int64
	Enabled     bool
	LastUsedAt  *int64
	CreatedAt   int64
}

func scanKey(sc interface {
	Scan(dest ...any) error
}) (*MCPKey, error) {
	var k MCPKey
	var last sql.NullInt64
	var enabled int
	if err := sc.Scan(&k.ID, &k.UserID, &k.Name, &k.KeyPrefix, &k.KeyHash, &k.Permissions, &enabled, &last, &k.CreatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	k.Enabled = enabled != 0
	if last.Valid {
		v := last.Int64
		k.LastUsedAt = &v
	}
	return &k, nil
}

const keyColumns = `id, user_id, name, key_prefix, key_hash, permissions, enabled, last_used_at, created_at`

// CreateKey inserts a new MCP key.
func (s *Store) CreateKey(userID int64, name, prefix, hash string, perms int64) (*MCPKey, error) {
	now := time.Now().Unix()
	res, err := s.db.Exec(`INSERT INTO mcp_keys(user_id, name, key_prefix, key_hash, permissions, enabled, created_at)
		VALUES(?,?,?,?,?,1,?)`, userID, name, prefix, hash, perms, now)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return &MCPKey{ID: id, UserID: userID, Name: name, KeyPrefix: prefix, KeyHash: hash, Permissions: perms, Enabled: true, CreatedAt: now}, nil
}

// CreateKeyLimited inserts a key only when the user still has room. The count
// and insert run in one statement so concurrent processes cannot exceed the
// limit.
func (s *Store) CreateKeyLimited(userID int64, name, prefix, hash string, perms int64, maxKeys int) (*MCPKey, bool, error) {
	now := time.Now().Unix()
	res, err := s.db.Exec(`INSERT INTO mcp_keys(user_id, name, key_prefix, key_hash, permissions, enabled, created_at)
		SELECT ?,?,?,?,?,1,?
		WHERE (SELECT COUNT(*) FROM mcp_keys WHERE user_id = ?) < ?`,
		userID, name, prefix, hash, perms, now, userID, maxKeys)
	if err != nil {
		return nil, false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return nil, false, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, false, err
	}
	return &MCPKey{ID: id, UserID: userID, Name: name, KeyPrefix: prefix, KeyHash: hash, Permissions: perms, Enabled: true, CreatedAt: now}, true, nil
}

// ListKeysByUser lists keys owned by a user.
func (s *Store) ListKeysByUser(userID int64) ([]*MCPKey, error) {
	rows, err := s.db.Query(`SELECT `+keyColumns+` FROM mcp_keys WHERE user_id = ? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectKeys(rows)
}

// CountKeysByUser reports how many keys a user owns.
func (s *Store) CountKeysByUser(userID int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM mcp_keys WHERE user_id = ?`, userID).Scan(&n)
	return n, err
}

// ListAllKeys lists every key (admin view).
func (s *Store) ListAllKeys() ([]*MCPKey, error) {
	rows, err := s.db.Query(`SELECT ` + keyColumns + ` FROM mcp_keys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectKeys(rows)
}

func collectKeys(rows *sql.Rows) ([]*MCPKey, error) {
	var out []*MCPKey
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// GetKeyByHash finds a key by its hash.
func (s *Store) GetKeyByHash(hash string) (*MCPKey, error) {
	return scanKey(s.db.QueryRow(`SELECT `+keyColumns+` FROM mcp_keys WHERE key_hash = ?`, hash))
}

// GetKeyByID finds a key by id.
func (s *Store) GetKeyByID(id int64) (*MCPKey, error) {
	return scanKey(s.db.QueryRow(`SELECT `+keyColumns+` FROM mcp_keys WHERE id = ?`, id))
}

// GetKeyForCall loads the fields needed to authorize a tool call, including
// the stored hash so callers can detect a concurrent key rotation.
func (s *Store) GetKeyForCall(id int64) (*MCPKey, error) {
	var k MCPKey
	var last sql.NullInt64
	var enabled int
	err := s.db.QueryRow(`SELECT id, user_id, name, key_prefix, key_hash, permissions, enabled, last_used_at, created_at
		FROM mcp_keys WHERE id = ?`, id).
		Scan(&k.ID, &k.UserID, &k.Name, &k.KeyPrefix, &k.KeyHash, &k.Permissions, &enabled, &last, &k.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	k.Enabled = enabled != 0
	if last.Valid {
		v := last.Int64
		k.LastUsedAt = &v
	}
	return &k, nil
}

// UpdateKeyName renames a key.
func (s *Store) UpdateKeyName(id int64, name string) error {
	_, err := s.db.Exec(`UPDATE mcp_keys SET name = ? WHERE id = ?`, name, id)
	return err
}

// UpdateKeySecret replaces the stored prefix and hash after rotation.
func (s *Store) UpdateKeySecret(id int64, prefix, hash string) error {
	res, err := s.db.Exec(`UPDATE mcp_keys SET key_prefix = ?, key_hash = ? WHERE id = ?`, prefix, hash, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateKeyPermissions replaces the permission bitmask.
func (s *Store) UpdateKeyPermissions(id int64, perms int64) error {
	_, err := s.db.Exec(`UPDATE mcp_keys SET permissions = ? WHERE id = ?`, perms, id)
	return err
}

// SetKeyEnabled toggles a key.
func (s *Store) SetKeyEnabled(id int64, enabled bool) error {
	v := 0
	if enabled {
		v = 1
	}
	_, err := s.db.Exec(`UPDATE mcp_keys SET enabled = ? WHERE id = ?`, v, id)
	return err
}

// DeleteKey removes a key.
func (s *Store) DeleteKey(id int64) error {
	_, err := s.db.Exec(`DELETE FROM mcp_keys WHERE id = ?`, id)
	return err
}

// TouchKeyUsed updates the last-used timestamp.
func (s *Store) TouchKeyUsed(id int64) error {
	_, err := s.db.Exec(`UPDATE mcp_keys SET last_used_at = ? WHERE id = ?`, time.Now().Unix(), id)
	return err
}

// UpdateKeyAtomic applies name, permission and enabled changes in one transaction.
func (s *Store) UpdateKeyAtomic(id int64, name *string, perms *int64, enabled *bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if name != nil {
		if _, err := tx.Exec(`UPDATE mcp_keys SET name = ? WHERE id = ?`, *name, id); err != nil {
			return err
		}
	}
	if perms != nil {
		if _, err := tx.Exec(`UPDATE mcp_keys SET permissions = ? WHERE id = ?`, *perms, id); err != nil {
			return err
		}
	}
	if enabled != nil {
		v := 0
		if *enabled {
			v = 1
		}
		if _, err := tx.Exec(`UPDATE mcp_keys SET enabled = ? WHERE id = ?`, v, id); err != nil {
			return err
		}
	}
	// RowsAffected is zero when the new values equal the old ones, so verify
	// existence explicitly to report a concurrently deleted key.
	var one int
	if err := tx.QueryRow(`SELECT 1 FROM mcp_keys WHERE id = ?`, id).Scan(&one); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	return tx.Commit()
}
