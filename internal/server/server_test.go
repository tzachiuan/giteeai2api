package server

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"giteeai2api/internal/auth"
	"giteeai2api/internal/config"
	"giteeai2api/internal/pool"
	"giteeai2api/internal/store"
	"giteeai2api/internal/upstream"
)

func makePNG(w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 100, G: 150, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func newTestServer(t *testing.T, upstreamHandler http.HandlerFunc) (*httptest.Server, func()) {
	t.Helper()
	upSrv := httptest.NewServer(upstreamHandler)
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "images"), 0o755)
	cfg := &config.Config{
		DataDir: dir, AdminPassword: "secret", UpstreamBase: upSrv.URL + "/v1",
		DefaultModel: "z-image-turbo", EditModel: "Qwen-Image-Edit-2511",
		AsyncEditModels: []string{"Qwen-Image-Edit-2511"}, UpscaleModels: []string{"Real-ESRGAN"},
		MaxSide: 2048, UpscaleMaxSide: 4096, DefaultSize: "1024x1024",
		ModelMap: map[string]string{}, DailyLimit: 10, TokenConcurrency: 2, MaxRetries: 2,
		QueueTimeout: 3 * time.Second, UpstreamTimeout: 5 * time.Second,
		AsyncTaskTimeout: 5 * time.Second, AsyncPollInterval: time.Millisecond,
	}

	st := store.Open(dir)
	p := pool.New(cfg, st)
	up := upstream.New(cfg)
	ks := auth.New(cfg, st)
	s := New(cfg, st, p, up, ks, BuildInfo{Version: "test", Commit: "0000000"})

	s.downloadImage = localFixtureDownloader(upSrv)
	srv := httptest.NewServer(s.Handler())
	cleanup := func() {
		srv.Close()
		upSrv.Close()
		st.Close()
	}
	return srv, cleanup
}

func TestEndToEnd(t *testing.T) {
	samplePNG := makePNG(16, 16)
	sampleB64 := base64.StdEncoding.EncodeToString(samplePNG)

	up := func(w http.ResponseWriter, r *http.Request) {
		authHdr := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch authHdr {
		case "bad-tok":
			w.WriteHeader(401)
			w.Write([]byte(`{"error":{"message":"Unauthorized"}}`))
			return
		case "quota-tok":
			w.WriteHeader(429)
			w.Write([]byte(`{"error":{"message":"今日免费额度已用尽"}}`))
			return
		case "good-tok":
		default:
			w.WriteHeader(401)
			return
		}
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"z-image-turbo"}]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"b64_json": sampleB64}},
		})
	}

	srv, cleanup := newTestServer(t, up)
	defer cleanup()
	hc := srv.Client()

	resp, err := hc.Post(srv.URL+"/admin/api/login", "application/json", strings.NewReader(`{"password":"secret"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("login failed: %v status=%v", err, resp)
	}
	cookies := resp.Cookies()
	resp.Body.Close()

	adminReq := func(method, path, body string) *http.Response {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		r, err := hc.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return r
	}

	r := adminReq("POST", "/admin/api/tokens", `{"tokens":"bad-tok\nquota-tok\ngood-tok","name":"batch"}`)
	var addRes struct{ Added int }
	json.NewDecoder(r.Body).Decode(&addRes)
	r.Body.Close()
	if addRes.Added != 3 {
		t.Fatalf("expected 3 tokens added, got %d", addRes.Added)
	}

	r = adminReq("POST", "/admin/api/keys", `{"name":"test-client"}`)
	var keyRes auth.APIKey
	json.NewDecoder(r.Body).Decode(&keyRes)
	r.Body.Close()
	if !strings.HasPrefix(keyRes.Key, "sk-") {
		t.Fatalf("unexpected api key: %+v", keyRes)
	}

	req, _ := http.NewRequest("GET", srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+keyRes.Key)
	r, err = hc.Do(req)
	if err != nil || r.StatusCode != 200 {
		t.Fatalf("/v1/models failed: %v %v", err, r)
	}
	r.Body.Close()

	genReq, _ := http.NewRequest("POST", srv.URL+"/v1/images/generations",
		strings.NewReader(`{"model":"gpt-image-2","prompt":"a cute cat","size":"1024x1536","quality":"high","output_format":"jpeg","n":2}`))
	genReq.Header.Set("Authorization", "Bearer "+keyRes.Key)
	genReq.Header.Set("Content-Type", "application/json")
	r, err = hc.Do(genReq)
	if err != nil || r.StatusCode != 200 {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("generations failed: %v status=%d body=%s", err, r.StatusCode, b)
	}
	var genRes struct {
		Data []struct {
			B64 string `json:"b64_json"`
		} `json:"data"`
		OutputFormat string `json:"output_format"`
		Size         string `json:"size"`
		Quality      string `json:"quality"`
	}
	json.NewDecoder(r.Body).Decode(&genRes)
	r.Body.Close()
	if len(genRes.Data) != 2 || genRes.OutputFormat != "jpeg" || genRes.Size != "16x16" || genRes.Quality != "high" {
		t.Fatalf("unexpected genRes: %+v", genRes)
	}
	rawImg, _ := base64.StdEncoding.DecodeString(genRes.Data[0].B64)
	if detectFormat(rawImg) != "jpeg" {
		t.Fatalf("expected jpeg bytes, got %s", detectFormat(rawImg))
	}

	urlReq, _ := http.NewRequest("POST", srv.URL+"/v1/images/generations",
		strings.NewReader(`{"model":"gpt-image-2","prompt":"sunset","response_format":"url"}`))
	urlReq.Header.Set("Authorization", "Bearer "+keyRes.Key)
	r, _ = hc.Do(urlReq)
	var urlRes struct {
		Data []struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	json.NewDecoder(r.Body).Decode(&urlRes)
	r.Body.Close()
	if len(urlRes.Data) != 1 || !strings.Contains(urlRes.Data[0].URL, "/images/") {
		t.Fatalf("unexpected urlRes: %+v", urlRes)
	}
	imgR, err := hc.Get(urlRes.Data[0].URL)
	if err != nil || imgR.StatusCode != 200 {
		t.Fatalf("download generated image url failed: %v %v", err, imgR)
	}
	imgR.Body.Close()

	sseReq, _ := http.NewRequest("POST", srv.URL+"/v1/images/generations",
		strings.NewReader(`{"model":"gpt-image-2","prompt":"stream test","stream":true}`))
	sseReq.Header.Set("Authorization", "Bearer "+keyRes.Key)
	r, _ = hc.Do(sseReq)
	sseBody, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if !strings.Contains(string(sseBody), "event: image_generation.completed") {
		t.Fatalf("unexpected sse body: %s", sseBody)
	}

	// 超出 2048x2048 应直接返回 400 提示不支持超过，不消耗令牌
	bigReq, _ := http.NewRequest("POST", srv.URL+"/v1/images/generations",
		strings.NewReader(`{"model":"gpt-image-2","prompt":"too big","size":"2049x2048"}`))
	bigReq.Header.Set("Authorization", "Bearer "+keyRes.Key)
	r, err = hc.Do(bigReq)
	if err != nil || r.StatusCode != 400 {
		t.Fatalf("expected 400 for oversized request, got err=%v status=%v", err, r)
	}
	bigBody, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if !strings.Contains(string(bigBody), "exceeds maximum supported size 2048x2048") {
		t.Fatalf("unexpected oversized error body: %s", bigBody)
	}

	// /v1/images/edits 需要 multipart/form-data，JSON 请求直接 400
	editReq, _ := http.NewRequest("POST", srv.URL+"/v1/images/edits", strings.NewReader(`{}`))
	editReq.Header.Set("Authorization", "Bearer "+keyRes.Key)
	editReq.Header.Set("Content-Type", "application/json")
	r, err = hc.Do(editReq)
	if err != nil || r.StatusCode != 400 {
		t.Fatalf("expected 400 for /v1/images/edits, got err=%v status=%v", err, r)
	}
	editBody, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if !strings.Contains(string(editBody), "multipart/form-data") {
		t.Fatalf("unexpected edits error body: %s", editBody)
	}

	time.Sleep(150 * time.Millisecond)
	r = adminReq("GET", "/admin/api/overview", "")
	var ov struct {
		Pool  pool.Summary `json:"pool"`
		Today struct {
			Total   int `json:"total"`
			Success int `json:"success"`
		} `json:"today"`
	}
	json.NewDecoder(r.Body).Decode(&ov)
	r.Body.Close()
	if ov.Pool.Active != 1 || ov.Pool.Invalid != 1 || ov.Pool.Exhausted != 1 {
		t.Fatalf("unexpected pool summary: %+v", ov.Pool)
	}
	if ov.Today.Success != 4 {
		t.Fatalf("expected 4 successful images today, got %+v", ov.Today)
	}
}

func TestStoreMigrationAndGracefulClose(t *testing.T) {
	dir := t.TempDir()
	s := store.Open(dir)
	var ver int
	if err := s.R.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil || ver != store.LatestSchemaVersion() {
		t.Fatalf("expected schema version %d, got %d (err=%v)", store.LatestSchemaVersion(), ver, err)
	}
	for i := 0; i < 20; i++ {
		s.Async(func(tx *sql.Tx) {
			store.ExecTx(tx, `INSERT INTO logs(ts,endpoint,model,status) VALUES(1,'generations','gpt-image-2',200)`)
		})
	}
	s.Close()

	s2 := store.Open(dir)
	defer s2.Close()
	var cnt int
	if err := s2.R.QueryRow(`SELECT COUNT(*) FROM logs`).Scan(&cnt); err != nil || cnt != 20 {
		t.Fatalf("expected 20 persisted logs after Close, got %d (err=%v)", cnt, err)
	}
}

func TestImageEditsAsync(t *testing.T) {
	samplePNG := makePNG(24, 16)
	var gotModel, gotPrompt string
	var gotImages int
	up := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/async/images/edits":
			_ = r.ParseMultipartForm(10 << 20)
			gotModel = r.FormValue("model")
			gotPrompt = r.FormValue("prompt")
			gotImages = len(r.MultipartForm.File["image"])
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"task_id": "task-1", "status": "waiting",
				"urls": map[string]string{"get": "http://" + r.Host + "/v1/task/task-1"},
			})
		case r.URL.Path == "/v1/task/task-1":
			json.NewEncoder(w).Encode(map[string]any{
				"status": "success",
				"output": map[string]string{"file_url": "http://" + r.Host + "/files/task-1.png"},
			})
		case r.URL.Path == "/files/task-1.png":
			w.Header().Set("Content-Type", "image/png")
			w.Write(samplePNG)
		default:
			w.WriteHeader(401)
		}
	}
	srv, cleanup := newTestServer(t, up)
	defer cleanup()
	hc := srv.Client()

	resp, err := hc.Post(srv.URL+"/admin/api/login", "application/json", strings.NewReader(`{"password":"secret"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("login failed: %v", err)
	}
	cookies := resp.Cookies()
	resp.Body.Close()
	adminReq := func(method, path, body string) *http.Response {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for _, c := range cookies {
			req.AddCookie(c)
		}
		r, err := hc.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return r
	}
	r := adminReq("POST", "/admin/api/tokens", `{"tokens":"good-tok","name":"edit"}`)
	var addRes struct{ Added int }
	json.NewDecoder(r.Body).Decode(&addRes)
	r.Body.Close()
	if addRes.Added != 1 {
		t.Fatalf("expected 1 token added, got %d", addRes.Added)
	}
	r = adminReq("POST", "/admin/api/keys", `{"name":"edit-client"}`)
	var keyRes auth.APIKey
	json.NewDecoder(r.Body).Decode(&keyRes)
	r.Body.Close()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("prompt", "把背景换成蓝色")
	_ = mw.WriteField("size", "512x512")
	part, _ := mw.CreateFormFile("image", "in.png")
	_, _ = part.Write(samplePNG)
	_ = mw.Close()

	req, _ := http.NewRequest("POST", srv.URL+"/v1/images/edits", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+keyRes.Key)
	res, err := hc.Do(req)
	if err != nil {
		t.Fatalf("edits request failed: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("expected 200 for async edits, got %d: %s", res.StatusCode, body)
	}
	var payload struct {
		Data []struct {
			B64 string `json:"b64_json"`
		} `json:"data"`
		Quality string `json:"quality"`
		Size    string `json:"size"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || len(payload.Data) == 0 || payload.Data[0].B64 == "" {
		t.Fatalf("unexpected edits response: %s", body)
	}
	if gotModel != "Qwen-Image-Edit-2511" {
		t.Fatalf("unexpected model forwarded upstream: %q", gotModel)
	}
	if gotPrompt != "把背景换成蓝色" || gotImages != 1 {
		t.Fatalf("unexpected forwarded form: prompt=%q images=%d", gotPrompt, gotImages)
	}
	if payload.Size != "24x16" {
		t.Fatalf("expected actual output size 24x16, got %q", payload.Size)
	}
}
