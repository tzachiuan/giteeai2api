package server

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"giteeai2api/internal/config"
)

type countedImageBody struct {
	reader io.Reader
	reads  int64
}

func (b *countedImageBody) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.reads += int64(n)
	return n, err
}
func (*countedImageBody) Close() error { return nil }

type imageZeroReader struct{}

func (imageZeroReader) Read(p []byte) (int, error) { clear(p); return len(p), nil }

type imageMultipartPart struct {
	name, value string
	size        int64
	file        bool
}

// Synthetic large parts are generated on demand; the test never allocates the
// advertised hundreds of MiB and verifies the parser stops reading early.
func streamingImageRequest(path string, parts ...imageMultipartPart) (*http.Request, *countedImageBody) {
	const boundary = "resource-regression-boundary"
	var readers []io.Reader
	for _, part := range parts {
		header := fmt.Sprintf("--%s\r\nContent-Disposition: form-data; name=%q", boundary, part.name)
		if part.file {
			header += "; filename=\"input.png\""
		}
		header += "\r\n\r\n"
		readers = append(readers, strings.NewReader(header))
		if part.file {
			readers = append(readers, io.LimitReader(imageZeroReader{}, part.size))
		} else {
			readers = append(readers, strings.NewReader(part.value))
		}
		readers = append(readers, strings.NewReader("\r\n"))
	}
	readers = append(readers, strings.NewReader("--"+boundary+"--\r\n"))
	body := &countedImageBody{reader: io.MultiReader(readers...)}
	req := httptest.NewRequest(http.MethodPost, path, body)
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	req.Header.Set("Authorization", "Bearer "+upscaleTestKey)
	return req, body
}

func TestImageAdmissionRejectsBeforeReadingBody(t *testing.T) {
	s, _ := newUpscaleTestServer(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream") }, nil)
	s.imageRequests <- struct{}{}
	s.imageRequests <- struct{}{}
	defer func() { <-s.imageRequests; <-s.imageRequests }()
	for _, path := range []string{"/v1/images/generations", "/v1/images/edits", "/v1/images/upscaling"} {
		body := &countedImageBody{reader: strings.NewReader("must not be read")}
		req := httptest.NewRequest(http.MethodPost, path, body)
		req.Header.Set("Authorization", "Bearer "+upscaleTestKey)
		rr := serveUpscale(s, req)
		assertUpscaleError(t, rr, 429, "image_requests_busy")
		if body.reads != 0 {
			t.Errorf("%s read rejected body: %d bytes", path, body.reads)
		}
	}
}

type blockedImageResponse struct {
	*httptest.ResponseRecorder
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockedImageResponse) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.entered); <-w.release })
	return w.ResponseRecorder.Write(p)
}

func TestImageAdmissionHeldUntilResponseCompletes(t *testing.T) {
	output := upscaleResponseJSON(t, makePNG(8, 6))
	s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) { w.Write(output) }, nil)
	writer := &blockedImageResponse{ResponseRecorder: httptest.NewRecorder(), entered: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		s.Handler().ServeHTTP(writer, generationRequest(`{"prompt":"local response lifetime"}`))
		close(done)
	}()
	select {
	case <-writer.entered:
	case <-time.After(5 * time.Second):
		close(writer.release)
		t.Fatal("response did not reach writer")
	}
	if len(s.imageRequests) != 1 {
		t.Errorf("admission released before response completed: %d", len(s.imageRequests))
	}
	close(writer.release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("response did not complete")
	}
	if len(s.imageRequests) != 0 {
		t.Error("response leaked request admission")
	}
}

func TestImageMultipartStopsAtResourceBoundaries(t *testing.T) {
	const mib = int64(1 << 20)
	for _, tc := range []struct {
		name, path string
		parts      []imageMultipartPart
		maxRead    int64
	}{
		{"per_image_limit", "/v1/images/edits", []imageMultipartPart{{name: "image", size: 200 * mib, file: true}}, 50*mib + 65536},
		{"mask_limit", "/v1/images/edits", []imageMultipartPart{{name: "mask", size: 20 * mib, file: true}}, 4*mib + 65536},
		{"native_upscale_limit", "/v1/images/upscaling", []imageMultipartPart{{name: "image", size: 200 * mib, file: true}}, 20*mib + 65536},
		{"model_first_upscale_limit", "/v1/images/edits", []imageMultipartPart{{name: "model", value: "restore"}, {name: "image", size: 200 * mib, file: true}}, 20*mib + 65536},
		{"model_late_bounded", "/v1/images/edits", []imageMultipartPart{{name: "image", size: 200 * mib, file: true}, {name: "model", value: "restore"}}, 50*mib + 65536},
		{"total_image_limit", "/v1/images/edits", []imageMultipartPart{{name: "image", size: 33 * mib, file: true}, {name: "image[]", size: 33 * mib, file: true}}, 65*mib + 1},
		{"metadata_limit", "/v1/images/edits", []imageMultipartPart{{name: "prompt", value: strings.Repeat("p", int(2*mib))}}, mib + 65536},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, body := streamingImageRequest(tc.path, tc.parts...)
			rr := httptest.NewRecorder()
			cfg := &config.Config{ModelMap: map[string]string{"restore": "vendor/Real-ESRGAN"}}
			if parseImageMultipart(rr, req, 65*mib, cfg) {
				defer req.MultipartForm.RemoveAll()
				t.Fatal("oversize multipart accepted")
			}
			if rr.Code != 413 {
				t.Errorf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			if body.reads > tc.maxRead {
				t.Errorf("read %d bytes past resource bound %d", body.reads, tc.maxRead)
			}
		})
	}
}

func TestImageMultipartDuplicateAndCountLimits(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parts []imageMultipartPart
	}{
		{"duplicate_model", []imageMultipartPart{{name: "model", value: "Qwen-Image-Edit-2511"}, {name: "model", value: "Real-ESRGAN"}}},
		{"duplicate_mask", []imageMultipartPart{{name: "mask", size: 1, file: true}, {name: "mask", size: 1, file: true}}},
		{"unknown_file", []imageMultipartPart{{name: "other", size: 1, file: true}}},
		{"seventeen_images", func() []imageMultipartPart {
			p := make([]imageMultipartPart, 17)
			for i := range p {
				p[i] = imageMultipartPart{name: "image", size: 1, file: true}
			}
			return p
		}()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := streamingImageRequest("/v1/images/edits", tc.parts...)
			rr := httptest.NewRecorder()
			if parseImageMultipart(rr, req, 65<<20) {
				defer req.MultipartForm.RemoveAll()
				t.Fatal("invalid multipart accepted")
			}
			if rr.Code != 400 {
				t.Errorf("status=%d body=%s", rr.Code, rr.Body.String())
			}
		})
	}
}

func TestImageMultipartExactPerFileLimit(t *testing.T) {
	// A full allowed mask is accepted by the parser, including its final byte.
	req, _ := streamingImageRequest("/v1/images/edits", imageMultipartPart{name: "mask", size: 4 << 20, file: true})
	rr := httptest.NewRecorder()
	if !parseImageMultipart(rr, req, 65<<20) {
		t.Fatalf("exact mask limit rejected: %d %s", rr.Code, rr.Body.String())
	}
	defer req.MultipartForm.RemoveAll()
	if req.MultipartForm.File["mask"][0].Size != 4<<20 {
		t.Error("exact-size upload was truncated")
	}
}

func TestImageRequestSlotsReleasedAfterParsingFailure(t *testing.T) {
	s, _ := newUpscaleTestServer(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream") }, nil)
	for i := 0; i < 4; i++ {
		for _, path := range []string{"/v1/images/generations", "/v1/images/edits", "/v1/images/upscaling"} {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("malformed"))
			req.Header.Set("Authorization", "Bearer "+upscaleTestKey)
			rr := serveUpscale(s, req)
			if rr.Code != 400 {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			if len(s.imageRequests) != 0 || len(s.imageExecutions) != 0 {
				t.Fatal("parsing failure leaked slot")
			}
		}
	}
}

func TestEditInputCompleteDecodeAndSniffing(t *testing.T) {
	valid := makePNG(8, 6)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"corrupt", []byte("not an image")}, {"truncated", valid[:len(valid)/2]}, {"oversize", upscalePNGHeader(2049, 8)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newUpscaleTestServer(t, func(http.ResponseWriter, *http.Request) { t.Error("invalid input reached upstream") }, nil)
			rr := serveUpscale(s, upscaleRequest(t, "/v1/images/edits", url.Values{"model": {"Qwen-Image-Edit-2511"}, "prompt": {"local edit"}}, upscaleFile(tc.data)))
			if rr.Code != 400 {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			assertAcceptedAccounting(t, s, 0)
		})
	}
	if err := validateEditInput(valid, 2048); err != nil {
		t.Errorf("valid PNG rejected: %v", err)
	}
}

type imageDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (r *imageDeadlineRecorder) SetReadDeadline(deadline time.Time) error {
	r.deadlines = append(r.deadlines, deadline)
	return nil
}

func TestMultipartUploadDeadlineIsSetAndCleared(t *testing.T) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("model", "Qwen-Image-Edit-2511"); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rr := &imageDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	before := time.Now()
	if !parseImageMultipart(rr, req, 65<<20) {
		t.Fatalf("parse failed: %s", rr.Body.String())
	}
	defer req.MultipartForm.RemoveAll()
	if len(rr.deadlines) != 2 {
		t.Fatalf("deadlines=%v", rr.deadlines)
	}
	duration := rr.deadlines[0].Sub(before)
	if duration < 59*time.Second || duration > 61*time.Second || !rr.deadlines[1].IsZero() {
		t.Errorf("upload deadline not 60s then cleared: %v", rr.deadlines)
	}
}

func TestGenerationJSONSizeAndTrailingDataRejected(t *testing.T) {
	s, _ := newUpscaleTestServer(t, func(http.ResponseWriter, *http.Request) { t.Error("invalid JSON reached upstream") }, nil)
	for _, body := range []string{
		`{"prompt":"first"} {"prompt":"second"}`,
		`{"prompt":"first"} true`,
		`{"prompt":"first","extension":"` + strings.Repeat("x", 1<<20) + `"}`,
	} {
		rr := serveUpscale(s, generationRequest(body))
		assertUpscaleError(t, rr, 400, "invalid_json")
		assertAcceptedAccounting(t, s, 0)
	}
}
