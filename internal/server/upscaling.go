package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"giteeai2api/internal/pool"
	"giteeai2api/internal/upstream"
)

const maxUpscaleInputBytes int64 = 20 << 20

func (s *Server) handleUpscaling(w http.ResponseWriter, hr *http.Request) {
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
	if !parseImageMultipart(w, hr, maxUpscaleInputBytes+(1<<20), s.cfg) {
		return
	}
	defer hr.MultipartForm.RemoveAll()
	s.processUpscaling(w, hr, keyID, "upscaling")
}

// processUpscaling shares a synchronous pipeline across the native and edits routes.
// Only submission belongs inside withToken: a successful inference is never replayed
// because a result download, decoding, validation or cache write subsequently fails.
func (s *Server) processUpscaling(w http.ResponseWriter, hr *http.Request, keyID int64, endpoint string) {
	field := func(k string) string {
		values := hr.MultipartForm.Value[k]
		if len(values) == 0 {
			return ""
		}
		return strings.TrimSpace(values[0])
	}
	invalid := func(code, msg string) { writeErr(w, 400, "invalid_request_error", code, msg) }
	for k, values := range hr.MultipartForm.Value {
		if len(values) != 1 {
			invalid("invalid_value", "Duplicate form field: "+k)
			return
		}
	}
	model := field("model")
	if model == "" || !s.cfg.IsUpscaleModel(model) {
		invalid("model_not_supported", "An enabled upscaling model is required (Real-ESRGAN).")
		return
	}
	for k, values := range hr.MultipartForm.Value {
		v := strings.TrimSpace(values[0])
		switch k {
		case "model", "image", "response_format", "size", "output_format", "output_compression", "prompt", "user":
		case "n":
			if v != "" && v != "1" {
				invalid("unsupported_parameter", "Upscaling supports only n=1.")
				return
			}
		case "stream":
			if v != "" && v != "false" {
				invalid("unsupported_parameter", "Streaming is not supported for upscaling.")
				return
			}
		case "mask":
			invalid("unsupported_parameter", "Masks are not supported for upscaling.")
			return
		case "quality", "background":
			if v != "" && v != "auto" {
				invalid("unsupported_parameter", k+" is not supported for upscaling.")
				return
			}
		default:
			if v != "" {
				invalid("unsupported_parameter", "Unsupported upscaling parameter: "+k)
				return
			}
		}
	}
	responseFormat := field("response_format")
	if responseFormat == "" {
		responseFormat = "b64_json"
	}
	if responseFormat != "b64_json" && responseFormat != "url" {
		invalid("invalid_value", "response_format must be b64_json or url.")
		return
	}
	outputFormat := strings.ToLower(field("output_format"))
	if outputFormat == "jpg" {
		outputFormat = "jpeg"
	}
	if outputFormat != "" && outputFormat != "png" && outputFormat != "jpeg" {
		invalid("unsupported_parameter", "output_format must be png or jpeg; omit it to preserve the upstream format.")
		return
	}
	var compression *int
	if v := field("output_compression"); v != "" {
		q, err := strconv.Atoi(v)
		if err != nil || q < 1 || q > 100 || outputFormat != "jpeg" {
			invalid("invalid_value", "output_compression requires output_format=jpeg and an integer from 1 to 100.")
			return
		}
		compression = &q
	}
	files := append(hr.MultipartForm.File["image"][:len(hr.MultipartForm.File["image"]):len(hr.MultipartForm.File["image"])], hr.MultipartForm.File["image[]"]...)
	for k, fs := range hr.MultipartForm.File {
		if len(fs) > 0 && k != "image" && k != "image[]" {
			invalid("unsupported_parameter", "Unsupported file field: "+k)
			return
		}
	}
	sourceURL := field("image")
	if len(files) > 1 || (len(files) == 1 && sourceURL != "") || (len(files) == 0 && sourceURL == "") {
		invalid("invalid_value", "Provide exactly one image file or one HTTP/HTTPS image URL, not both.")
		return
	}
	var formBytes int64
	for _, vs := range hr.MultipartForm.Value {
		for _, v := range vs {
			formBytes += int64(len(v))
		}
	}
	if formBytes > 1<<20 {
		invalid("invalid_value", "Form fields exceed 1MiB.")
		return
	}
	if len(files) == 1 && files[0].Size > maxUpscaleInputBytes {
		writeErr(w, 413, "invalid_request_error", "image_too_large", "Input image must not exceed 20MiB.")
		return
	}
	// Bound all image decoding, upstream execution and output conversion to one
	// concurrent upscale per server; regular image generation is unaffected.
	select {
	case s.upscaleSlots <- struct{}{}:
		defer func() { <-s.upscaleSlots }()
	default:
		writeErr(w, 429, "rate_limit_error", "upscaling_busy", "An upscale is already running; retry later.")
		return
	}
	var input []byte
	var err error
	if len(files) == 1 {
		f, e := files[0].Open()
		if e != nil {
			invalid("invalid_value", "Cannot open input image.")
			return
		}
		input, err = io.ReadAll(io.LimitReader(f, maxUpscaleInputBytes+1))
		_ = f.Close()
	} else {
		input, err = s.downloadImage(hr.Context(), sourceURL, maxUpscaleInputBytes)
	}
	if err != nil {
		invalid("invalid_image", "Cannot read input image: "+err.Error())
		return
	}
	if int64(len(input)) > maxUpscaleInputBytes {
		writeErr(w, 413, "invalid_request_error", "image_too_large", "Input image must not exceed 20MiB.")
		return
	}
	releaseExecution, slotErr := s.executionSlot(hr.Context())
	if slotErr != nil {
		writeErr(w, 499, "server_error", "canceled", "Request canceled.")
		return
	}
	defer releaseExecution()
	maxSide := s.cfg.UpscaleOutputSide()
	iw, ih, inputFormat, err := validateUpscaleImage(input, maxSide/4)
	if err != nil {
		invalid("invalid_image", err.Error())
		return
	}
	ow, oh := iw*4, ih*4
	if err := validateUpscaleSize(field("size"), ow, oh); err != nil {
		invalid("invalid_value", err.Error())
		return
	}
	target := s.cfg.ResolveModel(model)
	start := time.Now()
	meta := logMeta{keyID: keyID, endpoint: endpoint, model: model, upstream: target, size: fmt.Sprintf("%dx%d", ow, oh)}
	file := upstream.UploadFile{Field: "image", Filename: "input." + extOf(inputFormat), ContentType: "image/" + inputFormat, Data: input}
	raw, tokenID, attempts, err := s.withToken(hr.Context(), func(ctx context.Context, token string) ([]byte, error) {
		return s.up.SubmitUpscale(ctx, token, target, file)
	})
	var data []byte
	if err == nil {
		var result upstream.UpscaleResult
		result, err = upstream.ParseUpscaleResult(raw)
		if err == nil {
			data = result.Data
			if result.URL != "" {
				// Retrying a download is safe; it must never re-enter inference submission.
				for i := 0; i < 2; i++ {
					data, err = s.downloadImage(hr.Context(), result.URL, upstream.MaxUpscaleImageBytes)
					if err == nil || hr.Context().Err() != nil {
						break
					}
				}
			}
		}
		if err != nil {
			err = upscaleResultError("Cannot read upstream upscale result.")
		}
	}
	var actualFormat string
	if err == nil {
		var aw, ah int
		aw, ah, actualFormat, err = validateUpscaleImage(data, maxSide)
		if err == nil && (aw != ow || ah != oh) {
			err = fmt.Errorf("upstream output %dx%d does not match required 4x size %dx%d", aw, ah, ow, oh)
		}
		if err != nil {
			err = upscaleResultError(err.Error())
		}
	}
	if err == nil && outputFormat != "" && (outputFormat != actualFormat || compression != nil) {
		data, err = encodeUpscaleImage(data, outputFormat, compression)
		if err != nil || int64(len(data)) > upstream.MaxUpscaleImageBytes {
			err = upscaleResultError("Cannot encode requested output format within the output byte limit.")
		} else {
			actualFormat = outputFormat
		}
	}
	var item map[string]any
	if err == nil {
		item, err = s.imageItem(hr, &ImageReq{ResponseFormat: responseFormat}, result{data: data, format: actualFormat})
	}
	s.logReq(meta, tokenID, attempts, time.Since(start), err)
	if err != nil {
		st, typ, code, msg := errInfo(err)
		writeErr(w, st, typ, code, msg)
		return
	}
	writeJSON(w, 200, map[string]any{
		"created": time.Now().Unix(), "data": []map[string]any{item},
		"size": fmt.Sprintf("%dx%d", ow, oh), "input_size": fmt.Sprintf("%dx%d", iw, ih),
		"scale": 4, "output_format": actualFormat,
	})
}

func upscaleResultError(msg string) error {
	return &upstream.Error{Status: 502, Msg: msg, Out: pool.OutTransient, NoRetry: true}
}

// Header checks precede full decoding, so malicious dimensions cannot allocate
// an unbounded bitmap. Full decoding rejects truncated or invalid image bodies.
func validateUpscaleImage(data []byte, maxSide int) (int, int, string, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, "", errors.New("Invalid PNG, JPEG or WebP image.")
	}
	if format != "png" && format != "jpeg" && format != "webp" {
		return 0, 0, "", errors.New("Only PNG, JPEG and WebP are supported.")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxSide || cfg.Height > maxSide {
		return 0, 0, "", fmt.Errorf("Image %dx%d exceeds the allowed per-side maximum %d (upscale output is limited to 4096x4096)", cfg.Width, cfg.Height, maxSide)
	}
	img, decodedFormat, err := image.Decode(bytes.NewReader(data))
	if err != nil || decodedFormat != format || img.Bounds().Dx() != cfg.Width || img.Bounds().Dy() != cfg.Height {
		return 0, 0, "", errors.New("Invalid or truncated image data.")
	}
	return cfg.Width, cfg.Height, format, nil
}

func encodeUpscaleImage(data []byte, format string, compression *int) ([]byte, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	switch format {
	case "jpeg":
		quality := 90
		if compression != nil {
			quality = *compression
		}
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality})
	case "png":
		err = (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&buf, img)
	default:
		return nil, errors.New("unsupported output format")
	}
	return buf.Bytes(), err
}

func validateUpscaleSize(value string, w, h int) error {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" || value == "auto" {
		return nil
	}
	ws, hs, ok := strings.Cut(value, "x")
	vw, e1 := strconv.Atoi(ws)
	vh, e2 := strconv.Atoi(hs)
	if !ok || e1 != nil || e2 != nil || vw != w || vh != h {
		return fmt.Errorf("size must be auto or the exact 4x input dimensions %dx%d; images are never resized automatically", w, h)
	}
	return nil
}
