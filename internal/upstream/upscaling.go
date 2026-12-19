package upstream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"

	"giteeai2api/internal/pool"
)

const (
	MaxImageResponseBytes = 112 << 20
	MaxImageBytes         = 80 << 20
	// Compatibility aliases for the existing superscale API.
	MaxUpscaleResponseBytes = MaxImageResponseBytes
	MaxUpscaleImageBytes    = MaxImageBytes
)

// UpscaleResult contains exactly one inline image or a URL to download separately.
type UpscaleResult struct {
	Data []byte
	URL  string
}

// SubmitUpscale performs one synchronous inference attempt. It returns the raw
// HTTP 200 body, without parsing or downloading, so callers can account for a
// successful upstream invocation before processing its result.
func (u *Client) SubmitUpscale(ctx context.Context, token, model string, file UploadFile) ([]byte, error) {
	clientError := func(msg string) ([]byte, error) {
		return nil, &Error{Status: http.StatusBadRequest, Msg: msg, Out: pool.OutClient, NoRetry: true}
	}
	if strings.TrimSpace(model) == "" || len(file.Data) == 0 {
		return clientError("upscaling requires a model and non-empty image")
	}
	name := file.Filename
	if name == "" {
		name = "image"
	}
	if strings.ContainsAny(name, "\r\n") {
		return clientError("invalid image filename")
	}
	contentType := file.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if _, _, err := mime.ParseMediaType(contentType); err != nil || strings.ContainsAny(contentType, "\r\n") {
		return clientError("invalid image content type")
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("model", model); err != nil {
		return clientError("cannot encode upscaling model")
	}
	if err := mw.WriteField("response_format", "url"); err != nil {
		return clientError("cannot encode upscaling response format")
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "image", "filename": name}))
	h.Set("Content-Type", contentType)
	part, err := mw.CreatePart(h)
	if err != nil {
		return clientError("cannot encode upscaling image")
	}
	if _, err := part.Write(file.Data); err != nil {
		return clientError("cannot encode upscaling image")
	}
	if err := mw.Close(); err != nil {
		return clientError("cannot finish upscaling request")
	}
	return u.submit(ctx, token, "/images/upscaling", mw.FormDataContentType(), body.Bytes(), MaxImageResponseBytes)
}

// ParseUpscaleResult validates the response shape and base64 without making any
// network requests or decoding an image format. Size/dimension validation of the
// actual image remains the caller's responsibility.
func ParseUpscaleResult(raw []byte) (UpscaleResult, error) {
	return ParseImageResult(raw)
}

// ParseImageResult shares the strict one-image envelope parser across routes.
// It does not decode pixels; callers must validate the actual image afterwards.
func ParseImageResult(raw []byte) (UpscaleResult, error) {
	return parseUpscaleResult(raw, MaxImageBytes)
}

// The private limit parameter lets tests cover exact base64 boundaries without
// allocating hundreds of MiB. Production always uses MaxUpscaleImageBytes.
func parseUpscaleResult(raw []byte, maxImageBytes int) (UpscaleResult, error) {
	fail := func(msg string) (UpscaleResult, error) {
		return UpscaleResult{}, errors.New("invalid image result: " + msg)
	}
	if len(raw) > MaxUpscaleResponseBytes {
		return fail("response exceeds size limit")
	}
	var envelope struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fail("malformed JSON")
	}
	if len(envelope.Data) != 1 || envelope.Data[0] == nil {
		return fail("expected exactly one data item")
	}
	item := envelope.Data[0]
	b64JSON, hasB64 := item["b64_json"]
	urlJSON, hasURL := item["url"]
	if hasB64 == hasURL {
		return fail("expected either b64_json or url, never both")
	}
	if hasB64 {
		var encoded string
		if err := json.Unmarshal(b64JSON, &encoded); err != nil || encoded == "" {
			return fail("empty or invalid base64 image")
		}
		if len(encoded) > base64.StdEncoding.EncodedLen(maxImageBytes) {
			return fail("image exceeds size limit")
		}
		if strings.ContainsAny(encoded, "\r\n") {
			return fail("invalid base64 image")
		}
		data, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil || len(data) == 0 {
			return fail("empty or invalid base64 image")
		}
		if len(data) > maxImageBytes {
			return fail("image exceeds size limit")
		}
		return UpscaleResult{Data: data}, nil
	}
	var imageURL string
	if err := json.Unmarshal(urlJSON, &imageURL); err != nil || imageURL == "" {
		return fail("empty or invalid image URL")
	}
	if _, err := parseDownloadURL(imageURL); err != nil {
		return fail("unsafe image URL")
	}
	return UpscaleResult{URL: imageURL}, nil
}

// readLimited detects truncation using limit+1, rather than returning an
// apparently successful but silently truncated image or JSON body.
func readLimited(r io.Reader, maxBytes int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return b, err
	}
	if int64(len(b)) > maxBytes {
		return nil, fmt.Errorf("response exceeds %d bytes", maxBytes)
	}
	return b, nil
}
