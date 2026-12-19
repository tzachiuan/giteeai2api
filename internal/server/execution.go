package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"net/http"
	"sync"
	"time"

	"giteeai2api/internal/pool"
	"giteeai2api/internal/upstream"
)

func estimateUsageAtSize(r *ImageReq, w, h, inputImages int) map[string]any {
	copy := *r
	copy.width, copy.height = w, h
	return estimateUsage(&copy, 1, inputImages)
}

// Execution is request-scoped. It is not a task queue or background scheduler.
type imageCall func(context.Context) ([]byte, int64, int, error)

// imageAdmission precedes body parsing and remains held through response output.
// This bounds temporary uploads, buffered results and requests waiting on tokens.
func (s *Server) imageAdmission(w http.ResponseWriter, r *http.Request) (func(), bool) {
	select {
	case s.imageRequests <- struct{}{}:
		return func() { <-s.imageRequests }, true
	default:
		writeErr(w, 429, "rate_limit_error", "image_requests_busy", "Too many active image requests; retry later.")
		return nil, false
	}
}

func readDeadline(w http.ResponseWriter, duration time.Duration) func() {
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(duration))
	return func() { _ = controller.SetReadDeadline(time.Time{}) }
}

func (s *Server) executionSlot(ctx context.Context) (func(), error) {
	select {
	case s.imageExecutions <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-s.imageExecutions
			return nil, err
		}
		return func() { <-s.imageExecutions }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Server) downloadResult(ctx context.Context, url string, maxBytes int64) ([]byte, error) {
	var data []byte
	var err error
	for i := 0; i < 2; i++ {
		data, err = s.downloadImage(ctx, url, maxBytes)
		if err == nil || ctx.Err() != nil {
			break
		}
	}
	return data, err
}

func (s *Server) generationCall(body []byte) imageCall {
	return func(ctx context.Context) ([]byte, int64, int, error) {
		raw, id, attempts, err := s.withToken(ctx, func(ctx context.Context, token string) ([]byte, error) {
			return s.up.SubmitGeneration(ctx, token, body)
		})
		if err != nil {
			return nil, id, attempts, err
		}
		result, err := upstream.ParseImageResult(raw)
		if err != nil {
			return nil, id, attempts, upscaleResultError("Invalid upstream generation result.")
		}
		data := result.Data
		if result.URL != "" {
			data, err = s.downloadResult(ctx, result.URL, upstream.MaxImageBytes)
		}
		if err != nil {
			return nil, id, attempts, upscaleResultError("Cannot download upstream generation result.")
		}
		return data, id, attempts, nil
	}
}

// A token reservation stays held while its accepted async task is running. Only
// a rejected submission can fail over. Poll/download failures never resubmit.
func (s *Server) asyncEditCall(fields map[string]string, files []upstream.UploadFile) imageCall {
	return func(ctx context.Context) (data []byte, tokenID int64, attempts int, err error) {
		taskCtx, cancel := context.WithTimeout(ctx, s.cfg.AsyncTaskTimeout)
		defer cancel()
		tried := map[int64]bool{}
		for attempts < s.cfg.MaxRetries+1 {
			if err = taskCtx.Err(); err != nil {
				return
			}
			var token *pool.Token
			token, err = s.pool.Acquire(taskCtx, tried)
			if err != nil {
				return
			}
			tokenID = token.ID
			attempts++
			var task *upstream.AsyncTask
			task, err = s.up.SubmitAsyncEdit(taskCtx, token.Value, fields, files)
			if err != nil {
				var ue *upstream.Error
				if !errors.As(err, &ue) {
					ue = &upstream.Error{Status: 502, Msg: "Cannot submit upstream edit task.", Out: pool.OutTransient, NoRetry: true}
				}
				s.pool.Release(token, ue.Out, ue.Msg)
				err = ue
				if !ue.Retryable() {
					return
				}
				tried[token.ID] = true
				continue
			}
			var url string
			url, err = s.up.WaitAsyncImage(taskCtx, token.Value, task.Poll, s.cfg.AsyncPollInterval)
			// Accepted work consumes an account budget even if delivery later fails.
			s.pool.Release(token, pool.OutOK, "")
			if err != nil {
				err = upscaleResultError("Accepted edit task could not be completed; it was not resubmitted.")
				return
			}
			data, err = s.downloadResult(taskCtx, url, upstream.MaxImageBytes)
			if err != nil {
				err = upscaleResultError("Cannot download completed edit result; it was not resubmitted.")
			}
			return
		}
		return
	}
}

func (s *Server) runImageJobs(ctx context.Context, r *ImageReq, meta logMeta, call imageCall, onDone func(int, result)) []result {
	results := make([]result, r.N)
	var wg sync.WaitGroup
	var resultMu sync.Mutex
	var retainedBytes int64
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			start := time.Now()
			release, err := s.executionSlot(ctx)
			var tokenID int64
			var attempts int
			rs := result{}
			if err == nil {
				defer release()
				var data []byte
				data, tokenID, attempts, err = call(ctx)
				if err == nil {
					rs.width, rs.height, rs.format, err = validateUpscaleImage(data, s.cfg.MaxSide)
					if err == nil {
						rs.data = data
						if r.OutputFormat != "webp" && (r.OutputFormat != rs.format || r.OutputCompression != nil) {
							rs.data, err = encodeUpscaleImage(data, r.OutputFormat, r.OutputCompression)
							if err == nil {
								rs.format = r.OutputFormat
							}
						}
						if int64(len(rs.data)) > upstream.MaxImageBytes {
							err = fmt.Errorf("encoded result exceeds image byte limit")
						}
					}
					if err != nil {
						err = upscaleResultError("Invalid or oversized upstream image result.")
					}
				}
			}
			if err == nil {
				resultMu.Lock()
				if retainedBytes+int64(len(rs.data)) > 128<<20 {
					err = upscaleResultError("Combined image results exceed the 128MiB request budget.")
					rs.data = nil
				} else {
					retainedBytes += int64(len(rs.data))
				}
				resultMu.Unlock()
			}
			if err != nil {
				rs.data = nil
			}
			rs.err = err
			m := meta
			if err == nil {
				m.size = fmt.Sprintf("%dx%d", rs.width, rs.height)
			}
			s.logReq(m, tokenID, attempts, time.Since(start), err)
			results[i] = rs
			if onDone != nil {
				onDone(i, rs)
			}
		}(i)
	}
	wg.Wait()
	return results
}

func validateEditInput(data []byte, maxSide int) error {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "png" && format != "jpeg" && format != "webp") {
		return errors.New("input image must be valid PNG, JPEG or WebP")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxSide || cfg.Height > maxSide {
		return fmt.Errorf("input image exceeds maximum %dx%d", maxSide, maxSide)
	}
	_, _, _, err = validateUpscaleImage(data, maxSide)
	return err
}
