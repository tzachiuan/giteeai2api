package server

import (
	"context"
	"net/http"
)

func (s *Server) trackRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.activeMu.Lock()
		if s.closing {
			s.activeMu.Unlock()
			writeErr(w, 503, "server_error", "shutting_down", "Server is shutting down.")
			return
		}
		s.active.Add(1)
		s.activeMu.Unlock()
		defer s.active.Done()
		next.ServeHTTP(w, r)
	})
}

// StopAdmission prevents new handlers before waiting, avoiding Add/Wait races.
func (s *Server) StopAdmission() { s.activeMu.Lock(); s.closing = true; s.activeMu.Unlock() }

func (s *Server) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() { s.active.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
