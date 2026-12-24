package repository

import (
	"bytes"
	"compress/gzip"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/tidwall/gjson"
)

const (
	upstreamGzipMinBodyBytes = 4 << 10
	upstreamGzipMaxBodyBytes = 64 << 20
	upstreamGzipConcurrency  = 4
)

// upstreamGzipSlots bounds temporary copies and encoder work. If all slots are
// busy the request is forwarded uncompressed instead of adding latency.
var upstreamGzipSlots = make(chan struct{}, upstreamGzipConcurrency)

var upstreamGzipWriters = sync.Pool{New: func() any {
	writer, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return writer
}}

// upstreamRequestGzipTransport compresses eligible JSON request bodies right
// before they are written to the wire. Compressing at the transport boundary
// keeps redirects and provider fallbacks on the original replayable body.
type upstreamRequestGzipTransport struct {
	base      http.RoundTripper
	upstream  *httpUpstreamService
	accountID int64
}

func (t *upstreamRequestGzipTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tuning := t.upstream.cfg.Tuning()
	// While an unknown endpoint is being tried, concurrent requests pass
	// through uncompressed. Never queue clients behind a slow first response.
	if tuning.GzipMode == "auto" && req.ContentLength >= upstreamGzipMinBodyBytes && req.GetBody != nil {
		target := gzipTarget(req, t.accountID)
		pauses := t.upstream.cfg.GatewayPauses
		if pauses.Active(target) {
			return t.base.RoundTrip(req)
		}
		if !pauses.GzipAccepted(target) {
			if _, busy := t.upstream.gzipProbes.LoadOrStore(target, struct{}{}); busy {
				return t.base.RoundTrip(req)
			}
			defer t.upstream.gzipProbes.Delete(target)
		}
	}
	out := t.upstream.gzipRequestWithSettings(req, tuning, t.accountID)
	resp, err := t.base.RoundTrip(out)
	if err != nil || out == req || req.Context().Err() != nil {
		return resp, err
	}
	rejected := upstreamRejectedGzip(resp)
	if !rejected {
		if resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			t.upstream.cfg.GatewayPauses.Observe(gzipTarget(req, t.accountID), "not_rejected")
		}
		return resp, nil
	}
	if tuning.GzipMode != "auto" {
		t.upstream.cfg.GatewayPauses.Observe(gzipTarget(req, t.accountID), "rejected")
		return resp, nil
	}
	if req.Context().Err() != nil {
		return resp, nil
	}

	// Remember only explicit rejections. A transport error can arrive after
	// generation has started and must never cause a second POST here.
	t.upstream.cfg.GatewayPauses.Record(gzipTarget(req, t.accountID), time.Now().Add(time.Hour))
	plain := req.Clone(req.Context())
	plain.Body, err = req.GetBody()
	if err != nil {
		return resp, nil
	}
	_ = resp.Body.Close()
	slog.InfoContext(req.Context(), "upstream_request_gzip_fallback", "host", req.URL.Host, "status", resp.StatusCode)
	return t.base.RoundTrip(plain)
}

func gzipTarget(req *http.Request, accountID int64) config.PauseTarget {
	return config.PauseTarget{Feature: "gzip", AccountID: accountID, Host: strings.ToLower(req.URL.Scheme + "://" + req.URL.Host)}
}

func upstreamRejectedGzip(resp *http.Response) bool {
	if resp == nil || resp.Body == nil || (resp.StatusCode != http.StatusUnsupportedMediaType && resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusUnprocessableEntity) {
		return false
	}
	// RFC 9110 section 12.5.3 distinguishes a rejected content coding from
	// an unsupported media type by the Accept-Encoding field on a 415.
	if resp.StatusCode == http.StatusUnsupportedMediaType && excludesGzip(resp.Header.Values("Accept-Encoding")) {
		return true
	}
	if strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return false
	}
	const limit = 8 << 10
	body, ok := bufferSmallResponseBody(resp, limit)
	if !ok {
		return false
	}
	// Inspect a copy so the normal response decoder still receives the
	// original headers and wire bytes on an unrelated or malformed error.
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		probe := &http.Response{Header: resp.Header.Clone(), Body: io.NopCloser(bytes.NewReader(body))}
		decompressResponseBody(probe)
		// The probe owns an in-memory copy, independent of the live response.
		defer func() { _ = probe.Body.Close() }()
		if probe.Header.Get("Content-Encoding") != "" {
			return false
		}
		decoded, err := io.ReadAll(io.LimitReader(probe.Body, limit+1))
		if err != nil || len(decoded) > limit {
			return false
		}
		body = decoded
	}
	if !gjson.ValidBytes(body) {
		return explicitGzipRejection(string(body))
	}
	for _, key := range []string{"error.code", "code", "error.message", "message", "error", "detail"} {
		value := gjson.GetBytes(body, key)
		if value.Type == gjson.String && (strings.EqualFold(value.Str, "unsupported_content_encoding") || explicitGzipRejection(value.Str)) {
			return true
		}
	}
	return false
}

func excludesGzip(values []string) bool {
	if len(values) == 0 {
		return false
	}
	wildcard := false
	for _, item := range strings.Split(strings.Join(values, ","), ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(item), ";")
		name = strings.ToLower(strings.TrimSpace(name))
		if name != "gzip" && name != "x-gzip" && name != "*" {
			continue
		}
		quality := 1.0
		if params != "" {
			key, value, _ := strings.Cut(params, "=")
			q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if !strings.EqualFold(strings.TrimSpace(key), "q") || err != nil {
				return false
			}
			quality = q
		}
		if name != "*" {
			return quality == 0
		}
		wildcard = quality > 0
	}
	return !wildcard
}

func explicitGzipRejection(message string) bool {
	message = strings.ToLower(strings.TrimSpace(message))
	switch strings.TrimRight(message, ". ") {
	case "gzip compression not supported", "gzip compression is not supported", "unsupported request content-encoding", "unsupported request content-encoding: gzip", "unsupported_content_encoding", "content_encoding_not_supported", "unsupported_content_coding", "content encoding gzip is not supported":
		return true
	}
	return strings.HasPrefix(message, "unsupported content-encoding") ||
		strings.HasPrefix(message, "unsupported content encoding") ||
		strings.HasPrefix(message, "gzip is not supported") ||
		strings.HasPrefix(message, "content-encoding: gzip is not supported")
}

// httpClientWithGzip wraps client with a gzip request-body transport when the
// host allowlist or automatic mode is configured. The transport and its connection pool are
// shared with the original client.
func (s *httpUpstreamService) httpClientWithGzip(client *http.Client, accountID int64) *http.Client {
	if client == nil || s.cfg == nil || s.cfg.Tuning().GzipMode == "off" {
		return client
	}
	if _, ok := client.Transport.(*upstreamRequestGzipTransport); ok {
		return client
	}
	clone := *client
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	clone.Transport = &upstreamRequestGzipTransport{base: base, upstream: s, accountID: accountID}
	return &clone
}

// gzipRequestWithSettings returns req unchanged unless it is a replayable JSON
// body addressed to an eligible host and gzip saves at least 10% of the
// bytes. The original body is never consumed on a skip.
func (s *httpUpstreamService) gzipRequestWithSettings(req *http.Request, tuning *config.GatewayTuning, accountID int64) *http.Request {
	if req == nil || req.URL == nil || req.Body == nil || req.GetBody == nil {
		return req
	}
	if req.ContentLength < upstreamGzipMinBodyBytes || req.ContentLength > upstreamGzipMaxBodyBytes {
		return req
	}
	if tuning.GzipMode == "auto" {
		if s.cfg.GatewayPauses.Active(gzipTarget(req, accountID)) {
			return req
		}
	} else if tuning.GzipMode != "list" || !upstreamGzipHostAllowed(req.URL.Hostname(), tuning.GzipHosts) {
		return req
	}
	if !compressibleUpstreamJSON(req.Header) {
		return req
	}

	select {
	case upstreamGzipSlots <- struct{}{}:
	default:
		return req
	}
	defer func() { <-upstreamGzipSlots }()

	started := time.Now()
	body, err := req.GetBody()
	if err != nil {
		return req
	}
	defer func() { _ = body.Close() }()

	var buf bytes.Buffer
	zw, ok := upstreamGzipWriters.Get().(*gzip.Writer)
	if !ok || zw == nil {
		return req
	}
	zw.Reset(&buf)
	defer func() {
		zw.Reset(io.Discard)
		upstreamGzipWriters.Put(zw)
	}()
	// Compress from the replay reader without a second full-size raw copy.
	// The extra byte detects stale lengths without reading an unbounded body.
	n, err := io.Copy(zw, io.LimitReader(body, req.ContentLength+1))
	if err != nil || n != req.ContentLength {
		return req
	}
	if err = zw.Close(); err != nil {
		return req
	}
	if int64(buf.Len()) >= n*9/10 {
		return req // not worth the CPU: forward the original JSON
	}

	out := req.Clone(req.Context())
	// Some forwarding paths preserve the caller's header casing in the map.
	for key := range out.Header {
		if strings.EqualFold(key, "Content-Length") || strings.EqualFold(key, "Content-Encoding") {
			delete(out.Header, key)
		}
	}
	out.Header.Set("Content-Encoding", "gzip")
	out.ContentLength = int64(buf.Len())
	out.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(buf.Bytes())), nil
	}
	out.Body = io.NopCloser(bytes.NewReader(buf.Bytes()))
	_ = req.Body.Close() // the HTTP client will own and close the replacement

	slog.InfoContext(req.Context(), "upstream_request_gzip_compressed",
		"gzip_prepare_ms", time.Since(started).Milliseconds(),
		"host", req.URL.Host,
		"raw_bytes", n,
		"wire_bytes", buf.Len(),
	)
	return out
}

// upstreamGzipHostAllowed matches exact hostnames and "*.example.com" wildcards.
func upstreamGzipHostAllowed(host string, patterns []string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	for _, pattern := range patterns {
		pattern = strings.ToLower(strings.TrimSpace(pattern))
		if pattern == "" {
			continue
		}
		if strings.HasPrefix(pattern, "*.") {
			if strings.HasSuffix(host, pattern[1:]) {
				return true
			}
			continue
		}
		if host == pattern {
			return true
		}
	}
	return false
}

// compressibleUpstreamJSON rejects bodies whose bytes are already encoded,
// signed, or not JSON.
func compressibleUpstreamJSON(headers http.Header) bool {
	var isJSON bool
	for name, values := range headers {
		if strings.HasPrefix(strings.ToLower(name), "x-amz-") {
			return false
		}
		switch strings.ToLower(name) {
		case "content-type":
			if len(values) != 1 || isJSON {
				return false
			}
			mediaType, _, err := mime.ParseMediaType(values[0])
			isJSON = err == nil && (mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"))
			if !isJSON {
				return false
			}
		case "content-encoding":
			for _, value := range values {
				if value != "" && !strings.EqualFold(strings.TrimSpace(value), "identity") {
					return false
				}
			}
		case "content-md5", "digest", "content-digest", "signature", "signature-input", "x-amz-content-sha256":
			return false // preserve the bytes used for an integrity check or signature
		case "authorization":
			for _, value := range values {
				if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(value)), "AWS4-") {
					return false
				}
			}
		}
	}
	return isJSON
}
