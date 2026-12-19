package upstream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"giteeai2api/internal/config"
	"giteeai2api/internal/pool"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mockUpscaleClient(rt http.RoundTripper) *Client {
	return &Client{cfg: &config.Config{UpstreamBase: "https://mock-upstream.invalid/v1"}, hc: &http.Client{Transport: rt}}
}

func mockUpload() UploadFile {
	return UploadFile{Field: "ignored-field", Filename: "image.png", ContentType: "image/png", Data: []byte("test-image")}
}

func mockResponse(status int, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: body, ContentLength: -1}
}

func TestSubmitUpscaleMultipartAndRawResult(t *testing.T) {
	var posts, downloads atomic.Int32
	raw := " {\"data\":[{\"url\":\"http://127.0.0.1/should-not-download\"}],\"custom\":true} \n"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			downloads.Add(1)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		posts.Add(1)
		if r.URL.Path != "/v1/images/upscaling" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer mock-token" || r.Header.Get("X-Failover-Enabled") != "false" {
			t.Errorf("unexpected upstream headers")
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse multipart: %v", err)
			w.WriteHeader(400)
			return
		}
		defer r.MultipartForm.RemoveAll()
		if r.FormValue("model") != "Real-ESRGAN" || r.FormValue("response_format") != "url" || len(r.MultipartForm.Value) != 2 {
			t.Errorf("unexpected fields: %#v", r.MultipartForm.Value)
		}
		if len(r.MultipartForm.File) != 1 || len(r.MultipartForm.File["image"]) != 1 {
			t.Errorf("expected one image file, got %#v", r.MultipartForm.File)
			w.WriteHeader(400)
			return
		}
		f, h, err := r.FormFile("image")
		if err != nil {
			t.Errorf("form file: %v", err)
			return
		}
		defer f.Close()
		data, _ := io.ReadAll(f)
		if !bytes.Equal(data, mockUpload().Data) || h.Filename != "image.png" || h.Header.Get("Content-Type") != "image/png" {
			t.Errorf("image file mismatch")
		}
		io.WriteString(w, raw)
	}))
	defer ts.Close()
	u := New(&config.Config{UpstreamBase: ts.URL + "/v1/", UpstreamTimeout: time.Second})
	got, err := u.SubmitUpscale(context.Background(), "mock-token", "Real-ESRGAN", mockUpload())
	if err != nil || string(got) != raw {
		t.Fatalf("got %q, %v; want original JSON", got, err)
	}
	if posts.Load() != 1 || downloads.Load() != 0 {
		t.Fatalf("posts = %d; downloads = %d", posts.Load(), downloads.Load())
	}
}

func TestSubmitUpscaleDoesNotParseHTTP200(t *testing.T) {
	u := mockUpscaleClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.GetBody != nil {
			t.Error("request body must not permit replay")
		}
		return mockResponse(200, io.NopCloser(strings.NewReader("not JSON"))), nil
	}))
	raw, err := u.SubmitUpscale(context.Background(), "mock-token", "Real-ESRGAN", mockUpload())
	if err != nil || string(raw) != "not JSON" {
		t.Fatalf("raw = %q; error = %v", raw, err)
	}
}

func TestSubmitUpscaleStatusClassification(t *testing.T) {
	for _, tc := range []struct {
		status int
		msg    string
		out    pool.Outcome
		retry  bool
	}{
		{401, "invalid token", pool.OutInvalid, true},
		{402, "payment required", pool.OutQuota, true},
		{429, "rate limit", pool.OutRate, true},
		{429, "quota exhausted", pool.OutQuota, true},
		{400, "bad image", pool.OutClient, false},
		{403, "forbidden", pool.OutTransient, false},
		{403, "quota exhausted", pool.OutQuota, true},
		{500, "internal failure", pool.OutTransient, false},
		{502, "gateway failure", pool.OutTransient, false},
		{503, "unavailable", pool.OutTransient, false},
		{504, "timeout", pool.OutTransient, false},
	} {
		t.Run(tc.msg, func(t *testing.T) {
			calls := 0
			u := mockUpscaleClient(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				calls++
				return mockResponse(tc.status, io.NopCloser(strings.NewReader(tc.msg))), nil
			}))
			_, err := u.SubmitUpscale(context.Background(), "mock-token", "Real-ESRGAN", mockUpload())
			var ue *Error
			if !errors.As(err, &ue) || ue.Status != tc.status || ue.Out != tc.out || ue.Retryable() != tc.retry {
				t.Fatalf("error = %#v; want status=%d out=%d retry=%v", err, tc.status, tc.out, tc.retry)
			}
			if calls != 1 {
				t.Fatalf("inference attempts = %d", calls)
			}
		})
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (failingReader) Close() error             { return nil }

func TestSubmitUpscaleTransportErrorsNeverRetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		cancel bool
		out    pool.Outcome
	}{
		{"transport", errors.New("connection reset"), false, pool.OutTransient},
		{"timeout", context.DeadlineExceeded, false, pool.OutTransient},
		{"cancel", context.Canceled, true, pool.OutClient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			u := mockUpscaleClient(roundTripFunc(func(_ *http.Request) (*http.Response, error) { return nil, tc.err }))
			_, err := u.SubmitUpscale(ctx, "mock-token", "Real-ESRGAN", mockUpload())
			var ue *Error
			if !errors.As(err, &ue) || !ue.NoRetry || ue.Retryable() || ue.Out != tc.out {
				t.Fatalf("error = %#v", err)
			}
		})
	}
}

func TestSubmitUpscaleReadFailureCountsUpstreamSuccess(t *testing.T) {
	u := mockUpscaleClient(roundTripFunc(func(_ *http.Request) (*http.Response, error) { return mockResponse(200, failingReader{}), nil }))
	_, err := u.SubmitUpscale(context.Background(), "mock-token", "Real-ESRGAN", mockUpload())
	var ue *Error
	if !errors.As(err, &ue) || ue.Out != pool.OutOK || !ue.NoRetry || ue.Retryable() {
		t.Fatalf("error = %#v; must preserve charged success without retry", err)
	}
}

func TestSubmitUpscaleRejectsOversizedContentLength(t *testing.T) {
	u := mockUpscaleClient(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		r := mockResponse(200, failingReader{})
		r.ContentLength = MaxUpscaleResponseBytes + 1
		return r, nil
	}))
	_, err := u.SubmitUpscale(context.Background(), "mock-token", "Real-ESRGAN", mockUpload())
	var ue *Error
	if !errors.As(err, &ue) || ue.Out != pool.OutOK || ue.Retryable() || !strings.Contains(ue.Msg, "size limit") {
		t.Fatalf("error = %#v", err)
	}
}

func TestSubmitUpscaleDoesNotFollowRedirects(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		calls := 0
		u := mockUpscaleClient(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			calls++
			r := mockResponse(status, io.NopCloser(strings.NewReader("redirect")))
			r.Header.Set("Location", "https://other.invalid/replay")
			return r, nil
		}))
		_, err := u.SubmitUpscale(context.Background(), "mock-token", "Real-ESRGAN", mockUpload())
		var ue *Error
		if !errors.As(err, &ue) || ue.Status != status || ue.Retryable() || calls != 1 {
			t.Fatalf("HTTP %d: error = %#v, attempts = %d", status, err, calls)
		}
	}
}

func TestSubmitUpscaleValidatesMultipartMetadataBeforeRequest(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		file        UploadFile
	}{
		{"empty model", "", mockUpload()},
		{"empty image", "Real-ESRGAN", UploadFile{}},
		{"filename injection", "Real-ESRGAN", UploadFile{Filename: "image\r\nInjected: yes", Data: []byte("image")}},
		{"type injection", "Real-ESRGAN", UploadFile{ContentType: "image/png\r\nInjected: yes", Data: []byte("image")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := mockUpscaleClient(roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				t.Fatal("unexpected request")
				return nil, errors.New("unexpected")
			}))
			_, err := u.SubmitUpscale(context.Background(), "mock-token", tc.model, tc.file)
			var ue *Error
			if !errors.As(err, &ue) || ue.Out != pool.OutClient || ue.Retryable() {
				t.Fatalf("error = %#v", err)
			}
		})
	}
}

func TestParseUpscaleResult(t *testing.T) {
	for _, tc := range []struct {
		name, raw, data, url string
		wantErr              bool
	}{
		{name: "base64", raw: `{"data":[{"b64_json":"aW1hZ2U="}]}`, data: "image"},
		{name: "url", raw: `{"data":[{"url":"https://cdn.example/image?signature=mock"}]}`, url: "https://cdn.example/image?signature=mock"},
		{name: "unknown fields", raw: `{"created":1,"data":[{"b64_json":"aW1hZ2U=","revised_prompt":"ok"}]}`, data: "image"},
		{name: "bad JSON", raw: `{`, wantErr: true},
		{name: "missing data", raw: `{}`, wantErr: true},
		{name: "null data", raw: `{"data":null}`, wantErr: true},
		{name: "no image", raw: `{"data":[]}`, wantErr: true},
		{name: "two images", raw: `{"data":[{"url":"https://a.example"},{"url":"https://b.example"}]}`, wantErr: true},
		{name: "null item", raw: `{"data":[null]}`, wantErr: true},
		{name: "no result", raw: `{"data":[{}]}`, wantErr: true},
		{name: "both representations", raw: `{"data":[{"b64_json":"aW1hZ2U=","url":"https://cdn.example/a"}]}`, wantErr: true},
		{name: "both keys even when empty", raw: `{"data":[{"b64_json":"","url":"https://cdn.example/a"}]}`, wantErr: true},
		{name: "both keys with null", raw: `{"data":[{"b64_json":null,"url":"https://cdn.example/a"}]}`, wantErr: true},
		{name: "bad base64", raw: `{"data":[{"b64_json":"!!!!"}]}`, wantErr: true},
		{name: "noncanonical base64", raw: `{"data":[{"b64_json":"Zh=="}]}`, wantErr: true},
		{name: "base64 newline", raw: `{"data":[{"b64_json":"aW1h\nZ2U="}]}`, wantErr: true},
		{name: "empty image", raw: `{"data":[{"b64_json":""}]}`, wantErr: true},
		{name: "null image", raw: `{"data":[{"b64_json":null}]}`, wantErr: true},
		{name: "number image", raw: `{"data":[{"b64_json":1}]}`, wantErr: true},
		{name: "empty URL", raw: `{"data":[{"url":""}]}`, wantErr: true},
		{name: "number URL", raw: `{"data":[{"url":2}]}`, wantErr: true},
		{name: "local URL", raw: `{"data":[{"url":"http://127.0.0.1/a"}]}`, wantErr: true},
		{name: "credential URL", raw: `{"data":[{"url":"https://user:pass@cdn.example/a"}]}`, wantErr: true},
		{name: "other URL scheme", raw: `{"data":[{"url":"file:///image.png"}]}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseUpscaleResult([]byte(tc.raw))
			if (err != nil) != tc.wantErr || string(got.Data) != tc.data || got.URL != tc.url {
				t.Fatalf("result = %#v; error = %v", got, err)
			}
		})
	}
}

func TestParseUpscaleResultImageSizeBoundary(t *testing.T) {
	if MaxUpscaleImageBytes != 80<<20 || MaxUpscaleResponseBytes != 112<<20 {
		t.Fatal("unexpected production limits")
	}
	for _, tc := range []struct {
		name, encoded string
		limit         int
		wantErr       bool
	}{
		{"exact", "aW1hZ2U=", 5, false},
		{"decoded overflow same encoded length", "aW1hZ2Vz", 5, true},
		{"encoded overflow", "aW1hZ2Vz", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseUpscaleResult([]byte(`{"data":[{"b64_json":"`+tc.encoded+`"}]}`), tc.limit)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestReadLimitedDetectsLimitPlusOne(t *testing.T) {
	for _, tc := range []struct {
		body    string
		limit   int64
		wantErr bool
	}{
		{"12345", 5, false}, {"123456", 5, true}, {"1234567", 5, true},
	} {
		got, err := readLimited(strings.NewReader(tc.body), tc.limit)
		if (err != nil) != tc.wantErr || (!tc.wantErr && string(got) != tc.body) {
			t.Fatalf("got %q, %v", got, err)
		}
	}
	if _, err := readLimited(failingReader{}, 5); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("error = %v", err)
	}
}

func TestErrorNoRetryPreservesExistingDefaults(t *testing.T) {
	for _, out := range []pool.Outcome{pool.OutOK, pool.OutInvalid, pool.OutQuota, pool.OutRate, pool.OutTransient, pool.OutClient} {
		e := &Error{Out: out}
		if e.Retryable() != (out != pool.OutClient) {
			t.Fatalf("changed retry default for %d", out)
		}
		e.NoRetry = true
		if e.Retryable() {
			t.Fatalf("NoRetry ignored for %d", out)
		}
	}
}
