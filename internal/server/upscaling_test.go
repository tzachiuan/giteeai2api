package server

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"giteeai2api/internal/auth"
	"giteeai2api/internal/config"
	"giteeai2api/internal/pool"
	"giteeai2api/internal/store"
	"giteeai2api/internal/upstream"
)

const upscaleTestKey = "sk-local-upscale-test"

// Like the end-to-end helper, this fixture never loads .env or logs in
// through the admin API. Every credential and inference response is synthetic.
func newUpscaleTestServer(t *testing.T, handler http.HandlerFunc, configure func(*config.Config)) (*Server, *httptest.Server) {
	t.Helper()
	up := httptest.NewServer(handler)
	t.Cleanup(up.Close)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		DataDir: dir, AdminPassword: "local-test-only", APIKeys: []string{upscaleTestKey},
		UpstreamBase: up.URL + "/v1", DefaultModel: "z-image-turbo", EditModel: "Qwen-Image-Edit-2511",
		AsyncEditModels: []string{"Qwen-Image-Edit-2511"}, UpscaleModels: []string{"Real-ESRGAN"},
		UpscaleMaxSide: 4096, MaxSide: 2048, DefaultSize: "1024x1024",
		ModelMap:   map[string]string{"restore": "vendor/Real-ESRGAN"},
		DailyLimit: 100, TokenConcurrency: 2, MaxRetries: 3,
		QueueTimeout: time.Second, UpstreamTimeout: 5 * time.Second,
		AsyncTaskTimeout: 5 * time.Second, AsyncPollInterval: time.Millisecond,
	}
	if configure != nil {
		configure(cfg)
	}
	st := store.Open(dir)
	t.Cleanup(func() { _ = st.Close() })
	p := pool.New(cfg, st)
	if n, err := p.Add([]string{"fake-upscale-token-1", "fake-upscale-token-2"}, "test", 100); err != nil || n != 2 {
		t.Fatalf("add fake tokens: n=%d err=%v", n, err)
	}
	s := New(cfg, st, p, upstream.New(cfg), auth.New(cfg, st), BuildInfo{Version: "test"})
	s.downloadImage = localFixtureDownloader(up)
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return s, srv
}

type upscaleTestFile struct {
	field, filename, contentType string
	data                         []byte
}

func upscaleFile(data []byte) upscaleTestFile {
	return upscaleTestFile{field: "image", filename: "input.png", contentType: "image/png", data: data}
}

func upscaleRequest(t *testing.T, path string, fields url.Values, files ...upscaleTestFile) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for name, values := range fields {
		for _, value := range values {
			if err := mw.WriteField(name, value); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, file := range files {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": file.field, "filename": file.filename}))
		h.Set("Content-Type", file.contentType)
		part, err := mw.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(file.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+upscaleTestKey)
	return req
}

func serveUpscale(s *Server, req *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	return rr
}

func upscaleResponseJSON(t *testing.T, data []byte) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{"data": []map[string]string{{"b64_json": base64.StdEncoding.EncodeToString(data)}}})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func assertUpscaleError(t *testing.T, rr *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rr.Code != status {
		t.Fatalf("status=%d want=%d body=%s", rr.Code, status, rr.Body.String())
	}
	var body struct {
		Error struct{ Code, Message string }
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || body.Error.Message == "" {
		t.Fatalf("invalid error envelope: %s (err=%v)", rr.Body.String(), err)
	}
	if code != "" && body.Error.Code != code {
		t.Errorf("error code=%q want=%q body=%s", body.Error.Code, code, rr.Body.String())
	}
}

func assertUpscaleResponse(t *testing.T, rr *httptest.ResponseRecorder, inputW, inputH int, wantFormat string) map[string]string {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if _, ok := raw["usage"]; ok {
		t.Error("upscaling must not invent token usage")
	}
	var body struct {
		Created      int64               `json:"created"`
		Data         []map[string]string `json:"data"`
		InputSize    string              `json:"input_size"`
		Size         string              `json:"size"`
		OutputFormat string              `json:"output_format"`
		Scale        int                 `json:"scale"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Created <= 0 || len(body.Data) != 1 || body.Scale != 4 || body.OutputFormat != wantFormat ||
		body.InputSize != fmt.Sprintf("%dx%d", inputW, inputH) || body.Size != fmt.Sprintf("%dx%d", inputW*4, inputH*4) {
		t.Fatalf("incorrect upscaling metadata: %+v", body)
	}
	if encoded := body.Data[0]["b64_json"]; encoded != "" {
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatal(err)
		}
		cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width != inputW*4 || cfg.Height != inputH*4 || format != wantFormat {
			t.Fatalf("encoded output=%dx%d/%s err=%v", cfg.Width, cfg.Height, format, err)
		}
	}
	return body.Data[0]
}

func TestUpscalingDualEntrypointsAndAliases(t *testing.T) {
	input := makePNG(321, 241)
	output := makePNG(1284, 964)
	body := upscaleResponseJSON(t, output)
	for _, path := range []string{"/v1/images/upscaling", "/v1/images/edits"} {
		for _, model := range []string{"Real-ESRGAN", "real-esrgan", "vendor/REAL-ESRGAN", "restore"} {
			t.Run(path+"/"+model, func(t *testing.T) {
				var calls atomic.Int32
				s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					if r.Method != http.MethodPost || r.URL.Path != "/v1/images/upscaling" {
						t.Errorf("wrong inference route: %s %s", r.Method, r.URL.Path)
					}
					if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer fake-upscale-token-") {
						t.Error("missing synthetic upstream credential")
					}
					if err := r.ParseMultipartForm(1 << 20); err != nil {
						t.Error(err)
						http.Error(w, "bad multipart", 400)
						return
					}
					defer r.MultipartForm.RemoveAll()
					target := model
					if model == "restore" {
						target = "vendor/Real-ESRGAN"
					}
					if r.FormValue("model") != target || r.FormValue("response_format") != "url" || len(r.MultipartForm.Value) != 2 {
						t.Errorf("unexpected inference fields: %v", r.MultipartForm.Value)
					}
					f, fh, err := r.FormFile("image")
					if err != nil {
						t.Error(err)
						http.Error(w, "missing file", 400)
						return
					}
					got, err := io.ReadAll(f)
					f.Close()
					if err != nil || !bytes.Equal(got, input) || fh.Header.Get("Content-Type") != "image/png" {
						t.Error("input changed or MIME trusted instead of body sniffing")
					}
					w.Header().Set("Content-Type", "application/json")
					w.Write(body)
				}, nil)
				fields := url.Values{"model": {model}, "response_format": {"b64_json"}}
				file := upscaleFile(input)
				if model == "restore" {
					file.field, file.filename, file.contentType = "image[]", "pretend.jpg", "text/plain"
					fields.Set("size", "1284x964")
					fields.Set("prompt", "ignored, not forwarded")
					fields.Set("n", "1")
					fields.Set("quality", "auto")
					fields.Set("stream", "false")
				} else if model == "real-esrgan" {
					fields.Set("size", "auto")
				}
				// Query parameters must neither override nor merge into multipart body fields.
				rr := serveUpscale(s, upscaleRequest(t, path+"?model=Qwen-Image-Edit-2511&image=http%3A%2F%2F127.0.0.1%2Fsecret&n=99&size=1x1&stream=true", fields, file))
				item := assertUpscaleResponse(t, rr, 321, 241, "png")
				if item["b64_json"] != base64.StdEncoding.EncodeToString(output) || item["revised_prompt"] != "" {
					t.Error("output or ignored prompt was changed")
				}
				if calls.Load() != 1 {
					t.Errorf("inference calls=%d want=1", calls.Load())
				}
			})
		}
	}
}

func TestUpscalingExact4096Boundary(t *testing.T) {
	// Only this test allocates a 4096 bitmap; gray PNGs keep memory bounded.
	encode := func(w, h int) []byte {
		var b bytes.Buffer
		if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h))); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	body := upscaleResponseJSON(t, encode(4096, 4096))
	var calls atomic.Int32
	s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Write(body)
	}, func(cfg *config.Config) {
		cfg.UpscaleMaxSide = 1 << 30 // Programmatic configuration cannot raise the hard cap.
		cfg.MaxSide = 8192
	})
	rr := serveUpscale(s, upscaleRequest(t, "/v1/images/upscaling", url.Values{"model": {"Real-ESRGAN"}, "size": {"4096x4096"}}, upscaleFile(encode(1024, 1024))))
	assertUpscaleResponse(t, rr, 1024, 1024, "png")
	if calls.Load() != 1 {
		t.Errorf("inference calls=%d", calls.Load())
	}
}

// Valid IHDR with intentionally incompatible pixel data: dimension checks must
// reject this header before full decoding can allocate the claimed bitmap.
func upscalePNGHeader(w, h int) []byte {
	data := makePNG(1, 1)
	binary.BigEndian.PutUint32(data[16:20], uint32(w))
	binary.BigEndian.PutUint32(data[20:24], uint32(h))
	binary.BigEndian.PutUint32(data[29:33], crc32.ChecksumIEEE(data[12:29]))
	return data
}

func TestUpscalingRejectsOversizeDimensionsBeforeInference(t *testing.T) {
	var calls atomic.Int32
	s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "must not infer", 500)
	}, func(cfg *config.Config) { cfg.UpscaleMaxSide = 8192; cfg.MaxSide = 8192 })
	for _, dims := range [][2]int{{1025, 1}, {1, 1025}, {1 << 24, 1}} {
		data := upscalePNGHeader(dims[0], dims[1])
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width != dims[0] || cfg.Height != dims[1] {
			t.Fatalf("invalid test header: %+v %v", cfg, err)
		}
		for _, path := range []string{"/v1/images/upscaling", "/v1/images/edits"} {
			rr := serveUpscale(s, upscaleRequest(t, path, url.Values{"model": {"Real-ESRGAN"}}, upscaleFile(data)))
			assertUpscaleError(t, rr, 400, "invalid_image")
			if !strings.Contains(rr.Body.String(), "1024") {
				t.Errorf("not rejected by hard input bound: %s", rr.Body.String())
			}
		}
	}
	if calls.Load() != 0 {
		t.Errorf("oversize input reached inference %d times", calls.Load())
	}
}

func TestUpscalingRejectsInvalidParameters(t *testing.T) {
	input := upscaleFile(makePNG(8, 6))
	var gifData bytes.Buffer
	if err := gif.Encode(&gifData, image.NewGray(image.Rect(0, 0, 8, 6)), nil); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		fields url.Values
		files  []upscaleTestFile
	}{
		{"missing_model", url.Values{}, []upscaleTestFile{input}},
		{"wrong_model", url.Values{"model": {"z-image-turbo"}}, []upscaleTestFile{input}},
		{"missing_image", nil, nil},
		{"duplicate_model", url.Values{"model": {"Real-ESRGAN", "Real-ESRGAN"}}, []upscaleTestFile{input}},
		{"duplicate_url", url.Values{"image": {"https://example.com/a.png", "https://example.com/b.png"}}, nil},
		{"two_images", nil, []upscaleTestFile{input, input}},
		{"url_and_file", url.Values{"image": {"https://example.com/a.png"}}, []upscaleTestFile{input}},
		{"mask_file", nil, []upscaleTestFile{input, {field: "mask", filename: "mask.png", contentType: "image/png", data: input.data}}},
		{"unknown_file", nil, []upscaleTestFile{input, {field: "other", filename: "x.png", contentType: "image/png", data: input.data}}},
		{"mask_value", url.Values{"mask": {"https://example.com/mask.png"}}, []upscaleTestFile{input}},
		{"stream", url.Values{"stream": {"true"}}, []upscaleTestFile{input}},
		{"quality", url.Values{"quality": {"high"}}, []upscaleTestFile{input}},
		{"n2", url.Values{"n": {"2"}}, []upscaleTestFile{input}},
		{"n0", url.Values{"n": {"0"}}, []upscaleTestFile{input}},
		{"invalid_n", url.Values{"n": {"one"}}, []upscaleTestFile{input}},
		{"wrong_size", url.Values{"size": {"1024x1024"}}, []upscaleTestFile{input}},
		{"aligned_not_exact", url.Values{"size": {"64x64"}}, []upscaleTestFile{input}},
		{"bad_size", url.Values{"size": {"32x24x4"}}, []upscaleTestFile{input}},
		{"invalid_response_format", url.Values{"response_format": {"png"}}, []upscaleTestFile{input}},
		{"unsupported_output", url.Values{"output_format": {"webp"}}, []upscaleTestFile{input}},
		{"compression_without_jpeg", url.Values{"output_compression": {"80"}}, []upscaleTestFile{input}},
		{"invalid_compression", url.Values{"output_format": {"jpeg"}, "output_compression": {"101"}}, []upscaleTestFile{input}},
		{"unknown_parameter", url.Values{"num_inference_steps": {"20"}}, []upscaleTestFile{input}},
		{"fake_mime", nil, []upscaleTestFile{upscaleFile([]byte("not an image"))}},
		{"truncated_png", nil, []upscaleTestFile{upscaleFile(input.data[:len(input.data)/2])}},
		{"unsupported_gif", nil, []upscaleTestFile{upscaleFile(gifData.Bytes())}},
		{"data_url", url.Values{"image": {"data:image/png;base64,AAAA"}}, nil},
		{"private_url", url.Values{"image": {"http://127.0.0.1/never-fetch"}}, nil},
	}
	var calls atomic.Int32
	s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "must not infer", 500)
	}, nil)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range []string{"/v1/images/upscaling", "/v1/images/edits"} {
				if tc.name == "missing_model" && path == "/v1/images/edits" {
					continue // Legacy edits selects its own default edit model.
				}
				fields := url.Values{"model": {"Real-ESRGAN"}}
				if tc.name == "missing_model" {
					fields = url.Values{}
				}
				for k, values := range tc.fields {
					fields[k] = values
				}
				rr := serveUpscale(s, upscaleRequest(t, path, fields, tc.files...))
				assertUpscaleError(t, rr, 400, "")
			}
		})
	}
	if calls.Load() != 0 {
		t.Errorf("invalid requests triggered inference %d times", calls.Load())
	}
}

func TestUpscalingInputByteLimit(t *testing.T) {
	var calls atomic.Int32
	s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }, nil)
	file := upscaleFile(make([]byte, (20<<20)+1))
	for _, path := range []string{"/v1/images/upscaling", "/v1/images/edits"} {
		rr := serveUpscale(s, upscaleRequest(t, path, url.Values{"model": {"Real-ESRGAN"}}, file))
		assertUpscaleError(t, rr, http.StatusRequestEntityTooLarge, "image_too_large")
	}
	if calls.Load() != 0 {
		t.Errorf("oversize bytes reached inference %d times", calls.Load())
	}
}

func TestUpscalingBadResultsNeverReplayInference(t *testing.T) {
	input := makePNG(8, 6)
	wrongSize := upscaleResponseJSON(t, makePNG(31, 24))
	oversize := upscaleResponseJSON(t, upscalePNGHeader(4097, 24))
	corrupt := upscaleResponseJSON(t, []byte("not a real image"))
	var downloads atomic.Int32
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		w.Write(makePNG(32, 24))
	}))
	t.Cleanup(private.Close)
	privateBody, err := json.Marshal(map[string]any{"data": []map[string]string{{"url": private.URL + "/result.png"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"malformed_json", []byte("{")},
		{"empty_data", []byte(`{"data":[]}`)},
		{"invalid_base64", []byte(`{"data":[{"b64_json":"!!!"}]}`)},
		{"wrong_4x_dimensions", wrongSize},
		{"output_over4096_header", oversize},
		{"corrupt_image", corrupt},
		{"private_result_url", privateBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				posts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Write(tc.body)
			}, nil)
			rr := serveUpscale(s, upscaleRequest(t, "/v1/images/upscaling", url.Values{"model": {"restore"}}, upscaleFile(input)))
			assertUpscaleError(t, rr, 502, "upstream_error")
			if posts.Load() != 1 {
				t.Errorf("successful inference replayed %d times", posts.Load())
			}
			// A bad image/download is post-processing failure, not a failed token.
			used, success, failed := 0, int64(0), int64(0)
			for _, token := range s.pool.List() {
				used += token.UsedToday
				success += token.SuccessTotal
				failed += token.FailTotal
			}
			if used != 1 || success != 1 || failed != 0 {
				t.Errorf("inference accounting: used=%d success=%d failed=%d", used, success, failed)
			}
		})
	}
	if downloads.Load() != 0 {
		t.Errorf("SSRF protection made %d private result requests", downloads.Load())
	}
}

func TestUpscalingOutputFormatsAndCachedURL(t *testing.T) {
	input := makePNG(8, 6)
	var jpegInput bytes.Buffer
	if err := jpeg.Encode(&jpegInput, image.NewGray(image.Rect(0, 0, 8, 6)), nil); err != nil {
		t.Fatal(err)
	}
	webpInput, err := base64.StdEncoding.DecodeString("UklGRh4AAABXRUJQVlA4TBEAAAAvAAAAAAfQ//73v/+BiOh/AAA=")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, format, inputFormat, responseFormat string
		input                                     []byte
		w, h                                      int
	}{
		{"default_png", "", "png", "b64_json", input, 8, 6},
		{"jpeg_conversion", "jpeg", "png", "b64_json", input, 8, 6},
		{"jpg_alias", "jpg", "png", "url", input, 8, 6},
		{"jpeg_input", "png", "jpeg", "b64_json", jpegInput.Bytes(), 8, 6},
		{"webp_input", "png", "webp", "b64_json", webpInput, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, format, err := image.DecodeConfig(bytes.NewReader(tc.input))
			if err != nil || cfg.Width != tc.w || cfg.Height != tc.h || format != tc.inputFormat {
				t.Fatalf("bad test fixture %s: %+v %s %v", tc.name, cfg, format, err)
			}
			body := upscaleResponseJSON(t, makePNG(tc.w*4, tc.h*4))
			s, srv := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.Write(body)
			}, nil)
			fields := url.Values{"model": {"Real-ESRGAN"}, "output_format": {tc.format}, "response_format": {tc.responseFormat}}
			wantFormat := "png"
			if tc.format == "jpeg" || tc.format == "jpg" {
				fields.Set("output_compression", "80")
				wantFormat = "jpeg"
			}
			rr := serveUpscale(s, upscaleRequest(t, "/v1/images/upscaling", fields, upscaleFile(tc.input)))
			item := assertUpscaleResponse(t, rr, tc.w, tc.h, wantFormat)
			if tc.responseFormat == "url" {
				if item["b64_json"] != "" || !strings.Contains(item["url"], "/images/") || !strings.HasSuffix(item["url"], ".jpg") {
					t.Fatalf("bad URL response: %v", item)
				}
				u, err := url.Parse(item["url"])
				if err != nil {
					t.Fatal(err)
				}
				resp, err := http.Get(srv.URL + u.Path)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				cfg, format, err := image.DecodeConfig(resp.Body)
				if resp.StatusCode != 200 || err != nil || cfg.Width != tc.w*4 || cfg.Height != tc.h*4 || format != wantFormat {
					t.Fatalf("cached image: status=%d %+v %s %v", resp.StatusCode, cfg, format, err)
				}
			}
		})
	}
}

func TestUpscalingGlobalSlotRejectsConcurrentDecode(t *testing.T) {
	var calls atomic.Int32
	s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }, nil)
	if cap(s.upscaleSlots) != 1 {
		t.Fatalf("global upscale capacity=%d want=1", cap(s.upscaleSlots))
	}
	s.upscaleSlots <- struct{}{}
	defer func() { <-s.upscaleSlots }()
	// Deliberately corrupt pixels: a full slot must be rejected before decoding.
	for _, path := range []string{"/v1/images/upscaling", "/v1/images/edits"} {
		rr := serveUpscale(s, upscaleRequest(t, path, url.Values{"model": {"Real-ESRGAN"}}, upscaleFile([]byte("corrupt bitmap"))))
		assertUpscaleError(t, rr, 429, "upscaling_busy")
	}
	if calls.Load() != 0 {
		t.Errorf("busy slot allowed inference %d times", calls.Load())
	}
}

func TestUpscalingModelCapabilitiesAndGenerationRejection(t *testing.T) {
	var calls atomic.Int32
	s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }, func(cfg *config.Config) {
		cfg.UpscaleModels = []string{"Real-ESRGAN", "Real-ESRGAN", "vendor/real-esrgan"}
		cfg.AsyncEditModels = append(cfg.AsyncEditModels, "Real-ESRGAN")
		cfg.ModelMap["Real-ESRGAN"] = "Real-ESRGAN"
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+upscaleTestKey)
	rr := serveUpscale(s, req)
	if rr.Code != 200 {
		t.Fatalf("model list=%d %s", rr.Code, rr.Body.String())
	}
	var body struct {
		Object string
		Data   []struct {
			ID           string
			Capabilities []string
		}
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	capabilities := map[string][]string{}
	for _, model := range body.Data {
		if seen[model.ID] {
			t.Errorf("duplicate model ID %q", model.ID)
		}
		seen[model.ID] = true
		capabilities[model.ID] = model.Capabilities
	}
	for _, model := range []string{"Real-ESRGAN", "vendor/real-esrgan", "restore"} {
		if !reflect.DeepEqual(capabilities[model], []string{"edits", "upscaling"}) {
			t.Errorf("%s capabilities=%v", model, capabilities[model])
		}
	}
	if !reflect.DeepEqual(capabilities["z-image-turbo"], []string{"generation"}) ||
		!reflect.DeepEqual(capabilities["Qwen-Image-Edit-2511"], []string{"edits"}) || body.Object != "list" {
		t.Errorf("legacy capabilities changed: %+v", body)
	}
	for _, model := range []string{"Real-ESRGAN", "vendor/REAL-ESRGAN", "restore"} {
		// Prompt intentionally absent: capability validation must run first.
		req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(fmt.Sprintf(`{"model":%q}`, model)))
		req.Header.Set("Authorization", "Bearer "+upscaleTestKey)
		req.Header.Set("Content-Type", "application/json")
		assertUpscaleError(t, serveUpscale(s, req), 400, "model_capability_mismatch")
	}
	s.cfg.DefaultModel = "restore"
	req = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+upscaleTestKey)
	req.Header.Set("Content-Type", "application/json")
	assertUpscaleError(t, serveUpscale(s, req), 400, "model_capability_mismatch")
	if calls.Load() != 0 {
		t.Errorf("model listing or wrong capability invoked upstream %d times", calls.Load())
	}
}

func TestUpscalingDisabledAndAuthentication(t *testing.T) {
	var calls atomic.Int32
	s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }, func(cfg *config.Config) { cfg.UpscaleModels = nil })
	for _, path := range []string{"/v1/images/upscaling", "/v1/images/edits"} {
		req := upscaleRequest(t, path, url.Values{"model": {"Real-ESRGAN"}}, upscaleFile(makePNG(8, 6)))
		assertUpscaleError(t, serveUpscale(s, req), 400, "model_not_supported")
		req = upscaleRequest(t, path, url.Values{"model": {"Real-ESRGAN"}}, upscaleFile(makePNG(8, 6)))
		req.Header.Del("Authorization")
		assertUpscaleError(t, serveUpscale(s, req), 401, "invalid_api_key")
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/images/upscaling", strings.NewReader(`{"model":"Real-ESRGAN"}`))
	req.Header.Set("Authorization", "Bearer "+upscaleTestKey)
	req.Header.Set("Content-Type", "application/json")
	assertUpscaleError(t, serveUpscale(s, req), 400, "invalid_request")
	if calls.Load() != 0 {
		t.Errorf("disabled/unauthorized request invoked upstream %d times", calls.Load())
	}
}

func TestUpscalingRunningRequestHoldsGlobalSlot(t *testing.T) {
	body := upscaleResponseJSON(t, makePNG(32, 24))
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	var calls atomic.Int32
	s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		entered <- struct{}{}
		<-release
		w.Write(body)
	}, nil)
	req := upscaleRequest(t, "/v1/images/upscaling", url.Values{"model": {"Real-ESRGAN"}}, upscaleFile(makePNG(8, 6)))
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- serveUpscale(s, req) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first inference did not start")
	}
	second := upscaleRequest(t, "/v1/images/edits", url.Values{"model": {"Real-ESRGAN"}}, upscaleFile([]byte("corrupt bitmap")))
	assertUpscaleError(t, serveUpscale(s, second), 429, "upscaling_busy")
	if calls.Load() != 1 {
		t.Errorf("concurrent request reached inference: calls=%d", calls.Load())
	}
	close(release)
	released = true
	select {
	case rr := <-done:
		assertUpscaleResponse(t, rr, 8, 6, "png")
	case <-time.After(5 * time.Second):
		t.Fatal("first inference did not finish")
	}
	if len(s.upscaleSlots) != 0 {
		t.Fatal("finished inference leaked global slot")
	}
	third := upscaleRequest(t, "/v1/images/edits", url.Values{"model": {"Real-ESRGAN"}}, upscaleFile(makePNG(8, 6)))
	assertUpscaleResponse(t, serveUpscale(s, third), 8, 6, "png")
	if calls.Load() != 2 {
		t.Errorf("slot reuse did not submit exactly once: calls=%d", calls.Load())
	}
}

func TestUpscalingCacheFailureNeverReplaysInference(t *testing.T) {
	body := upscaleResponseJSON(t, makePNG(32, 24))
	var calls atomic.Int32
	s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Write(body)
	}, nil)
	// Missing parent directory forces a cache error even when tests run as root.
	originalDir := s.cfg.DataDir
	s.cfg.DataDir = filepath.Join(t.TempDir(), "missing-parent")
	rr := serveUpscale(s, upscaleRequest(t, "/v1/images/upscaling", url.Values{"model": {"Real-ESRGAN"}, "response_format": {"url"}}, upscaleFile(makePNG(8, 6))))
	assertUpscaleError(t, rr, 500, "") // Local cache failure is not an upstream error.
	if calls.Load() != 1 {
		t.Errorf("cache failure replayed inference: calls=%d", calls.Load())
	}
	if len(s.upscaleSlots) != 0 {
		t.Error("cache failure leaked global slot")
	}
	type logResult struct {
		status, attempts int
		err              error
	}
	logged := make(chan logResult, 1)
	// The queued query runs after logReq without sleeps or polling.
	s.store.Async(func(tx *sql.Tx) {
		var result logResult
		result.err = tx.QueryRow("SELECT status, attempts FROM logs ORDER BY id DESC LIMIT 1").Scan(&result.status, &result.attempts)
		logged <- result
	})
	select {
	case result := <-logged:
		if result.err != nil || result.status != 500 || result.attempts != 1 {
			t.Fatalf("cache error log=%+v", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cache error log was not written")
	}
	s.cfg.DataDir = originalDir
	rr = serveUpscale(s, upscaleRequest(t, "/v1/images/edits", url.Values{"model": {"Real-ESRGAN"}, "response_format": {"url"}}, upscaleFile(makePNG(8, 6))))
	assertUpscaleResponse(t, rr, 8, 6, "png")
	if calls.Load() != 2 {
		t.Errorf("cache recovery did not submit exactly once: calls=%d", calls.Load())
	}
}

func TestUpscalingQueryCannotSupplyRequiredBodyFields(t *testing.T) {
	var calls atomic.Int32
	s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }, nil)
	file := upscaleFile(makePNG(8, 6))
	rr := serveUpscale(s, upscaleRequest(t, "/v1/images/upscaling?model=Real-ESRGAN", nil, file))
	assertUpscaleError(t, rr, 400, "model_not_supported")
	rr = serveUpscale(s, upscaleRequest(t, "/v1/images/upscaling?image=http%3A%2F%2F127.0.0.1%2Fnever", url.Values{"model": {"Real-ESRGAN"}}))
	assertUpscaleError(t, rr, 400, "invalid_value")
	if calls.Load() != 0 {
		t.Errorf("query-only fields reached inference %d times", calls.Load())
	}
}

func TestUpscalingRetriesOnlyExplicitTokenRejections(t *testing.T) {
	body := upscaleResponseJSON(t, makePNG(32, 24))
	input := makePNG(8, 6)
	for _, tc := range []struct {
		name       string
		first      int // Zero means a connection closed before response headers.
		wantStatus int
		wantCalls  int32
	}{
		{"ambiguous_503", 503, 502, 1},
		{"disconnected", 0, 502, 1},
		{"credential_401", 401, 200, 2},
		{"rate_429", 429, 200, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			firstToken := make(chan string, 1)
			s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				attempt := calls.Add(1)
				if attempt == 1 {
					firstToken <- r.Header.Get("Authorization")
					if tc.first == 0 {
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						conn.Close()
						return
					}
					w.WriteHeader(tc.first)
					io.WriteString(w, "upstream rejection")
					return
				}
				if r.Header.Get("Authorization") == <-firstToken {
					t.Error("rejected token was reused")
				}
				w.Write(body)
			}, nil)
			rr := serveUpscale(s, upscaleRequest(t, "/v1/images/upscaling", url.Values{"model": {"Real-ESRGAN"}}, upscaleFile(input)))
			if tc.wantStatus == 200 {
				assertUpscaleResponse(t, rr, 8, 6, "png")
			} else {
				assertUpscaleError(t, rr, tc.wantStatus, "upstream_error")
			}
			if calls.Load() != tc.wantCalls {
				t.Errorf("inference POSTs=%d want=%d", calls.Load(), tc.wantCalls)
			}
			used, success, failed := 0, int64(0), int64(0)
			for _, token := range s.pool.List() {
				used += token.UsedToday
				success += token.SuccessTotal
				failed += token.FailTotal
				if token.Inflight != 0 {
					t.Errorf("token leaked inflight count: %+v", token)
				}
			}
			wantSuccess := int64(0)
			if tc.wantStatus == 200 {
				wantSuccess = 1
			}
			if int64(used) != wantSuccess || success != wantSuccess || failed != 1 {
				t.Errorf("inference accounting: used=%d success=%d failed=%d", used, success, failed)
			}
			if len(s.upscaleSlots) != 0 {
				t.Error("inference error leaked global slot")
			}
		})
	}
}

func TestUpscalingPreservesLegacyAsyncEditAlias(t *testing.T) {
	input := makePNG(24, 16)
	var submits, polls, downloads atomic.Int32
	s, _ := newUpscaleTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/async/images/edits":
			submits.Add(1)
			if r.Method != http.MethodPost {
				t.Errorf("async submit method=%s", r.Method)
			}
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			defer r.MultipartForm.RemoveAll()
			if r.FormValue("model") != "Qwen-Image-Edit-2511" || r.FormValue("prompt") != "change the background" || len(r.MultipartForm.File["image"]) != 1 {
				t.Errorf("legacy async alias fields: %v", r.MultipartForm.Value)
			}
			json.NewEncoder(w).Encode(map[string]any{"task_id": "alias-task", "status": "waiting", "urls": map[string]string{"get": "http://" + r.Host + "/v1/task/alias-task"}})
		case "/v1/task/alias-task":
			polls.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"status": "success", "output": map[string]string{"file_url": "http://" + r.Host + "/files/alias.png"}})
		case "/files/alias.png":
			downloads.Add(1)
			w.Header().Set("Content-Type", "image/png")
			w.Write(input)
		default:
			t.Errorf("legacy edit alias reached wrong route: %s", r.URL.Path)
			w.WriteHeader(500)
		}
	}, func(cfg *config.Config) {
		cfg.ModelMap["edit-alias"] = "Qwen-Image-Edit-2511"
		cfg.AsyncTaskTimeout = 5 * time.Second
		cfg.AsyncPollInterval = time.Millisecond
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader("{\"model\":\"edit-alias\",\"prompt\":\"test\"}"))
	req.Header.Set("Authorization", "Bearer "+upscaleTestKey)
	req.Header.Set("Content-Type", "application/json")
	assertUpscaleError(t, serveUpscale(s, req), 400, "model_capability_mismatch")
	if submits.Load()+polls.Load()+downloads.Load() != 0 {
		t.Fatal("generation capability mismatch reached upstream")
	}
	rr := serveUpscale(s, upscaleRequest(t, "/v1/images/edits", url.Values{"model": {"edit-alias"}, "prompt": {"change the background"}}, upscaleFile(input)))
	if rr.Code != 200 {
		t.Fatalf("legacy async alias status=%d body=%s", rr.Code, rr.Body.String())
	}
	var response struct {
		Data []map[string]string
		Size string
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil || len(response.Data) != 1 || response.Data[0]["b64_json"] != base64.StdEncoding.EncodeToString(input) || response.Size != "24x16" {
		t.Fatalf("legacy async response=%+v err=%v", response, err)
	}
	if submits.Load() != 1 || polls.Load() != 1 || downloads.Load() != 1 {
		t.Errorf("legacy async pipeline: submits=%d polls=%d downloads=%d", submits.Load(), polls.Load(), downloads.Load())
	}
}
