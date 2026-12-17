package db

import (
	"database/sql"
	"errors"
)

// SandboxMeta stores the state of a sandbox container.
type SandboxMeta struct {
	ID          string
	Image       string
	NetworkMode string
	ContainerID string
	Status      string
	CreatedAt   int64
	LastUsedAt  int64
}

// GetSandbox returns sandbox metadata by id.
func (s *Store) GetSandbox(id string) (*SandboxMeta, error) {
	var m SandboxMeta
	err := s.db.QueryRow(`SELECT id, COALESCE(image,''), COALESCE(network_mode,''), COALESCE(container_id,''),
		COALESCE(status,''), COALESCE(created_at,0), COALESCE(last_used_at,0) FROM sandbox_meta WHERE id = ?`, id).
		Scan(&m.ID, &m.Image, &m.NetworkMode, &m.ContainerID, &m.Status, &m.CreatedAt, &m.LastUsedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// UpsertSandbox writes sandbox metadata.
func (s *Store) UpsertSandbox(m *SandboxMeta) error {
	_, err := s.db.Exec(`INSERT INTO sandbox_meta(id, image, network_mode, container_id, status, created_at, last_used_at)
		VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET image=excluded.image, network_mode=excluded.network_mode,
		container_id=excluded.container_id, status=excluded.status, created_at=excluded.created_at,
		last_used_at=excluded.last_used_at`,
		m.ID, m.Image, m.NetworkMode, m.ContainerID, m.Status, m.CreatedAt, m.LastUsedAt)
	return err
}

// DeleteSandbox removes sandbox metadata.
func (s *Store) DeleteSandbox(id string) error {
	_, err := s.db.Exec(`DELETE FROM sandbox_meta WHERE id = ?`, id)
	return err
}
