package server

// Broadcast sends term.notify to every connected session, as Notify does,
// and returns how many it reached. A connection whose outgoing queue is full
// is skipped rather than waited on, so one slow client delays no other.
func (s *Server) Broadcast(level, text string) (int, error) {
	switch level {
	case "info", "warn", "error":
	default:
		return 0, ErrLevel
	}
	msg := encodeNotification("term.notify", notifyParams{Text: text, Level: level})
	conns := s.sessions.connected()
	sent := 0
	for _, c := range conns {
		if len(msg) > c.limits.MaxMessageBytes {
			return sent, ErrTooLarge
		}
		select {
		case c.out <- msg:
			sent++
		default:
		}
	}
	return sent, nil
}

// connected returns the connection of every session that has one.
func (st *sessionStore) connected() []*conn {
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]*conn, 0, len(st.byID))
	for _, s := range st.byID {
		if s.conn != nil && s.conn.ready.Load() {
			out = append(out, s.conn)
		}
	}
	return out
}
