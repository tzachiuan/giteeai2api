package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"giteeai2api/internal/config"
)

// Only tests replace the production safe downloader. No external origin, redirect,
// credential, or unbounded response can pass through this fixture.
func localFixtureDownloader(up *httptest.Server) func(context.Context, string, int64) ([]byte, error) {
	origin, _ := url.Parse(up.URL)
	client := &http.Client{Transport: up.Client().Transport, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("fixture redirects forbidden") }}
	return func(ctx context.Context, raw string, limit int64) ([]byte, error) {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != origin.Scheme || u.Host != origin.Host || u.User != nil || u.Fragment != "" {
			return nil, errors.New("fixture origin mismatch")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("fixture download status %d", resp.StatusCode)
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		if err != nil {
			return nil, err
		}
		if int64(len(b)) > limit {
			return nil, errors.New("fixture image limit exceeded")
		}
		return b, nil
	}
}

func generationRequest(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+upscaleTestKey)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func assertAcceptedAccounting(t *testing.T, s *Server, want int) {
	t.Helper()
	used, success, failed := 0, int64(0), int64(0)
	for _, token := range s.pool.List() {
		used += token.UsedToday
		success += token.SuccessTotal
		failed += token.FailTotal
		if token.Inflight != 0 {
			t.Errorf("token inflight leaked: %d", token.Inflight)
		}
	}
	if used != want || success != int64(want) || failed != 0 {
		t.Errorf("accepted accounting used=%d success=%d failed=%d want=%d", used, success, failed, want)
	}
	if len(s.imageRequests) != 0 || len(s.imageExecutions) != 0 {
		t.Error("image request/execution slot leaked")
	}
}

func TestGenerationAcceptedFailuresNeverResubmit(t *testing.T) {
	valid := makePNG(16, 12)
	for _, tc := range []struct {
		name     string
		body     []byte
		download bool
	}{
		{"bad_json", []byte("{"), false},
		{"bad_base64", []byte(`{"data":[{"b64_json":"%%%"}]}`), false},
		{"bad_image", upscaleResponseJSON(t, []byte("not an image")), false},
		{"truncated_image", upscaleResponseJSON(t, valid[:len(valid)/2]), false},
		{"oversize_side", upscaleResponseJSON(t, upscalePNGHeader(2049, 8)), false},
		{"download_failure", []byte(`{"data":[{"url":"https://example.invalid/result.png"}]}`), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, downloads atomic.Int32
			s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) { posts.Add(1); w.Write(tc.body) }, nil)
			if tc.download {
				s.downloadImage = func(context.Context, string, int64) ([]byte, error) {
					downloads.Add(1)
					return nil, errors.New("synthetic download failure")
				}
			}
			rr := serveUpscale(s, generationRequest(`{"prompt":"local regression"}`))
			assertUpscaleError(t, rr, 502, "upstream_error")
			if posts.Load() != 1 {
				t.Errorf("accepted inference replayed: %d POSTs", posts.Load())
			}
			if tc.download && downloads.Load() != 2 {
				t.Errorf("bounded download retries=%d want=2", downloads.Load())
			}
			assertAcceptedAccounting(t, s, 1)
		})
	}
}

func TestGenerationCacheFailureNeverResubmits(t *testing.T) {
	body := upscaleResponseJSON(t, makePNG(16, 12))
	var posts atomic.Int32
	s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) { posts.Add(1); w.Write(body) }, nil)
	s.cfg.DataDir = filepath.Join(t.TempDir(), "missing-parent")
	rr := serveUpscale(s, generationRequest(`{"prompt":"local cache failure","response_format":"url"}`))
	assertUpscaleError(t, rr, 500, "")
	if posts.Load() != 1 {
		t.Errorf("cache failure replayed %d POSTs", posts.Load())
	}
	assertAcceptedAccounting(t, s, 1)
}

func TestGenerationExplicitRejectionCanFailover(t *testing.T) {
	for _, status := range []int{401, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var posts atomic.Int32
			body := upscaleResponseJSON(t, makePNG(16, 12))
			s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				if posts.Add(1) == 1 {
					w.WriteHeader(status)
					w.Write([]byte(`{"error":{"message":"token rejected"}}`))
					return
				}
				w.Write(body)
			}, nil)
			rr := serveUpscale(s, generationRequest(`{"prompt":"local failover"}`))
			if rr.Code != 200 {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			if posts.Load() != 2 {
				t.Errorf("POSTs=%d", posts.Load())
			}
			used, success, failed := 0, int64(0), int64(0)
			for _, token := range s.pool.List() {
				used += token.UsedToday
				success += token.SuccessTotal
				failed += token.FailTotal
			}
			if used != 1 || success != 1 || failed != 1 {
				t.Errorf("used=%d success=%d failed=%d", used, success, failed)
			}
		})
	}
}

func TestGenerationEachItemReportsActualSize(t *testing.T) {
	bodies := [][]byte{upscaleResponseJSON(t, makePNG(16, 12)), upscaleResponseJSON(t, makePNG(9, 7))}
	var posts atomic.Int32
	s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) { w.Write(bodies[int(posts.Add(1))-1]) }, nil)
	rr := serveUpscale(s, generationRequest(`{"prompt":"local sizes","n":2,"size":"512x512"}`))
	if rr.Code != 200 {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var body struct {
		Size string
		Data []struct{ Size string }
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Data) != 2 {
		t.Fatalf("items=%d", len(body.Data))
	}
	seen := map[string]bool{}
	for _, item := range body.Data {
		seen[item.Size] = true
	}
	if !seen["16x12"] || !seen["9x7"] || body.Size != body.Data[0].Size {
		t.Errorf("actual dimensions missing: %+v", body)
	}
	assertAcceptedAccounting(t, s, 2)
}

func TestAsyncAcceptedTaskNeverResubmits(t *testing.T) {
	for _, mode := range []string{"transient_poll", "permanent_poll", "download_failure", "bad_submit_json"} {
		t.Run(mode, func(t *testing.T) {
			var submits, polls atomic.Int32
			var mu sync.Mutex
			token := ""
			output := makePNG(18, 10)
			s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/async/images/edits":
					submits.Add(1)
					mu.Lock()
					token = r.Header.Get("Authorization")
					mu.Unlock()
					if mode == "bad_submit_json" {
						w.Write([]byte("{"))
						return
					}
					fmt.Fprintf(w, `{"task_id":"one-task","urls":{"get":"http://%s/v1/task/one-task"}}`, r.Host)
				case "/v1/task/one-task":
					n := polls.Add(1)
					mu.Lock()
					same := token == r.Header.Get("Authorization")
					mu.Unlock()
					if !same {
						t.Error("poll changed token")
					}
					if mode == "permanent_poll" {
						w.Write([]byte(`{"status":"failed","error":"synthetic failure"}`))
						return
					}
					if mode == "transient_poll" && n == 1 {
						http.Error(w, "temporary", 503)
						return
					}
					fmt.Fprintf(w, `{"status":"success","output":{"file_url":"http://%s/files/one.png"}}`, r.Host)
				case "/files/one.png":
					w.Write(output)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}, func(cfg *config.Config) { cfg.AsyncTaskTimeout = time.Second; cfg.AsyncPollInterval = time.Millisecond })
			if mode == "download_failure" {
				s.downloadImage = func(context.Context, string, int64) ([]byte, error) {
					return nil, errors.New("synthetic download failure")
				}
			}
			req := upscaleRequest(t, "/v1/images/edits", url.Values{"model": {"Qwen-Image-Edit-2511"}, "prompt": {"local edit"}}, upscaleFile(makePNG(8, 6)))
			rr := serveUpscale(s, req)
			if mode == "transient_poll" {
				if rr.Code != 200 {
					t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
				}
				if polls.Load() != 2 {
					t.Errorf("polls=%d", polls.Load())
				}
			} else {
				assertUpscaleError(t, rr, 502, "upstream_error")
			}
			if submits.Load() != 1 {
				t.Errorf("accepted task replayed %d POSTs", submits.Load())
			}
			assertAcceptedAccounting(t, s, 1)
		})
	}
}

func TestAsyncSubmitRejectionCanFailoverAndSniffsInput(t *testing.T) {
	for _, status := range []int{401, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var submits, polls atomic.Int32
			output := makePNG(8, 6)
			s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/async/images/edits":
					if submits.Add(1) == 1 {
						w.WriteHeader(status)
						w.Write([]byte(`{"error":{"message":"token rejected"}}`))
						return
					}
					if err := r.ParseMultipartForm(1 << 20); err != nil {
						t.Error(err)
						w.WriteHeader(400)
						return
					}
					defer r.MultipartForm.RemoveAll()
					if ct := r.MultipartForm.File["image"][0].Header.Get("Content-Type"); ct != "image/png" {
						t.Errorf("input not sniffed: %q", ct)
					}
					fmt.Fprintf(w, `{"task_id":"accepted","urls":{"get":"http://%s/v1/task/accepted"}}`, r.Host)
				case "/v1/task/accepted":
					polls.Add(1)
					fmt.Fprintf(w, `{"status":"success","output":{"file_url":"http://%s/files/accepted.png"}}`, r.Host)
				case "/files/accepted.png":
					w.Write(output)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}, nil)
			file := upscaleFile(output)
			file.contentType = "application/x-fake-image"
			file.filename = "pretend.jpg"
			rr := serveUpscale(s, upscaleRequest(t, "/v1/images/edits", url.Values{"model": {"Qwen-Image-Edit-2511"}, "prompt": {"local sniff"}}, file))
			if rr.Code != 200 {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			if submits.Load() != 2 || polls.Load() != 1 {
				t.Errorf("submits=%d polls=%d", submits.Load(), polls.Load())
			}
			used, success, failed := 0, int64(0), int64(0)
			for _, token := range s.pool.List() {
				used += token.UsedToday
				success += token.SuccessTotal
				failed += token.FailTotal
				if token.Inflight != 0 {
					t.Error("inflight leaked")
				}
			}
			if used != 1 || success != 1 || failed != 1 {
				t.Errorf("used=%d success=%d failed=%d", used, success, failed)
			}
		})
	}
}

func TestLocalFixtureDownloaderRejectsOutsideOrigin(t *testing.T) {
	var outsideCalls atomic.Int32
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { outsideCalls.Add(1) }))
	defer outside.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, outside.URL, http.StatusFound)
			return
		}
		w.Write([]byte("12345"))
	}))
	defer up.Close()
	download := localFixtureDownloader(up)
	for _, raw := range []string{outside.URL, up.URL + "/redirect", up.URL + "/#fragment", strings.Replace(up.URL, "http://", "http://user:pass@", 1)} {
		if _, err := download(context.Background(), raw, 8); err == nil {
			t.Errorf("unsafe fixture URL accepted: %s", raw)
		}
	}
	if outsideCalls.Load() != 0 {
		t.Errorf("outside fixture reached %d times", outsideCalls.Load())
	}
	if _, err := download(context.Background(), up.URL, 4); err == nil {
		t.Error("limit+1 not enforced")
	}
	if b, err := download(context.Background(), up.URL, 5); err != nil || string(b) != "12345" {
		t.Errorf("exact limit failed: %q %v", b, err)
	}
}

func TestImageExecutionCancellationReleasesSlots(t *testing.T) {
	s, _ := newUpscaleTestServer(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream") }, nil)
	if cap(s.imageExecutions) != 2 || cap(s.imageRequests) != 2 {
		t.Fatal("expected two request/execution slots")
	}
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{}, 2)
	done := make(chan []result, 1)
	var calls atomic.Int32
	call := func(ctx context.Context) ([]byte, int64, int, error) {
		calls.Add(1)
		entered <- struct{}{}
		<-ctx.Done()
		return nil, 0, 0, ctx.Err()
	}
	go func() { done <- s.runImageJobs(ctx, &ImageReq{N: 8, OutputFormat: "png"}, logMeta{}, call, nil) }()
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("execution did not enter")
		}
	}
	cancel()
	select {
	case results := <-done:
		for _, rs := range results {
			if !errors.Is(rs.err, context.Canceled) {
				t.Errorf("err=%v", rs.err)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancellation did not finish")
	}
	if calls.Load() != 2 {
		t.Errorf("queued canceled jobs executed: %d", calls.Load())
	}
	if len(s.imageExecutions) != 0 {
		t.Error("execution slot leaked")
	}
}
