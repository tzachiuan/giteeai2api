package upstream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"giteeai2api/internal/pool"
)

func TestSubmitGenerationRawNoPostprocessing(t *testing.T) {
	for _, raw := range []string{"not JSON", `{"data":[{"url":"http://127.0.0.1/private"}]}`} {
		calls := 0
		u := mockUpscaleClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.Method != "POST" || r.URL.Path != "/v1/images/generations" || r.GetBody != nil {
				t.Error("unexpected or replayable request")
			}
			if r.Header.Get("X-Failover-Enabled") != "false" || r.Header.Get("Authorization") != "Bearer test" {
				t.Error("unsafe headers")
			}
			return mockResponse(200, io.NopCloser(strings.NewReader(raw))), nil
		}))
		got, err := u.SubmitGeneration(context.Background(), "test", GenParams{Model: "image"}.Body())
		if err != nil || string(got) != raw || calls != 1 {
			t.Fatalf("got %q, %v; calls=%d", got, err, calls)
		}
	}
}

func TestAllSubmissionStagesNoReplayOnAmbiguity(t *testing.T) {
	submissions := map[string]func(*Client) error{
		"generation": func(u *Client) error {
			_, err := u.SubmitGeneration(context.Background(), "test", []byte("{}"))
			return err
		},
		"async": func(u *Client) error {
			_, err := u.SubmitAsyncEdit(context.Background(), "test", map[string]string{"model": "edit"}, []UploadFile{mockUpload()})
			return err
		},
		"upscale": func(u *Client) error {
			_, err := u.SubmitUpscale(context.Background(), "test", "Real-ESRGAN", mockUpload())
			return err
		},
	}
	for name, submit := range submissions {
		for _, mode := range []string{"transport", "500", "200-read", "redirect"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				calls := 0
				u := mockUpscaleClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					if r.GetBody != nil {
						t.Error("POST body is replayable")
					}
					switch mode {
					case "transport":
						return nil, io.ErrUnexpectedEOF
					case "500":
						return mockResponse(500, io.NopCloser(strings.NewReader("ambiguous"))), nil
					case "200-read":
						return mockResponse(200, failingReader{}), nil
					default:
						r := mockResponse(307, io.NopCloser(strings.NewReader("redirect")))
						r.Header.Set("Location", "https://attacker.invalid")
						return r, nil
					}
				}))
				err := submit(u)
				var ue *Error
				if !errors.As(err, &ue) || !ue.NoRetry || ue.Retryable() || calls != 1 {
					t.Fatalf("err=%#v calls=%d", err, calls)
				}
				if mode == "200-read" && ue.Out != pool.OutOK {
					t.Fatalf("200 read failure lost success outcome: %#v", ue)
				}
			})
		}
	}
}

func TestGenerationAndAsyncExplicitRejections(t *testing.T) {
	for _, status := range []int{401, 402, 403, 429, 500} {
		for _, async := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/async=%v", status, async), func(t *testing.T) {
				u := mockUpscaleClient(roundTripFunc(func(*http.Request) (*http.Response, error) {
					return mockResponse(status, io.NopCloser(strings.NewReader("quota exhausted"))), nil
				}))
				var err error
				if async {
					_, err = u.SubmitAsyncEdit(context.Background(), "test", nil, nil)
				} else {
					_, err = u.SubmitGeneration(context.Background(), "test", nil)
				}
				var ue *Error
				if !errors.As(err, &ue) || ue.Retryable() != (status != 500) {
					t.Fatalf("err=%#v", err)
				}
			})
		}
	}
}

func TestPostCompatibilityFailuresAreCompleted(t *testing.T) {
	for _, raw := range []string{"bad JSON", `{"data":[{"b64_json":"!"}]}`, `{"data":[{"url":"http://127.0.0.1/blocked"}]}`} {
		calls := 0
		u := mockUpscaleClient(roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return mockResponse(200, io.NopCloser(strings.NewReader(raw))), nil
		}))
		_, err := u.Post(context.Background(), "test", "/images/generations", "application/json", nil)
		var ue *Error
		if !errors.As(err, &ue) || ue.Out != pool.OutOK || !ue.NoRetry || calls != 1 {
			t.Fatalf("err=%#v calls=%d", err, calls)
		}
	}
}

func TestAsyncAcceptValidationNeverReplays(t *testing.T) {
	for _, raw := range []string{"{", `{"task_id":"id","urls":{"get":"https://attacker.invalid/task"}}`, `{"task_id":"id","urls":{"get":"https://user@mock-upstream.invalid/task"}}`} {
		calls := 0
		u := mockUpscaleClient(roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return mockResponse(200, io.NopCloser(strings.NewReader(raw))), nil
		}))
		_, err := u.SubmitAsyncEdit(context.Background(), "test", nil, nil)
		var ue *Error
		if !errors.As(err, &ue) || ue.Out != pool.OutOK || !ue.NoRetry || calls != 1 {
			t.Fatalf("err=%#v calls=%d", err, calls)
		}
	}
}

func TestAsyncPollTransientRetriesSameTask(t *testing.T) {
	var posts, gets int
	u := mockUpscaleClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == "POST" {
			posts++
			return mockResponse(200, io.NopCloser(strings.NewReader(`{"task_id":"id","urls":{"get":"task/id"}}`))), nil
		}
		gets++
		if r.URL.Path != "/v1/task/id" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("poll target/auth changed")
		}
		if gets == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		if gets == 2 {
			return mockResponse(503, io.NopCloser(strings.NewReader("unavailable"))), nil
		}
		return mockResponse(200, io.NopCloser(strings.NewReader(`{"status":"success","output":{"file_url":"https://cdn.example/image.png"}}`))), nil
	}))
	task, err := u.SubmitAsyncEdit(context.Background(), "test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := u.WaitAsyncImage(context.Background(), "test", task.Poll, time.Millisecond)
	if err != nil || got != "https://cdn.example/image.png" || posts != 1 || gets != 3 {
		t.Fatalf("got=%q err=%v posts=%d gets=%d", got, err, posts, gets)
	}
}

func TestAsyncPollRejectsUntrustedOriginsBeforeRequest(t *testing.T) {
	calls := 0
	u := mockUpscaleClient(roundTripFunc(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("must not call") }))
	for _, target := range []string{"https://attacker.invalid/task", "http://mock-upstream.invalid/task", "https://mock-upstream.invalid:444/task", "//attacker.invalid/task", "https://u:p@mock-upstream.invalid/task", "https://mock-upstream.invalid/task#frag", "%"} {
		if _, err := u.WaitAsyncImage(context.Background(), "secret", target, time.Millisecond); err == nil {
			t.Errorf("accepted %q", target)
		}
	}
	if calls != 0 {
		t.Fatalf("leaked credentials in %d requests", calls)
	}
}

func TestAsyncPollRedirectNeverLeaksAuthorization(t *testing.T) {
	var leaked, polls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Add(1) }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		polls.Add(1)
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()
	u := mockUpscaleClient(http.DefaultTransport)
	u.cfg.UpstreamBase = origin.URL + "/v1"
	_, err := u.WaitAsyncImage(context.Background(), "secret", "/task", time.Millisecond)
	var ue *Error
	if !errors.As(err, &ue) || !ue.NoRetry || leaked.Load() != 0 || polls.Load() != 1 {
		t.Fatalf("err=%#v polls=%d leaked=%d", err, polls.Load(), leaked.Load())
	}
}

func TestAsyncPollBudgetAndCancellation(t *testing.T) {
	calls := 0
	u := mockUpscaleClient(roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return mockResponse(503, io.NopCloser(strings.NewReader("retry"))), nil
	}))
	if _, err := u.WaitAsyncImage(context.Background(), "test", "/task", time.Millisecond); err == nil || calls != 3 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	calls = 0
	u.hc.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		cancel()
		return mockResponse(200, io.NopCloser(strings.NewReader(`{"status":"waiting"}`))), nil
	})
	if _, err := u.WaitAsyncImage(ctx, "test", "/task", time.Hour); err == nil || calls != 1 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestBoundedReadsRejectOverflowAndTruncation(t *testing.T) {
	for _, tc := range []struct {
		body  string
		limit int64
		ok    bool
	}{{"123", 3, true}, {"1234", 3, false}} {
		got, err := readLimited(strings.NewReader(tc.body), tc.limit)
		if (err == nil) != tc.ok || (tc.ok && string(got) != tc.body) {
			t.Fatalf("got=%q err=%v", got, err)
		}
	}
	if _, err := readLimited(failingReader{}, 8); err == nil {
		t.Fatal("truncation accepted")
	}
	for _, length := range []int64{-1, 3} {
		u := mockUpscaleClient(roundTripFunc(func(*http.Request) (*http.Response, error) {
			r := mockResponse(200, io.NopCloser(bytes.NewReader([]byte("1234"))))
			r.ContentLength = length
			return r, nil
		}))
		_, err := u.submit(context.Background(), "test", "/images/generations", "application/json", nil, 3)
		var ue *Error
		if !errors.As(err, &ue) || ue.Out != pool.OutOK || !ue.NoRetry {
			t.Fatalf("err=%#v", err)
		}
	}
}

func TestAsyncMalformedAndOversizedPollNeverSucceeds(t *testing.T) {
	for _, body := range []string{"{", `{"status":"success"}`, strings.Repeat(" ", 1<<20) + `{"status":"success","output":{"file_url":"https://cdn.example/a"}}`} {
		calls := 0
		u := mockUpscaleClient(roundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return mockResponse(200, io.NopCloser(strings.NewReader(body))), nil
		}))
		_, err := u.WaitAsyncImage(context.Background(), "test", "/task", time.Millisecond)
		if err == nil || calls > 3 {
			t.Fatalf("err=%v calls=%d", err, calls)
		}
	}
}

func TestPollReadFailureRetriesWithoutSubmission(t *testing.T) {
	calls := 0
	u := mockUpscaleClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "GET" {
			t.Fatal("poll submitted inference")
		}
		if calls == 1 {
			return mockResponse(200, failingReader{}), nil
		}
		return mockResponse(200, io.NopCloser(strings.NewReader(`{"status":"success","output":{"file_url":"https://cdn.example/a"}}`))), nil
	}))
	if got, err := u.WaitAsyncImage(context.Background(), "test", "/task/id", time.Millisecond); err != nil || got != "https://cdn.example/a" || calls != 2 {
		t.Fatalf("got=%q err=%v calls=%d", got, err, calls)
	}
}

func TestInvalidUpstreamURLReturnsErrorInsteadOfPanic(t *testing.T) {
	u := mockUpscaleClient(roundTripFunc(func(*http.Request) (*http.Response, error) { t.Fatal("network called"); return nil, nil }))
	u.cfg.UpstreamBase = ":"
	if _, err := u.SubmitGeneration(context.Background(), "test", nil); err == nil {
		t.Error("invalid submit URL accepted")
	}
	if _, err := u.SubmitAsyncEdit(context.Background(), "test", nil, nil); err == nil {
		t.Error("invalid async URL accepted")
	}
	if err := u.Check(context.Background(), "test"); err == nil {
		t.Error("invalid check URL accepted")
	}
}
