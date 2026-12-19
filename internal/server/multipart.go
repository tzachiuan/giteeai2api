package server

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"time"

	"giteeai2api/internal/config"
)

// Parse bounded parts into a temporary normalized body before the standard
// parser creates FileHeaders. This enforces per-file limits while streaming,
// including when the model field follows the file. No queue or storage service
// is introduced: both temporary bodies are removed before the request returns.
func parseImageMultipart(w http.ResponseWriter, r *http.Request, maxBytes int64, configs ...*config.Config) bool {
	contentType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "multipart/form-data" || params["boundary"] == "" {
		writeErr(w, 400, "invalid_request_error", "invalid_request", "Image requests require multipart/form-data with a boundary.")
		return false
	}
	clear := readDeadline(w, 60*time.Second)
	defer clear()
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	originalBody := r.Body
	defer originalBody.Close()
	reader := multipart.NewReader(r.Body, params["boundary"])
	spool, err := os.CreateTemp("", "giteeai2api-upload-*")
	if err != nil {
		writeErr(w, 500, "server_error", "upload_error", "Cannot prepare bounded upload.")
		return false
	}
	defer spool.Close()
	defer os.Remove(spool.Name())
	writer := multipart.NewWriter(spool)
	fail := func(status int, msg string) bool {
		code := "invalid_request"
		if status == 413 {
			code = "image_too_large"
		}
		writeErr(w, status, "invalid_request_error", code, msg)
		return false
	}
	copyPart := func(dst io.Writer, src io.Reader, limit int64) (int64, error) {
		n, err := io.Copy(dst, io.LimitReader(src, limit+1))
		if err == nil && n > limit {
			err = &http.MaxBytesError{Limit: limit}
		}
		return n, err
	}
	oversized := func(err error) bool { var large *http.MaxBytesError; return errors.As(err, &large) }
	seen := map[string]bool{}
	var metadata, imageBytes int64
	imageCount, parts := 0, 0
	upscale := r.URL.Path == "/v1/images/upscaling"
	for {
		part, e := reader.NextPart()
		if e == io.EOF {
			break
		}
		if e != nil {
			if oversized(e) {
				return fail(413, "Multipart body exceeds byte limit.")
			}
			return fail(400, "Malformed multipart body.")
		}
		parts++
		if parts > 64 {
			return fail(400, "Too many multipart parts.")
		}
		name := part.FormName()
		if name == "" {
			return fail(400, "Every multipart part needs a field name.")
		}
		if part.FileName() == "" {
			if seen[name] {
				return fail(400, "Duplicate form field: "+name)
			}
			seen[name] = true
			raw, e := io.ReadAll(io.LimitReader(part, (1<<20)-metadata+1))
			metadata += int64(len(raw))
			if e != nil {
				if oversized(e) {
					return fail(413, "Multipart body exceeds byte limit.")
				}
				return fail(400, "Cannot read form field.")
			}
			if metadata > 1<<20 {
				return fail(413, "Form fields exceed 1MiB.")
			}
			if name == "model" {
				model := string(raw)
				if len(configs) > 0 {
					model = configs[0].ResolveModel(model)
				}
				if config.IsUpscaleName(model) {
					upscale = true
				}
			}
			if e = writer.WriteField(name, string(raw)); e != nil {
				return fail(500, "Cannot prepare form field.")
			}
		} else {
			limit := int64(50 << 20)
			switch name {
			case "image", "image[]":
				imageCount++
				if imageCount > 16 {
					return fail(400, "At most 16 input images are supported.")
				}
				if upscale {
					limit = maxUpscaleInputBytes
					if imageCount > 1 {
						return fail(400, "Upscaling accepts exactly one image.")
					}
				}
			case "mask":
				if seen["file:mask"] {
					return fail(400, "Only one mask is supported.")
				}
				seen["file:mask"] = true
				limit = 4 << 20
			default:
				return fail(400, "Unsupported file field: "+name)
			}
			output, e := writer.CreatePart(part.Header)
			if e != nil {
				return fail(400, "Invalid multipart headers.")
			}
			n, e := copyPart(output, part, limit)
			if name != "mask" {
				imageBytes += n
			}
			if e != nil {
				if oversized(e) {
					return fail(413, "Input file exceeds its byte limit.")
				}
				return fail(400, "Cannot read uploaded file.")
			}
		}
		if upscale && (imageCount > 1 || seen["file:mask"]) {
			return fail(400, "Upscaling accepts one image and no mask.")
		}
		if upscale && imageBytes > maxUpscaleInputBytes {
			return fail(413, "Upscaling input exceeds 20MiB.")
		}
		if imageBytes > 64<<20 {
			return fail(413, "Total input images exceed 64MiB.")
		}
		_ = part.Close()
	}
	if err = writer.Close(); err != nil {
		return fail(500, "Cannot finish bounded upload.")
	}
	if _, err = spool.Seek(0, io.SeekStart); err != nil {
		return fail(500, "Cannot read bounded upload.")
	}
	r.Body = io.NopCloser(spool)
	r.Header.Set("Content-Type", writer.FormDataContentType())
	r.MultipartForm = nil
	r.Form = nil
	r.PostForm = nil
	if err = r.ParseMultipartForm(2 << 20); err != nil {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
		return fail(400, "Cannot parse bounded multipart body.")
	}
	return true
}

func decodeImageJSON(w http.ResponseWriter, r *http.Request, v any) error {
	clear := readDeadline(w, 15*time.Second)
	defer clear()
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errors.New("body must contain one JSON object")
	}
	return nil
}
