package server

import (
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"giteeai2api/internal/auth"
	"giteeai2api/internal/config"
	"giteeai2api/internal/pool"
	"giteeai2api/internal/store"
	"giteeai2api/internal/upstream"
)

func securityTestServer(t *testing.T) *Server {
	t.Helper()
	cfg := &config.Config{AdminPassword: "local-test-password", DataDir: t.TempDir(), DailyLimit: 10, TokenConcurrency: 1, UpstreamTimeout: time.Second}
	st := store.Open(cfg.DataDir)
	t.Cleanup(func() { st.Close() })
	return New(cfg, st, pool.New(cfg, st), upstream.New(cfg), auth.New(cfg, st), BuildInfo{})
}

func securityRequest(s *Server, method, path, body string, authenticated bool) *http.Request {
	r := httptest.NewRequest(method, "http://admin.example"+path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if authenticated {
		exp := fmt.Sprint(time.Now().Add(time.Hour).Unix())
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: exp + "." + s.sign(exp)})
	}
	return r
}

func securityServe(s *Server, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func TestAdminSecurityStrictLogin(t *testing.T) {
	for _, tc := range []struct {
		name, body, contentType string
		code                    int
	}{
		{"oversize", strings.Repeat("x", int(loginJSONLimit)+1), "application/json", 413},
		{"syntax", "{", "application/json", 400},
		{"trailing", `{"password":"local-test-password"}{}`, "application/json", 400},
		{"unknown", `{"password":"local-test-password","extra":true}`, "application/json", 400},
		{"type", `{"password":123}`, "application/json", 400},
		{"null", "null", "application/json", 400},
		{"plain", `{"password":"local-test-password"}`, "text/plain", 415},
		{"no_origin", `{"password":"local-test-password"}`, "application/json", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := securityTestServer(t)
			r := securityRequest(s, "POST", "/admin/api/login", tc.body, false)
			r.Header.Set("Content-Type", tc.contentType)
			if tc.name == "oversize" {
				r.ContentLength = -1
			}
			w := securityServe(s, r)
			if w.Code != tc.code {
				t.Fatalf("got %d want %d: %s", w.Code, tc.code, w.Body.String())
			}
			if tc.code != 200 && len(w.Result().Cookies()) > 0 {
				t.Fatal("invalid login issued cookie")
			}
		})
	}
}

func TestAdminSecurityOriginAndCookies(t *testing.T) {
	for _, tc := range []struct {
		name, origin, fetch, public, forwarded string
		tls                                    bool
		code                                   int
		secure                                 bool
	}{
		{name: "same_origin", origin: "http://admin.example", code: 200},
		{name: "sibling", origin: "http://sibling.example", code: 403},
		{name: "suffix", origin: "http://admin.example.evil", code: 403},
		{name: "null", origin: "null", code: 403},
		{name: "origin_path", origin: "http://admin.example/path", code: 403},
		{name: "wrong_scheme", origin: "https://admin.example", code: 403},
		{name: "missing_nonbrowser", code: 200},
		{name: "missing_same_site", fetch: "same-site", code: 403},
		{name: "missing_cross_site", fetch: "cross-site", code: 403},
		{name: "forwarded_not_trusted", origin: "https://public.example", forwarded: "https", code: 403},
		{name: "forwarded_cannot_secure_cookie", forwarded: "https", code: 200},
		{name: "configured_https", origin: "https://public.example", public: "https://public.example/subpath", code: 200, secure: true},
		{name: "configured_sibling", origin: "https://sibling.example", public: "https://public.example", code: 403},
		{name: "tls", origin: "https://admin.example", tls: true, code: 200, secure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := securityTestServer(t)
			s.cfg.PublicBaseURL = tc.public
			for _, path := range []string{"/admin/api/login", "/admin/api/logout"} {
				body := ""
				if path == "/admin/api/login" {
					body = `{"password":"local-test-password"}`
				}
				r := securityRequest(s, "POST", path, body, false)
				if tc.origin != "" {
					r.Header.Set("Origin", tc.origin)
				}
				r.Header.Set("Sec-Fetch-Site", tc.fetch)
				r.Header.Set("X-Forwarded-Proto", tc.forwarded)
				r.Header.Set("Forwarded", "proto=https;host=public.example")
				if tc.tls {
					r.TLS = &tls.ConnectionState{}
				}
				w := securityServe(s, r)
				if w.Code != tc.code {
					t.Fatalf("%s got %d want %d: %s", path, w.Code, tc.code, w.Body.String())
				}
				if tc.code == 200 {
					cookies := w.Result().Cookies()
					if len(cookies) != 1 || cookies[0].Secure != tc.secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
						t.Fatalf("cookie flags: %+v", cookies)
					}
				}
			}
		})
	}
}

func TestAdminSecurityAllWritesProtected(t *testing.T) {
	s := securityTestServer(t)
	for _, tc := range []struct{ method, path string }{
		{"POST", "/admin/api/tokens"}, {"POST", "/admin/api/tokens/batch"}, {"POST", "/admin/api/tokens/check-all"},
		{"PATCH", "/admin/api/tokens/1"}, {"POST", "/admin/api/tokens/1/check"}, {"POST", "/admin/api/keys"},
		{"PATCH", "/admin/api/keys/1"}, {"DELETE", "/admin/api/keys/1"},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			r := securityRequest(s, tc.method, tc.path, "{}", true)
			r.Header.Set("Origin", "http://sibling.example")
			if w := securityServe(s, r); w.Code != 403 {
				t.Fatalf("origin: %d %s", w.Code, w.Body.String())
			}
			r = securityRequest(s, tc.method, tc.path, "{}", true)
			r.Header.Set("Content-Type", "text/plain")
			if w := securityServe(s, r); w.Code != 415 {
				t.Fatalf("media type: %d", w.Code)
			}
			r = securityRequest(s, tc.method, tc.path, strings.Repeat("x", int(tokenBatchJSONLimit)+1), false)
			if w := securityServe(s, r); w.Code != 401 {
				t.Fatalf("anonymous oversize must authenticate first: %d", w.Code)
			}
		})
	}
	for _, path := range []string{"/admin/api/logout", "/admin/api/tokens/check-all"} {
		if w := securityServe(s, securityRequest(s, "POST", path, "", true)); w.Code != 200 {
			t.Fatalf("empty body %s: %d %s", path, w.Code, w.Body.String())
		}
	}
	for _, body := range []string{`{"action":"unknown","ids":[]}`, `{"action":"enable","ids":[]}`, `{"action":"delete","ids":[-1]}`} {
		if w := securityServe(s, securityRequest(s, "POST", "/admin/api/tokens/batch", body, true)); w.Code != 400 {
			t.Fatalf("batch %s: %d", body, w.Code)
		}
	}
}

type securityUnreadBody struct{ reads int }

func (b *securityUnreadBody) Read([]byte) (int, error) { b.reads++; return 0, io.EOF }
func (*securityUnreadBody) Close() error               { return nil }

func TestAdminSecurityUnauthenticatedDoesNotReadBody(t *testing.T) {
	s := securityTestServer(t)
	for _, tc := range []struct{ method, path string }{
		{"POST", "/admin/api/tokens"}, {"POST", "/admin/api/tokens/batch"},
		{"POST", "/admin/api/tokens/check-all"}, {"POST", "/admin/api/tokens/1/check"},
		{"PATCH", "/admin/api/tokens/1"}, {"POST", "/admin/api/keys"},
		{"PATCH", "/admin/api/keys/1"}, {"DELETE", "/admin/api/keys/1"},
	} {
		for _, length := range []int64{-1, tokenBatchJSONLimit + 1} {
			r := securityRequest(s, tc.method, tc.path, "", false)
			body := &securityUnreadBody{}
			r.Body = body
			r.ContentLength = length
			w := securityServe(s, r)
			if w.Code != 401 || body.reads != 0 {
				t.Fatalf("%s %s length=%d: status=%d body reads=%d", tc.method, tc.path, length, w.Code, body.reads)
			}
		}
	}
}

func TestAdminSecurityRequestSizeBoundaries(t *testing.T) {
	s := securityTestServer(t)
	// Ordinary management JSON is capped at 64 KiB, even without Content-Length.
	r := securityRequest(s, "POST", "/admin/api/keys", strings.Repeat("x", int(adminJSONLimit)+1), true)
	r.ContentLength = -1
	if w := securityServe(s, r); w.Code != 413 {
		t.Fatalf("ordinary unknown-length body: %d", w.Code)
	}
	// Token import retains its larger (but still bounded) batch envelope.
	body := "{\"tokens\":\"local-large-envelope\",\"name\":\"" + strings.Repeat("x", int(adminJSONLimit)) + "\"}"
	if w := securityServe(s, securityRequest(s, "POST", "/admin/api/tokens", body, true)); w.Code != 200 {
		t.Fatalf("batch envelope: %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"/admin/api/logout", "/admin/api/tokens/check-all", "/admin/api/tokens/1/check"} {
		if w := securityServe(s, securityRequest(s, "POST", path, "{\"unexpected\":true}", true)); w.Code != 400 {
			t.Fatalf("unexpected payload %s: %d", path, w.Code)
		}
	}
}

func TestAdminSecurityLimiter(t *testing.T) {
	s := securityTestServer(t)
	for i := 0; i < loginMaxFailures+1; i++ {
		r := securityRequest(s, "POST", "/admin/api/login", `{"password":"wrong"}`, false)
		r.Header.Set("X-Forwarded-For", fmt.Sprintf("192.0.2.%d", i))
		r.Header.Set("Forwarded", fmt.Sprintf("for=192.0.2.%d", i))
		w := securityServe(s, r)
		want := 401
		if i == loginMaxFailures {
			want = 429
		}
		if w.Code != want {
			t.Fatalf("attempt %d got %d want %d", i, w.Code, want)
		}
	}
	var l loginSecurityState
	now := time.Now()
	for i := 0; i < loginMaxClients; i++ {
		finish, ok := l.begin(fmt.Sprint(i), now)
		if !ok {
			t.Fatal("early map rejection")
		}
		finish(false)
	}
	if _, ok := l.begin("overflow", now); ok || len(l.clients) > loginMaxClients {
		t.Fatal("unbounded client map")
	}
	finish, ok := l.begin("expired", now.Add(loginFailureWindow+time.Second))
	if !ok {
		t.Fatal("expired entries not pruned")
	}
	finish(true)
	if len(l.clients) != 0 {
		t.Fatal("success did not clear state")
	}
	var finishes []func(bool)
	for i := 0; i < loginMaxConcurrent; i++ {
		done, ok := l.begin(fmt.Sprint(i), now)
		if !ok {
			t.Fatal("early concurrency rejection")
		}
		finishes = append(finishes, done)
	}
	if _, ok := l.begin("extra", now); ok {
		t.Fatal("login concurrency not bounded")
	}
	for _, done := range finishes {
		done(true)
	}
	// A successful authentication clears the previous failed attempts.
	for i := 0; i < loginMaxFailures-1; i++ {
		done, ok := l.begin("success", now)
		if !ok {
			t.Fatal("unexpected rate limit")
		}
		done(false)
	}
	done, ok := l.begin("success", now)
	if !ok {
		t.Fatal("success slot unavailable")
	}
	done(true)
	if _, exists := l.clients["success"]; exists {
		t.Fatal("successful login retained failures")
	}
}

type securityDeadlineWriter struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (w *securityDeadlineWriter) SetReadDeadline(deadline time.Time) error {
	w.deadlines = append(w.deadlines, deadline)
	return nil
}

type securityTimeoutBody struct{}

func (securityTimeoutBody) Read([]byte) (int, error) { return 0, securityTimeoutError{} }
func (securityTimeoutBody) Close() error             { return nil }

type securityTimeoutError struct{}

func (securityTimeoutError) Error() string   { return "local read timed out" }
func (securityTimeoutError) Timeout() bool   { return true }
func (securityTimeoutError) Temporary() bool { return false }

func TestAdminSecurityBodyDeadline(t *testing.T) {
	s := securityTestServer(t)
	r := securityRequest(s, "POST", "/admin/api/login", "{}", false)
	r.Body = securityTimeoutBody{}
	w := &securityDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	s.handleLogin(w, r)
	if w.Code != 408 || len(w.deadlines) != 2 || w.deadlines[0].IsZero() || !w.deadlines[1].IsZero() {
		t.Fatalf("deadline result %d %+v", w.Code, w.deadlines)
	}
}

func TestAdminSecurityPersistenceFailures(t *testing.T) {
	s := securityTestServer(t)
	if _, err := s.pool.Add([]string{"test-token"}, "original", 0); err != nil {
		t.Fatal(err)
	}
	key, err := s.keys.Create("original")
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"tokens", "api_keys"} {
		for _, operation := range []string{"UPDATE", "DELETE", "INSERT"} {
			_, err = s.store.W.Exec(fmt.Sprintf("CREATE TRIGGER fail_%s_%s BEFORE %s ON %s BEGIN SELECT RAISE(ABORT,'local injected persistence failure'); END", table, operation, operation, table))
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct{ method, path, body string }{
		{"PATCH", "/admin/api/tokens/1", `{"name":"changed"}`},
		{"POST", "/admin/api/tokens/batch", `{"action":"disable","ids":[1]}`},
		{"POST", "/admin/api/tokens/batch", `{"action":"delete","ids":[1]}`},
		{"POST", "/admin/api/tokens", `{"tokens":"new-token"}`},
		{"POST", "/admin/api/keys", `{"name":"new"}`},
		{"PATCH", fmt.Sprintf("/admin/api/keys/%d", key.ID), `{"name":"changed"}`},
		{"DELETE", fmt.Sprintf("/admin/api/keys/%d", key.ID), ""},
	} {
		w := securityServe(s, securityRequest(s, tc.method, tc.path, tc.body, true))
		if w.Code != 500 || !strings.Contains(w.Body.String(), "persistence_error") {
			t.Fatalf("%s %s got %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
	if tok := s.pool.Get(1); tok == nil || tok.Name != "original" || !tok.Enabled {
		t.Fatalf("failed write leaked to memory: %+v", tok)
	}
	if keys := s.keys.List(); len(keys) != 1 || keys[0].Name != "original" {
		t.Fatalf("failed key writes leaked: %+v", keys)
	}
}

func TestAdminSecurityCRUDAndValidation(t *testing.T) {
	s := securityTestServer(t)
	for _, tc := range []struct {
		method, path, body string
		code               int
	}{
		{"POST", "/admin/api/tokens", `{"tokens":"one two","name":"tokens"}`, 200},
		{"PATCH", "/admin/api/tokens/1", `{"enabled":false}`, 200},
		{"POST", "/admin/api/tokens/batch", `{"ids":[1,1,2],"action":"enable"}`, 200},
		{"PATCH", "/admin/api/tokens/1", `{"status":"unexpected"}`, 400},
		{"PATCH", "/admin/api/tokens/1", `{"daily_limit":-1}`, 400},
		{"PATCH", "/admin/api/tokens/1", "{}", 400},
		{"POST", "/admin/api/keys", `{"name":"key"}`, 200},
		{"PATCH", "/admin/api/keys/1", `{"enabled":false}`, 200},
		{"PATCH", "/admin/api/keys/1", `{"enabled":false}{}`, 400},
		{"PATCH", "/admin/api/keys/1", "{}", 400},
		{"DELETE", "/admin/api/keys/1", "", 200},
		{"DELETE", "/admin/api/keys/1", "", 404},
	} {
		w := securityServe(s, securityRequest(s, tc.method, tc.path, tc.body, true))
		if w.Code != tc.code {
			t.Fatalf("%s %s %s got %d want %d: %s", tc.method, tc.path, tc.body, w.Code, tc.code, w.Body.String())
		}
	}
}

func TestAdminSecurityTokenCheckCAS(t *testing.T) {
	for _, mode := range []string{"stale", "db_error", "normal"} {
		t.Run(mode, func(t *testing.T) {
			s := securityTestServer(t)
			if _, err := s.pool.Add([]string{"local-token"}, "original", 0); err != nil {
				t.Fatal(err)
			}
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "stale" {
					name := "concurrent"
					if _, err := s.pool.UpdateChecked(1, pool.Patch{Name: &name}); err != nil {
						t.Error(err)
					}
				}
				w.WriteHeader(401)
				io.WriteString(w, `{"error":{"message":"local unauthorized"}}`)
			}))
			defer up.Close()
			s.cfg.UpstreamBase = up.URL
			s.up = upstream.New(s.cfg)
			if mode == "db_error" {
				if _, err := s.store.W.Exec("CREATE TRIGGER fail_check BEFORE UPDATE ON tokens BEGIN SELECT RAISE(ABORT,'injected'); END"); err != nil {
					t.Fatal(err)
				}
			}
			w := securityServe(s, securityRequest(s, "POST", "/admin/api/tokens/1/check", "", true))
			want := 200
			if mode == "stale" {
				want = 409
			}
			if mode == "db_error" {
				want = 500
			}
			if w.Code != want {
				t.Fatalf("got %d want %d %s", w.Code, want, w.Body.String())
			}
			wantStatus := pool.StatusActive
			if mode == "normal" {
				wantStatus = pool.StatusInvalid
			}
			if tok := s.pool.Get(1); tok.Status != wantStatus {
				t.Fatalf("status %s want %s", tok.Status, wantStatus)
			}
			// Exercise the same persistence error mapping for check-all, without a body.
			if mode == "db_error" {
				w = securityServe(s, securityRequest(s, "POST", "/admin/api/tokens/check-all", "", true))
				if w.Code != 500 {
					t.Fatalf("check-all: %d %s", w.Code, w.Body.String())
				}
			}
		})
	}
}
