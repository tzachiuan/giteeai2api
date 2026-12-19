package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"giteeai2api/internal/config"
	"giteeai2api/internal/pool"
	"giteeai2api/internal/store"
	"giteeai2api/internal/upstream"
)

type ImageReq struct {
	Model             string            `json:"model"`
	Prompt            string            `json:"prompt"`
	N                 int               `json:"n"`
	Size              string            `json:"size"`
	Quality           string            `json:"quality"`
	ResponseFormat    string            `json:"response_format"`
	OutputFormat      string            `json:"output_format"`
	OutputCompression *int              `json:"output_compression"`
	Background        string            `json:"background"`
	Stream            bool              `json:"stream"`
	PartialImages     int               `json:"partial_images"`
	Moderation        string            `json:"moderation"`
	Style             string            `json:"style"`
	User              string            `json:"user"`
	NegativePrompt    string            `json:"negative_prompt"`
	Steps             int               `json:"num_inference_steps"`
	GuidanceScale     *float64          `json:"guidance_scale"`
	Seed              *int64            `json:"seed"`
	Images            []json.RawMessage `json:"images"`
	Mask              json.RawMessage   `json:"mask"`

	width, height int
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(30 * time.Second))
	defer controller.SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, typ, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{
		"message": msg, "type": typ, "param": nil, "code": nilIfEmpty(code),
	}})
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func errInfo(err error) (status int, typ, code, msg string) {
	var ue *upstream.Error
	switch {
	case errors.Is(err, pool.ErrNoToken):
		return 503, "server_error", "no_available_token", "No available upstream token, please try again later."
	case errors.Is(err, pool.ErrBusy):
		return 429, "rate_limit_error", "rate_limit_exceeded", "Server is busy, please retry later."
	case errors.As(err, &ue):
		if ue.Out == pool.OutClient {
			st := ue.Status
			if st < 400 || st >= 500 {
				st = 400
			}
			return st, "invalid_request_error", "upstream_rejected", ue.Msg
		}
		return 502, "server_error", "upstream_error", ue.Msg
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return 499, "server_error", "canceled", err.Error()
	}
	return 500, "server_error", "", err.Error()
}

func (s *Server) normalize(r *ImageReq) error {
	r.Prompt = strings.TrimSpace(r.Prompt)
	if r.Prompt == "" {
		return errors.New("'prompt' is required")
	}
	if len([]rune(r.Prompt)) > 32000 {
		return errors.New("'prompt' is too long, maximum is 32000 characters")
	}
	if r.Model == "" {
		r.Model = s.cfg.DefaultModel
	}
	if r.N == 0 {
		r.N = 1
	}
	if r.N < 1 || r.N > 10 {
		return errors.New("'n' must be between 1 and 10")
	}
	if err := s.normalizeQuality(r); err != nil {
		return err
	}
	if r.ResponseFormat == "" {
		r.ResponseFormat = "b64_json"
	}
	if r.ResponseFormat != "b64_json" && r.ResponseFormat != "url" {
		return fmt.Errorf("invalid 'response_format': %q", r.ResponseFormat)
	}
	switch r.OutputFormat {
	case "":
		r.OutputFormat = "png"
	case "jpg":
		r.OutputFormat = "jpeg"
	case "png", "jpeg", "webp":
	default:
		return fmt.Errorf("invalid 'output_format': %q", r.OutputFormat)
	}
	if r.Background == "" || r.Background == "auto" || r.Background == "transparent" {
		r.Background = "opaque"
	}
	if r.Steps <= 0 {
		r.Steps = s.cfg.QualitySteps[r.Quality]
	}
	if r.NegativePrompt == "" {
		r.NegativePrompt = s.cfg.DefaultNegative
	}
	var err error
	r.width, r.height, err = s.parseSize(r.Size)
	return err
}

func (s *Server) normalizeQuality(r *ImageReq) error {
	switch q := strings.ToLower(strings.TrimSpace(r.Quality)); q {
	case "", "auto", "standard":
		r.Quality = "medium"
	case "hd":
		r.Quality = "high"
	case "low", "medium", "high", "xhigh", "max":
		r.Quality = q
	default:
		return fmt.Errorf("invalid 'quality': %q", r.Quality)
	}
	return nil
}

func (s *Server) parseSize(raw string) (int, int, error) {
	str := strings.ToLower(strings.TrimSpace(raw))
	if str == "" || str == "auto" {
		str = s.cfg.DefaultSize
	}
	str = strings.NewReplacer("*", "x", "×", "x", " ", "").Replace(str)
	ws, hs, ok := strings.Cut(str, "x")
	w, e1 := strconv.Atoi(ws)
	h, e2 := strconv.Atoi(hs)
	if !ok || e1 != nil || e2 != nil || w <= 0 || h <= 0 {
		return 0, 0, fmt.Errorf("invalid 'size': %q, expected format like 1024x1024 or auto", str)
	}
	if w > s.cfg.MaxSide || h > s.cfg.MaxSide {
		return 0, 0, fmt.Errorf("invalid 'size': %dx%d exceeds maximum supported size %dx%d", w, h, s.cfg.MaxSide, s.cfg.MaxSide)
	}
	if r := float64(max(w, h)) / float64(min(w, h)); r > 3 {
		return 0, 0, errors.New("invalid 'size': aspect ratio must not exceed 3:1")
	}
	align := func(v int) int { return min(max((v+8)/16*16, 256), s.cfg.MaxSide) }
	return align(w), align(h), nil
}

func estimateUsage(r *ImageReq, images, inputImages int) map[string]any {
	text := (len(r.Prompt) + 3) / 4
	imgIn := inputImages * 323
	per := map[string]float64{"low": 272, "medium": 1056, "high": 4160, "xhigh": 8192, "max": 16384}[r.Quality]
	out := int(per*float64(r.width*r.height)/(1024*1024)) * images
	return map[string]any{
		"input_tokens":         text + imgIn,
		"input_tokens_details": map[string]int{"text_tokens": text, "image_tokens": imgIn},
		"output_tokens":        out,
		"total_tokens":         text + imgIn + out,
	}
}

type callFn func(ctx context.Context, token string) ([]byte, error)

func (s *Server) withToken(ctx context.Context, call callFn) (img []byte, tokenID int64, attempts int, err error) {
	tried := map[int64]bool{}
	for attempts < s.cfg.MaxRetries+1 {
		t, e := s.pool.Acquire(ctx, tried)
		if e != nil {
			if err == nil {
				err = e
			}
			return
		}
		attempts++
		tokenID = t.ID
		b, e := call(ctx, t.Value)
		if e == nil {
			s.pool.Release(t, pool.OutOK, "")
			return b, tokenID, attempts, nil
		}
		var ue *upstream.Error
		if !errors.As(e, &ue) {
			ue = &upstream.Error{Status: 502, Msg: e.Error(), Out: pool.OutTransient}
		}
		s.pool.Release(t, ue.Out, ue.Msg)
		err = ue
		if !ue.Retryable() {
			return
		}
		tried[t.ID] = true
	}
	return
}

type logMeta struct {
	keyID    int64
	endpoint string
	model    string
	upstream string
	size     string
}

type result struct {
	data          []byte
	format        string
	err           error
	width, height int
}

func (s *Server) logReq(m logMeta, tokenID int64, attempts int, d time.Duration, err error) {
	status, errMsg := 200, ""
	if err != nil {
		status, _, _, errMsg = errInfo(err)
	}
	ts := time.Now().Unix()
	s.store.Async(func(tx *sql.Tx) {
		store.ExecTx(tx, `INSERT INTO logs(ts,key_id,token_id,endpoint,model,upstream_model,size,status,latency_ms,attempts,error)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)`, ts, m.keyID, tokenID, m.endpoint, m.model, m.upstream, m.size,
			status, d.Milliseconds(), attempts, truncate(errMsg, 500))
	})
}

func (s *Server) baseURL(r *http.Request) string {
	if s.cfg.PublicBaseURL != "" {
		return s.cfg.PublicBaseURL
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	return scheme + "://" + host
}

func (s *Server) imageItem(hr *http.Request, r *ImageReq, rs result) (map[string]any, error) {
	item := map[string]any{}
	if r.ResponseFormat == "url" {
		b := make([]byte, 16)
		rand.Read(b)
		name := hex.EncodeToString(b) + "." + extOf(rs.format)
		if err := os.WriteFile(filepath.Join(s.cfg.DataDir, "images", name), rs.data, 0o644); err != nil {
			return nil, err
		}
		item["url"] = s.baseURL(hr) + "/images/" + name
	} else {
		item["b64_json"] = base64.StdEncoding.EncodeToString(rs.data)
	}
	if r.Model == "dall-e-3" {
		item["revised_prompt"] = r.Prompt
	}
	return item, nil
}

func (s *Server) respond(w http.ResponseWriter, hr *http.Request, r *ImageReq, results []result, inputImages int) {
	var items []map[string]any
	var firstErr error
	format := r.OutputFormat
	for _, rs := range results {
		if rs.err != nil {
			if firstErr == nil {
				firstErr = rs.err
			}
			continue
		}
		item, err := s.imageItem(hr, r, rs)
		if err != nil {
			firstErr = err
			continue
		}
		if len(items) == 0 {
			r.width, r.height = rs.width, rs.height
		}
		if rs.width > 0 {
			item["size"] = fmt.Sprintf("%dx%d", rs.width, rs.height)
		}
		item["output_format"] = rs.format
		format = rs.format
		items = append(items, item)
	}
	if len(items) == 0 {
		st, typ, code, msg := errInfo(firstErr)
		writeErr(w, st, typ, code, msg)
		return
	}
	writeJSON(w, 200, map[string]any{
		"created":       time.Now().Unix(),
		"data":          items,
		"background":    r.Background,
		"output_format": format,
		"quality":       r.Quality,
		"size":          fmt.Sprintf("%dx%d", r.width, r.height),
		"usage":         estimateUsage(r, len(items), inputImages),
	})
}

func (s *Server) stream(w http.ResponseWriter, r *ImageReq, prefix string, inputImages int, run func(onDone func(int, result))) {
	fl, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	var mu sync.Mutex
	send := func(event string, v any) {
		b, _ := json.Marshal(v)
		mu.Lock()
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(30 * time.Second))
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		if fl != nil {
			fl.Flush()
		}
		mu.Unlock()
	}
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				mu.Lock()
				_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(30 * time.Second))
				io.WriteString(w, ": ping\n\n")
				if fl != nil {
					fl.Flush()
				}
				mu.Unlock()
			}
		}
	}()
	run(func(i int, rs result) {
		if rs.err != nil {
			_, typ, code, msg := errInfo(rs.err)
			send("error", map[string]any{"type": "error", "error": map[string]any{"type": typ, "code": code, "message": msg}})
			return
		}
		ev := prefix + ".completed"
		send(ev, map[string]any{
			"type":          ev,
			"b64_json":      base64.StdEncoding.EncodeToString(rs.data),
			"created_at":    time.Now().Unix(),
			"size":          fmt.Sprintf("%dx%d", rs.width, rs.height),
			"quality":       r.Quality,
			"background":    r.Background,
			"output_format": rs.format,
			"usage":         estimateUsageAtSize(r, rs.width, rs.height, inputImages),
		})
	})
	close(done)
	<-stopped
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
}

func (s *Server) handleGenerations(w http.ResponseWriter, hr *http.Request) {
	keyID, ok := s.keys.Auth(hr)
	if !ok {
		writeErr(w, 401, "invalid_request_error", "invalid_api_key", "Incorrect API key provided.")
		return
	}
	release, admitted := s.imageAdmission(w, hr)
	if !admitted {
		return
	}
	defer release()
	var r ImageReq
	if err := decodeImageJSON(w, hr, &r); err != nil {
		writeErr(w, 400, "invalid_request_error", "invalid_json", "Invalid JSON body: "+err.Error())
		return
	}
	model := strings.TrimSpace(r.Model)
	if model == "" {
		model = s.cfg.DefaultModel
	}
	if config.IsUpscaleName(s.cfg.ResolveModel(model)) {
		writeErr(w, 400, "invalid_request_error", "model_capability_mismatch", "Upscaling requires an input image; use POST /v1/images/upscaling or /v1/images/edits.")
		return
	}
	if err := s.normalize(&r); err != nil {
		writeErr(w, 400, "invalid_request_error", "invalid_value", err.Error())
		return
	}
	if !s.cfg.ModelInfoFor(r.Model).Supports("generation") {
		writeErr(w, 400, "invalid_request_error", "model_capability_mismatch",
			fmt.Sprintf("Model %q only supports image edits, please use POST /v1/images/edits.", r.Model))
		return
	}
	upModel := s.cfg.ModelInfoFor(r.Model).UpstreamModel
	body := upstream.GenParams{Model: upModel, Prompt: r.Prompt, Negative: r.NegativePrompt, Width: r.width, Height: r.height,
		Steps: r.Steps, Guidance: r.GuidanceScale, Seed: r.Seed}.Body()
	call := s.generationCall(body)
	meta := logMeta{keyID: keyID, endpoint: "generations", model: r.Model, upstream: upModel, size: fmt.Sprintf("%dx%d", r.width, r.height)}
	if r.Stream {
		s.stream(w, &r, "image_generation", 0, func(onDone func(int, result)) { s.runImageJobs(hr.Context(), &r, meta, call, onDone) })
		return
	}
	s.respond(w, hr, &r, s.runImageJobs(hr.Context(), &r, meta, call, nil), 0)
}

func (s *Server) handleEdits(w http.ResponseWriter, hr *http.Request) {
	keyID, ok := s.keys.Auth(hr)
	if !ok {
		writeErr(w, 401, "invalid_request_error", "invalid_api_key", "Incorrect API key provided.")
		return
	}
	release, admitted := s.imageAdmission(w, hr)
	if !admitted {
		return
	}
	defer release()
	if !parseImageMultipart(w, hr, 65<<20, s.cfg) {
		return
	}
	defer hr.MultipartForm.RemoveAll()
	field := func(k string) string {
		if vs := hr.MultipartForm.Value[k]; len(vs) > 0 {
			return strings.TrimSpace(vs[0])
		}
		return ""
	}

	var r ImageReq
	r.Prompt = field("prompt")
	r.Model = field("model")
	if config.IsUpscaleName(s.cfg.ResolveModel(r.Model)) {
		s.processUpscaling(w, hr, keyID, "edits")
		return
	}
	r.Size = field("size")
	r.Quality = field("quality")
	r.ResponseFormat = field("response_format")
	r.OutputFormat = field("output_format")
	r.Background = field("background")
	r.User = field("user")
	r.NegativePrompt = field("negative_prompt")
	if v := field("n"); v != "" {
		r.N, _ = strconv.Atoi(v)
	}
	if v := field("num_inference_steps"); v != "" {
		r.Steps, _ = strconv.Atoi(v)
	}
	if field("stream") == "true" {
		writeErr(w, 400, "invalid_request_error", "unsupported_parameter", "'stream' is not supported for /v1/images/edits yet")
		return
	}

	if r.Model == "" {
		r.Model = s.cfg.EditModel
	}
	if !s.cfg.ModelInfoFor(r.Model).Supports("edits") || config.IsUpscaleName(s.cfg.ResolveModel(r.Model)) {
		writeErr(w, 400, "invalid_request_error", "model_not_supported",
			fmt.Sprintf("Model %q is not enabled for image edits. Enabled models: %s", r.Model, strings.Join(s.cfg.AsyncEditModels, ", ")))
		return
	}
	if r.Prompt == "" {
		writeErr(w, 400, "invalid_request_error", "invalid_value", "'prompt' is required")
		return
	}
	if len([]rune(r.Prompt)) > 32000 {
		writeErr(w, 400, "invalid_request_error", "invalid_value", "'prompt' is too long, maximum is 32000 characters")
		return
	}
	if r.N == 0 {
		r.N = 1
	}
	if r.N < 1 || r.N > 10 {
		writeErr(w, 400, "invalid_request_error", "invalid_value", "'n' must be between 1 and 10")
		return
	}
	if err := s.normalizeQuality(&r); err != nil {
		writeErr(w, 400, "invalid_request_error", "invalid_value", err.Error())
		return
	}
	if r.ResponseFormat == "" {
		r.ResponseFormat = "b64_json"
	}
	if r.ResponseFormat != "b64_json" && r.ResponseFormat != "url" {
		writeErr(w, 400, "invalid_request_error", "invalid_value", fmt.Sprintf("invalid 'response_format': %q", r.ResponseFormat))
		return
	}
	switch r.OutputFormat {
	case "":
		r.OutputFormat = "png"
	case "jpg":
		r.OutputFormat = "jpeg"
	case "png", "jpeg", "webp":
	default:
		writeErr(w, 400, "invalid_request_error", "invalid_value", fmt.Sprintf("invalid 'output_format': %q", r.OutputFormat))
		return
	}
	if r.Background == "transparent" {
		writeErr(w, 400, "invalid_request_error", "invalid_value", "'background': 'transparent' is not supported by the configured edit model")
		return
	}
	if r.Background == "" || r.Background == "auto" {
		r.Background = "opaque"
	}
	if r.Steps <= 0 {
		r.Steps = s.cfg.QualitySteps[r.Quality]
	}
	if r.Size != "" {
		ew, eh, e := s.parseSize(r.Size)
		if e != nil {
			writeErr(w, 400, "invalid_request_error", "invalid_value", e.Error())
			return
		}
		r.width, r.height = ew, eh
	}

	files := append([]*multipart.FileHeader{}, hr.MultipartForm.File["image"]...)
	files = append(files, hr.MultipartForm.File["image[]"]...)
	if len(files) == 0 {
		writeErr(w, 400, "invalid_request_error", "invalid_value", "'image' is required")
		return
	}
	if len(files) > 16 {
		writeErr(w, 400, "invalid_request_error", "invalid_value", "at most 16 input images are supported")
		return
	}
	var upFiles []upstream.UploadFile
	for _, fh := range files {
		if fh.Size > 50<<20 {
			writeErr(w, 400, "invalid_request_error", "invalid_value", "each input image must be smaller than 50MB")
			return
		}
		f, fe := fh.Open()
		if fe != nil {
			writeErr(w, 400, "invalid_request_error", "invalid_request", "cannot read uploaded image: "+fe.Error())
			return
		}
		data, re := io.ReadAll(io.LimitReader(f, (50<<20)+1))
		f.Close()
		if re != nil || len(data) > 50<<20 {
			writeErr(w, 400, "invalid_request_error", "invalid_request", "Cannot read bounded uploaded image.")
			return
		}
		if err := validateEditInput(data, s.cfg.MaxSide); err != nil {
			writeErr(w, 400, "invalid_request_error", "invalid_image", err.Error())
			return
		}
		upFiles = append(upFiles, upstream.UploadFile{Field: "image", Filename: fh.Filename, ContentType: http.DetectContentType(data), Data: data})
	}
	if masks := hr.MultipartForm.File["mask"]; len(masks) > 0 {
		fh := masks[0]
		if fh.Size > 4<<20 {
			writeErr(w, 400, "invalid_request_error", "invalid_value", "'mask' must be smaller than 4MB")
			return
		}
		f, err := fh.Open()
		if err != nil {
			writeErr(w, 400, "invalid_request_error", "invalid_image", "Cannot read mask.")
			return
		}
		data, err := io.ReadAll(io.LimitReader(f, (4<<20)+1))
		_ = f.Close()
		if err != nil || len(data) > 4<<20 {
			writeErr(w, 400, "invalid_request_error", "invalid_image", "Cannot read bounded mask.")
			return
		}
		if err = validateEditInput(data, s.cfg.MaxSide); err != nil {
			writeErr(w, 400, "invalid_request_error", "invalid_image", "Invalid mask image.")
			return
		}
		upFiles = append(upFiles, upstream.UploadFile{Field: "mask", Filename: fh.Filename, ContentType: http.DetectContentType(data), Data: data})
	}

	fields := map[string]string{"model": s.cfg.ResolveModel(r.Model), "prompt": r.Prompt}
	if r.Size != "" {
		fields["size"] = fmt.Sprintf("%dx%d", r.width, r.height)
	}
	if r.Steps > 0 {
		fields["num_inference_steps"] = strconv.Itoa(r.Steps)
	}
	if r.NegativePrompt != "" {
		fields["negative_prompt"] = r.NegativePrompt
	}

	call := s.asyncEditCall(fields, upFiles)
	meta := logMeta{keyID: keyID, endpoint: "edits", model: r.Model, upstream: "async/images/edits", size: r.Size}

	results := s.runImageJobs(hr.Context(), &r, meta, call, nil)
	if r.width == 0 {
		for _, rs := range results {
			if rs.err == nil {
				if ew, eh, ok := imageSize(rs.data); ok {
					r.width, r.height = ew, eh
				}
				break
			}
		}
	}
	s.respond(w, hr, &r, results, len(files))
}

func (s *Server) handleModels(w http.ResponseWriter, hr *http.Request) {
	if _, ok := s.keys.Auth(hr); !ok {
		writeErr(w, 401, "invalid_request_error", "invalid_api_key", "Incorrect API key provided.")
		return
	}
	data := make([]map[string]any, 0)
	for _, m := range s.cfg.ModelCatalog() {
		if !m.Enabled {
			continue
		}
		data = append(data, map[string]any{"id": m.ID, "object": "model", "created": 1700000000, "owned_by": "gitee-ai", "capabilities": m.Capabilities, "upstream_model": m.UpstreamModel, "max_output_side": m.MaxOutputSide})
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": data})
}
