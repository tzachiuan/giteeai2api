package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"giteeai2api/internal/config"
	"giteeai2api/internal/pool"
)

type Client struct {
	cfg *config.Config
	hc  *http.Client
}

func New(cfg *config.Config) *Client {
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        1024,
		MaxIdleConnsPerHost: 512,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &Client{cfg: cfg, hc: &http.Client{Transport: tr, Timeout: cfg.UpstreamTimeout}}
}

// Error 上游错误，Out 决定令牌如何处置以及是否换令牌重试
type Error struct {
	Status  int
	Msg     string
	Out     pool.Outcome
	NoRetry bool // 请求可能已经执行时，禁止换令牌重放推理
}

func (e *Error) Error() string   { return fmt.Sprintf("upstream %d: %s", e.Status, e.Msg) }
func (e *Error) Retryable() bool { return !e.NoRetry && e.Out != pool.OutClient }

type GenParams struct {
	Model    string
	Prompt   string
	Negative string
	Width    int
	Height   int
	Steps    int
	Guidance *float64
	Seed     *int64
}

func (g GenParams) Body() []byte {
	m := map[string]any{
		"model":           g.Model,
		"prompt":          g.Prompt,
		"width":           g.Width,
		"height":          g.Height,
		"response_format": "b64_json",
	}
	if g.Steps > 0 {
		m["num_inference_steps"] = g.Steps
	}
	if g.Negative != "" {
		m["negative_prompt"] = g.Negative
	}
	if g.Guidance != nil {
		m["guidance_scale"] = *g.Guidance
	}
	if g.Seed != nil {
		m["seed"] = *g.Seed
	}
	b, _ := json.Marshal(m)
	return b
}

// SubmitGeneration submits exactly one inference attempt and returns its original
// HTTP 200 body. Parse/decode/download must happen after token accounting.
func (u *Client) SubmitGeneration(ctx context.Context, token string, body []byte) ([]byte, error) {
	return u.submit(ctx, token, "/images/generations", "application/json", body, MaxImageResponseBytes)
}

// Post is a compatibility wrapper. Any failure after HTTP 200 is non-replayable.
func (u *Client) Post(ctx context.Context, token, path, ctype string, body []byte) ([]byte, error) {
	raw, err := u.submit(ctx, token, path, ctype, body, MaxImageResponseBytes)
	if err != nil {
		return nil, err
	}
	result, err := ParseImageResult(raw)
	if err != nil {
		return nil, completedError(err.Error())
	}
	if result.URL != "" {
		return u.Download(ctx, result.URL)
	}
	return result.Data, nil
}

// submit never follows redirects or offers a replayable inference body.
func (u *Client) submit(ctx context.Context, token, path, ctype string, body []byte, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(u.cfg.UpstreamBase, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, &Error{Status: 400, Msg: "invalid upstream request URL", Out: pool.OutClient, NoRetry: true}
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Failover-Enabled", "false")
	hc := u.noRedirectClient()
	resp, err := hc.Do(req)
	if err != nil {
		e := netErr(ctx, err)
		e.NoRetry = true
		return nil, e
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK && resp.ContentLength > limit {
		return nil, completedError("upstream result exceeds size limit")
	}
	raw, readErr := readLimited(resp.Body, limit)
	if resp.StatusCode == http.StatusOK {
		if readErr != nil {
			return nil, completedError("cannot read upstream result: " + readErr.Error())
		}
		return raw, nil
	}
	e := classify(resp.StatusCode, raw)
	e.NoRetry = e.Out != pool.OutInvalid && e.Out != pool.OutQuota && e.Out != pool.OutRate
	// A partial 403 body does not establish a complete quota rejection.
	if readErr != nil && resp.StatusCode == http.StatusForbidden {
		e.NoRetry = true
	}
	return nil, e
}

func completedError(msg string) *Error {
	return &Error{Status: http.StatusBadGateway, Msg: msg, Out: pool.OutOK, NoRetry: true}
}

func (u *Client) noRedirectClient() *http.Client {
	hc := *u.hc
	hc.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return &hc
}

// Download is the legacy safe entry point; no upstream client, cookies or auth.
func (u *Client) Download(ctx context.Context, imageURL string) ([]byte, error) {
	data, err := SafeDownload(ctx, imageURL, MaxImageBytes)
	if err != nil {
		return nil, completedError(err.Error())
	}
	return data, nil
}

func (u *Client) Check(ctx context.Context, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(u.cfg.UpstreamBase, "/")+"/models", nil)
	if err != nil {
		return &Error{Status: 400, Msg: "invalid upstream URL", Out: pool.OutClient, NoRetry: true}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := u.noRedirectClient().Do(req)
	if err != nil {
		return netErr(ctx, err)
	}
	defer resp.Body.Close()
	raw, err := readLimited(resp.Body, 1<<20)
	if err != nil {
		return netErr(ctx, err)
	}
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	return classify(resp.StatusCode, raw)
}

func netErr(ctx context.Context, err error) *Error {
	if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
		return &Error{Status: 499, Msg: "client canceled", Out: pool.OutClient}
	}
	return &Error{Status: 502, Msg: err.Error(), Out: pool.OutTransient}
}

var quotaKeywords = []string{"quota", "额度", "余额", "insufficient", "balance", "次数", "daily", "每日", "今日", "用尽", "exhausted", "arrears", "欠费"}

func classify(status int, raw []byte) *Error {
	msg := extractMsg(raw)
	lower := strings.ToLower(msg)
	isQuota := false
	for _, k := range quotaKeywords {
		if strings.Contains(lower, k) {
			isQuota = true
			break
		}
	}
	e := &Error{Status: status, Msg: msg}
	switch {
	case status == 401:
		e.Out = pool.OutInvalid
	case status == 402 || (isQuota && (status == 403 || status == 429)):
		e.Out = pool.OutQuota
	case status == 429:
		e.Out = pool.OutRate
	case status == 403 || status >= 500:
		e.Out = pool.OutTransient
	default:
		e.Out = pool.OutClient
	}
	return e
}

func extractMsg(raw []byte) string {
	var v struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(raw, &v) == nil {
		var inner struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(v.Error, &inner) == nil && inner.Message != "" {
			return inner.Message
		}
		var s string
		if json.Unmarshal(v.Error, &s) == nil && s != "" {
			return s
		}
		if v.Message != "" {
			return v.Message
		}
	}
	return truncate(strings.TrimSpace(string(raw)), 300)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// UploadFile 异步接口 multipart 上传的文件
type UploadFile struct {
	Field       string // multipart 字段名，如 image / mask
	Filename    string
	ContentType string
	Data        []byte
}

// AsyncTask 异步任务信息
type AsyncTask struct {
	ID     string
	Status string
	Poll   string
	Cancel string
}

// SubmitAsyncEdit submits once; it never polls or downloads the accepted task.
func (u *Client) SubmitAsyncEdit(ctx context.Context, token string, fields map[string]string, files []UploadFile) (*AsyncTask, error) {
	bad := func(msg string) (*AsyncTask, error) {
		return nil, &Error{Status: 400, Msg: msg, Out: pool.OutClient, NoRetry: true}
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if strings.ContainsAny(k, "\r\n") {
			return bad("invalid multipart field")
		}
		if strings.TrimSpace(v) == "" {
			continue
		}
		if err := mw.WriteField(k, v); err != nil {
			return bad("cannot encode multipart field")
		}
	}
	for _, f := range files {
		field, name, ct := f.Field, f.Filename, f.ContentType
		if field == "" {
			field = "image"
		}
		if name == "" {
			name = field
		}
		if ct == "" {
			ct = "application/octet-stream"
		}
		if strings.ContainsAny(field+name+ct, "\r\n") {
			return bad("invalid multipart file metadata")
		}
		if _, _, err := mime.ParseMediaType(ct); err != nil {
			return bad("invalid multipart content type")
		}
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": field, "filename": name}))
		h.Set("Content-Type", ct)
		pw, err := mw.CreatePart(h)
		if err != nil {
			return bad("cannot encode multipart file")
		}
		if _, err = pw.Write(f.Data); err != nil {
			return bad("cannot encode multipart file")
		}
	}
	if err := mw.Close(); err != nil {
		return bad("cannot finish multipart request")
	}
	raw, err := u.submit(ctx, token, "/async/images/edits", mw.FormDataContentType(), buf.Bytes(), 8<<20)
	if err != nil {
		return nil, err
	}
	var t struct {
		TaskID string `json:"task_id"`
		Status string `json:"status"`
		URLs   struct {
			Get    string `json:"get"`
			Cancel string `json:"cancel"`
		} `json:"urls"`
	}
	if err := json.Unmarshal(raw, &t); err != nil || strings.TrimSpace(t.TaskID) == "" || t.URLs.Get == "" {
		return nil, completedError("invalid async task response")
	}
	poll, err := u.pollURL(t.URLs.Get)
	if err != nil {
		return nil, completedError("untrusted async poll URL")
	}
	cancelURL := ""
	if t.URLs.Cancel != "" {
		cancelURL, err = u.pollURL(t.URLs.Cancel)
		if err != nil {
			return nil, completedError("untrusted async cancel URL")
		}
	}
	return &AsyncTask{ID: t.TaskID, Status: t.Status, Poll: poll, Cancel: cancelURL}, nil
}

// pollURL allows relative URLs, but credentials may only go to the configured
// upstream origin (scheme, hostname and effective port), never userinfo/fragments.
func (u *Client) pollURL(raw string) (string, error) {
	base, err := url.Parse(strings.TrimRight(u.cfg.UpstreamBase, "/") + "/")
	if err != nil || !validOriginURL(base) {
		return "", errors.New("invalid upstream origin")
	}
	ref, err := url.Parse(raw)
	if err != nil || strings.TrimSpace(raw) == "" || ref.User != nil || ref.Fragment != "" || ref.Opaque != "" {
		return "", errors.New("invalid poll URL")
	}
	resolved := base.ResolveReference(ref)
	if !validOriginURL(resolved) || !strings.EqualFold(base.Scheme, resolved.Scheme) || !strings.EqualFold(base.Hostname(), resolved.Hostname()) || effectivePort(base) != effectivePort(resolved) {
		return "", errors.New("poll URL origin mismatch")
	}
	return resolved.String(), nil
}
func validOriginURL(u *url.URL) bool {
	return u != nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.Opaque == "" && u.Fragment == ""
}
func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// WaitAsyncImage retries only transient GET failures on this same accepted task.
// Three consecutive failed GETs exhaust the retry budget; no POST occurs here.
func (u *Client) WaitAsyncImage(ctx context.Context, token, pollURL string, interval time.Duration) (string, error) {
	target, err := u.pollURL(pollURL)
	if err != nil {
		return "", completedError("untrusted async poll URL")
	}
	if interval <= 0 {
		interval = 5 * time.Second
	}
	failures := 0
	hc := u.noRedirectClient()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return "", completedError("invalid async poll request")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, doErr := hc.Do(req)
		var raw []byte
		status := 0
		if doErr == nil {
			status = resp.StatusCode
			raw, doErr = readLimited(resp.Body, 1<<20)
			resp.Body.Close()
		}
		if doErr != nil || status == http.StatusTooManyRequests || status >= 500 {
			failures++
			if ctx.Err() != nil {
				e := netErr(ctx, ctx.Err())
				e.NoRetry = true
				return "", e
			}
			if failures >= 3 {
				return "", completedError("async poll transient retry budget exhausted")
			}
			if err := waitInterval(ctx, interval); err != nil {
				return "", err
			}
			continue
		}
		if status != http.StatusOK {
			e := classify(status, raw)
			e.NoRetry = true
			return "", e
		}
		var t struct {
			Status string `json:"status"`
			Output struct {
				FileURL string `json:"file_url"`
			} `json:"output"`
		}
		if err := json.Unmarshal(raw, &t); err != nil {
			return "", completedError("invalid async poll JSON")
		}
		switch t.Status {
		case "success":
			if t.Output.FileURL == "" {
				return "", completedError("async task succeeded without file_url")
			}
			// The returned URL is untrusted: the caller must use SafeDownload.
			return t.Output.FileURL, nil
		case "failure", "cancelled", "canceled":
			return "", completedError("async task " + t.Status)
		case "pending", "waiting", "queued", "running", "processing", "submitted", "created", "in_progress":
			failures = 0
		default:
			return "", completedError("unknown async task status")
		}
		if err := waitInterval(ctx, interval); err != nil {
			return "", err
		}
	}
}

func waitInterval(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		e := netErr(ctx, ctx.Err())
		e.NoRetry = true
		return e
	case <-timer.C:
		return nil
	}
}
