package httpapi

import "log/slog"

func (s *Server) addAudit(userID, keyID *int64, action, detail, ip string) {
	if err := s.store.AddAudit(userID, keyID, action, detail, ip); err != nil {
		slog.Warn("write audit log failed", "err", err, "action", action)
	}
}
