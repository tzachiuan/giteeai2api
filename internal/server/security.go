package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	adminJSONLimit      int64 = 64 << 10
	tokenBatchJSONLimit int64 = 1 << 20
	loginJSONLimit      int64 = 8 << 10
	adminBodyTimeout          = 5 * time.Second
	loginFailureWindow        = 5 * time.Minute
	loginMaxFailures          = 8
	loginMaxClients           = 1024
	loginMaxConcurrent        = 8
)

type loginAttempt struct {
	failures, active int
	expires          time.Time
}

// Zero-value ready, per-server and bounded even for untrusted RemoteAddr values.
type loginSecurityState struct {
	mu      sync.Mutex
	active  int
	clients map[string]*loginAttempt
}

func loginClientIP(r *http.Request) string {
	// Forwarded/X-Forwarded-For are deliberately not trusted without a proxy allowlist.
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return "unknown"
}

func (l *loginSecurityState) begin(ip string, now time.Time) (func(bool), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.clients == nil {
		l.clients = make(map[string]*loginAttempt)
	}
	for key, item := range l.clients {
		if item.active == 0 && !now.Before(item.expires) {
			delete(l.clients, key)
		}
	}
	if l.active >= loginMaxConcurrent {
		return nil, false
	}
	item := l.clients[ip]
	if item == nil {
		// Reject rather than evict a still-live window: IP churn cannot reset limits.
		if len(l.clients) >= loginMaxClients {
			return nil, false
		}
		item = &loginAttempt{expires: now.Add(loginFailureWindow)}
		l.clients[ip] = item
	}
	if item.failures+item.active >= loginMaxFailures {
		return nil, false
	}
	item.active++
	l.active++
	return func(success bool) {
		l.mu.Lock()
		defer l.mu.Unlock()
		item.active--
		l.active--
		if success {
			item.failures = 0
		} else {
			item.failures++
		}
		if item.active == 0 && item.failures == 0 {
			delete(l.clients, ip)
		}
	}, true
}

func originURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	return u, err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

func (s *Server) secureAdminCookie(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	u, ok := originURL(s.cfg.PublicBaseURL)
	return ok && u.Scheme == "https"
}

func (s *Server) allowAdminOrigin(w http.ResponseWriter, r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		site := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
		if site != "cross-site" && site != "same-site" {
			return true
		}
	} else if len(origins) == 1 {
		u, ok := originURL(origins[0])
		if ok && u.Path == "" && u.RawPath == "" {
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			if u.Scheme == scheme && u.Host == r.Host {
				return true
			}
			if configured, valid := originURL(s.cfg.PublicBaseURL); valid && u.Scheme == configured.Scheme && u.Host == configured.Host {
				return true
			}
		}
	}
	writeErr(w, http.StatusForbidden, "permission_error", "invalid_origin", "管理写请求来源不受信任")
	return false
}

func readAdminBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	if r.ContentLength > limit {
		writeErr(w, 413, "invalid_request_error", "body_too_large", "请求体过大")
		return nil, false
	}
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(adminBodyTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		writeErr(w, 500, "server_error", "read_deadline", "无法设置请求读取期限")
		return nil, false
	}
	defer controller.SetReadDeadline(time.Time{})
	var body []byte
	var err error
	if r.Body != nil {
		defer r.Body.Close()
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	}
	if err != nil {
		var tooLarge *http.MaxBytesError
		var networkError net.Error
		switch {
		case errors.As(err, &tooLarge):
			writeErr(w, 413, "invalid_request_error", "body_too_large", "请求体过大")
		case errors.As(err, &networkError) && networkError.Timeout():
			writeErr(w, 408, "invalid_request_error", "read_timeout", "请求体读取超时")
		default:
			writeErr(w, 400, "invalid_request_error", "invalid_body", "无法读取请求体")
		}
		return nil, false
	}
	if len(body) > 0 {
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			writeErr(w, 415, "invalid_request_error", "unsupported_media_type", "非空管理请求体需要 application/json")
			return nil, false
		}
	}
	return body, true
}

func decodeAdminJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) bool {
	body, ok := readAdminBody(w, r, limit)
	if !ok {
		return false
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 || body[0] != '{' {
		writeErr(w, 400, "invalid_request_error", "invalid_json", "需要 JSON 对象")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeErr(w, 400, "invalid_request_error", "invalid_json", "无效的 JSON 请求字段")
		return false
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		writeErr(w, 400, "invalid_request_error", "invalid_json", "请求体只能包含一个 JSON 对象")
		return false
	}
	return true
}

// All management writes, including endpoints historically accepting no body, get
// the same Origin, media-type, byte and read-time protections.
func (s *Server) prepareAdminWrite(w http.ResponseWriter, r *http.Request, limit int64) bool {
	if !s.allowAdminOrigin(w, r) {
		return false
	}
	body, ok := readAdminBody(w, r, limit)
	if !ok {
		return false
	}
	if len(body) > 0 {
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
			writeErr(w, 400, "invalid_request_error", "invalid_json", "需要单个 JSON 对象")
			return false
		}
		// These endpoints historically require no payload; permit absent body or {}
		// but never silently ignore a supplied action/field.
		if r.Method == http.MethodDelete || strings.HasSuffix(r.URL.Path, "/check") || strings.HasSuffix(r.URL.Path, "/check-all") || strings.HasSuffix(r.URL.Path, "/logout") {
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&struct{}{}); err != nil {
				writeErr(w, 400, "invalid_request_error", "invalid_payload", "此操作不接受请求字段")
				return false
			}
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return true
}
