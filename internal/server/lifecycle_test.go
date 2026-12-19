package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestShutdownStopsAdmissionAndWaitsForHandlers(t *testing.T) {
	s := &Server{}
	entered, finish, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	handler := s.trackRequests(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(entered); <-finish }))
	go func() {
		defer close(done)
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	}()
	<-entered
	s.StopAdmission()
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest("GET", "/", nil))
	if rr.Code != 503 {
		t.Fatalf("admitted after shutdown: %d", rr.Code)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if s.Wait(ctx) != context.Canceled {
		t.Fatal("wait did not honor canceled context")
	}
	close(finish)
	<-done
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Wait(ctx); err != nil {
		t.Fatal(err)
	}
}

type deadlineResponse struct {
	*httptest.ResponseRecorder
	mu     sync.Mutex
	writes []time.Time
}

func (w *deadlineResponse) SetWriteDeadline(d time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writes = append(w.writes, d)
	return nil
}
func (w *deadlineResponse) check(t *testing.T) {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.writes) < 2 || w.writes[0].IsZero() || !w.writes[len(w.writes)-1].IsZero() {
		t.Fatalf("write deadline not bounded and reset: %v", w.writes)
	}
}

func TestJSONAndSSEHaveResponseWriteDeadlines(t *testing.T) {
	w := &deadlineResponse{ResponseRecorder: httptest.NewRecorder()}
	writeJSON(w, 200, map[string]bool{"ok": true})
	w.check(t)
	w = &deadlineResponse{ResponseRecorder: httptest.NewRecorder()}
	s := &Server{}
	r := &ImageReq{N: 1, Quality: "medium"}
	s.stream(w, r, "image_generation", 0, func(done func(int, result)) {
		done(0, result{data: []byte("image"), format: "png", width: 4, height: 3})
	})
	w.check(t)
}
