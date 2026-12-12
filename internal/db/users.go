package db

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// User is an account able to log into the panel.
type User struct {
	ID           int64
	Username     string
	PasswordHash string
	Role         string
	CreatedAt    int64
	LastLoginAt  *int64
}

var ErrNotFound = errors.New("not found")

// CountUsers returns the total number of accounts.
func (s *Store) CountUsers() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// CountAdmins returns the number of administrator accounts.
func (s *Store) CountAdmins() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE role = 'admin'`).Scan(&n)
	return n, err
}

// CreateFirstUser inserts the first account as administrator only when the
// users table is still empty. The INSERT ... SELECT is atomic across processes
// sharing the SQLite database, so two instances cannot both create an admin.
func (s *Store) CreateFirstUser(username, passwordHash string) (*User, bool, error) {
	username = strings.TrimSpace(username)
	now := time.Now().Unix()
	res, err := s.db.Exec(`INSERT INTO users(username, password_hash, role, created_at)
		SELECT ?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM users)`,
		username, passwordHash, "admin", now)
	if err != nil {
		return nil, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	if n == 0 {
		return nil, false, nil
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, false, err
	}
	return &User{ID: id, Username: username, PasswordHash: passwordHash, Role: "admin", CreatedAt: now}, true, nil
}

// CreateUser inserts a new account and returns it.
func (s *Store) CreateUser(username, passwordHash, role string) (*User, error) {
	username = strings.TrimSpace(username)
	now := time.Now().Unix()
	res, err := s.db.Exec(`INSERT INTO users(username, password_hash, role, created_at) VALUES(?,?,?,?)`,
		username, passwordHash, role, now)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return &User{ID: id, Username: username, PasswordHash: passwordHash, Role: role, CreatedAt: now}, nil
}

func scanUser(row *sql.Row) (*User, error) {
	var u User
	var last sql.NullInt64
	if err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.CreatedAt, &last); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if last.Valid {
		v := last.Int64
		u.LastLoginAt = &v
	}
	return &u, nil
}

// GetUserByUsername looks up an account by name.
func (s *Store) GetUserByUsername(username string) (*User, error) {
	username = strings.TrimSpace(username)
	return scanUser(s.db.QueryRow(
		`SELECT id, username, password_hash, role, created_at, last_login_at FROM users WHERE username = ?`, username))
}

// GetUserByID looks up an account by id.
func (s *Store) GetUserByID(id int64) (*User, error) {
	return scanUser(s.db.QueryRow(
		`SELECT id, username, password_hash, role, created_at, last_login_at FROM users WHERE id = ?`, id))
}

// ListUsers returns all accounts ordered by creation time. Password hashes are
// not loaded because the admin user list never needs them.
func (s *Store) ListUsers() ([]*User, error) {
	rows, err := s.db.Query(`SELECT id, username, role, created_at, last_login_at FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		var u User
		var last sql.NullInt64
		if err := rows.Scan(&u.ID, &u.Username, &u.Role, &u.CreatedAt, &last); err != nil {
			return nil, err
		}
		if last.Valid {
			v := last.Int64
			u.LastLoginAt = &v
		}
		out = append(out, &u)
	}
	return out, rows.Err()
}

// TouchLastLogin records the last successful login time.
func (s *Store) TouchLastLogin(id int64) error {
	_, err := s.db.Exec(`UPDATE users SET last_login_at = ? WHERE id = ?`, time.Now().Unix(), id)
	return err
}

// UpdateUserAtomic applies role and password changes in one transaction. It
// returns false without changing anything when the update would demote the
// last administrator.
func (s *Store) UpdateUserAtomic(id int64, role, passwordHash *string, clearSessions bool) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var currentRole string
	if err := tx.QueryRow(`SELECT role FROM users WHERE id = ?`, id).Scan(&currentRole); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrNotFound
		}
		return false, err
	}
	if role != nil {
		if currentRole == "admin" && *role == "user" {
			// Prevent the last admin demotion in the same write statement.
			// Two instances demoting different admins are serialized by SQLite
			// and the second one observes zero remaining admins.
			res, err := tx.Exec(`UPDATE users SET role = 'user'
				WHERE id = ? AND role = 'admin'
				  AND (SELECT COUNT(*) FROM users WHERE role = 'admin' AND id <> ?) > 0`, id, id)
			if err != nil {
				return false, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return false, err
			}
			if n == 0 {
				return false, nil
			}
		} else if _, err := tx.Exec(`UPDATE users SET role = ? WHERE id = ?`, *role, id); err != nil {
			return false, err
		}
	}
	if passwordHash != nil {
		if _, err := tx.Exec(`UPDATE users SET password_hash = ? WHERE id = ?`, *passwordHash, id); err != nil {
			return false, err
		}
		if clearSessions {
			if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
				return false, err
			}
			if _, err := tx.Exec(`DELETE FROM mcp_keys WHERE user_id = ?`, id); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}
