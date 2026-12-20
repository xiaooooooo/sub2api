package service

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/tidwall/gjson"
)

// Only derived outcomes leave the service. Provider response bodies and IDs stay local.
type UpstreamCompatibility struct {
	Host         string `json:"host"`
	Protocol     string `json:"protocol"`
	Baseline     string `json:"baseline"`
	Gzip         string `json:"gzip"`
	Continuation string `json:"continuation"`
}

type probeReply struct {
	protocol, status, id, text string
}

func (s *AccountTestService) ProbeUpstreamCompatibility(ctx context.Context, id int64, model string) (*UpstreamCompatibility, error) {
	if model == "" || len(model) > 256 || strings.ContainsAny(model, "?#@*,，\\") || strings.IndexFunc(model, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return nil, errors.New("invalid upstream model")
	}
	account, err := s.accountRepo.GetByID(ctx, id)
	if err != nil || account == nil || account.Platform != PlatformOpenAI || account.Type != AccountTypeAPIKey || account.IsCredentialShadow() || account.GetOpenAIProtocolAPIKey() == "" {
		return nil, errors.New("an OpenAI API key account is required")
	}
	base, err := s.validateUpstreamBaseURL(account.GetOpenAIBaseURL())
	if err != nil {
		return nil, errors.New("invalid upstream address")
	}
	endpoint, err := url.Parse(buildOpenAIResponsesURLForPlatform(account.Platform, base))
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil {
		return nil, errors.New("an HTTPS upstream is required")
	}
	proxy := ""
	if account.ProxyID != nil {
		if account.Proxy == nil {
			return nil, errors.New("account proxy unavailable")
		}
		proxy = account.Proxy.URL()
	}
	ctx = WithHTTPUpstreamRedirectsDisabled(WithHTTPUpstreamProfile(ctx, HTTPUpstreamProfileOpenAIProbe))
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var random [24]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, errors.New("test data unavailable")
	}
	token := hex.EncodeToString(random[:8])
	session := hex.EncodeToString(random[8:16])
	run := func(prompt, previous string, compressed bool) probeReply {
		if ctx.Err() != nil {
			return probeReply{status: "timeout"}
		}
		data, err := probePayload(model, prompt, previous, compressed)
		if err != nil {
			return probeReply{status: "invalid"}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(data))
		if err != nil {
			return probeReply{status: "invalid"}
		}
		req.Header.Set("Authorization", "Bearer "+account.GetOpenAIProtocolAPIKey())
		account.ApplyHeaderOverrides(ctx, req.Header)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Session_id", session)
		req.Header.Del("Content-Encoding")
		if compressed {
			req.Header.Set("Content-Encoding", "gzip")
		}
		resp, err := s.httpUpstream.Do(req, proxy, account.ID, account.Concurrency)
		if err != nil {
			if ctx.Err() != nil {
				return probeReply{status: "timeout"}
			}
			return probeReply{status: "network"}
		}
		defer func() { _ = resp.Body.Close() }()
		return readProbeReply(resp)
	}
	first := run("Remember the code "+token+" for my next question. Reply only READY.", "", false)
	result := &UpstreamCompatibility{Host: strings.ToLower(endpoint.Host), Protocol: first.protocol, Baseline: first.status, Gzip: "skipped", Continuation: "skipped"}
	if first.status != "ok" {
		return result, nil
	}
	// Never include the expected code in the second request, even in the session ID.
	if !continuationResponseID.MatchString(first.id) || first.text == "" {
		result.Continuation = "no_binding"
	} else {
		second := run("What code did I ask you to remember? Reply only with that code.", first.id, false)
		result.Continuation = second.status
		if second.status == "ok" && second.text != token {
			result.Continuation = "mismatch"
		}
	}
	check := hex.EncodeToString(random[16:])
	zipped := run("Reply only with this exact code: "+check, "", true)
	result.Gzip = zipped.status
	if zipped.status == "ok" && zipped.text != check {
		result.Gzip = "mismatch"
	}
	return result, nil
}

func probePayload(model, prompt, previous string, compressed bool) ([]byte, error) {
	payload := map[string]any{
		"model":             model,
		"stream":            true,
		"store":             false,
		"max_output_tokens": 128,
		"input":             []map[string]string{{"role": "user", "content": prompt}},
	}
	if previous != "" {
		payload["previous_response_id"] = previous
	}
	data, err := json.Marshal(payload)
	if err != nil || !compressed {
		return data, err
	}
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	if _, err := writer.Write(data); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func readProbeReply(resp *http.Response) probeReply {
	reply := probeReply{status: "invalid"}
	switch resp.ProtoMajor {
	case 1:
		reply.protocol = "http1"
	case 2:
		reply.protocol = "http2"
	}
	if resp.StatusCode != http.StatusOK {
		reply.status = "http_" + strconv.Itoa(resp.StatusCode)
		return reply
	}
	scanner := bufio.NewScanner(io.LimitReader(resp.Body, 1<<20))
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		data, ok := extractOpenAISSEDataLine(scanner.Text())
		if !ok {
			continue
		}
		event := gjson.Parse(data)
		switch event.Get("type").Str {
		case "response.failed", "response.incomplete", "error":
			reply.status = "stream_error"
			return reply
		case "response.completed":
			response := event.Get("response")
			if response.Get("status").Str != "completed" {
				return reply
			}
			// Binding eligibility is stricter than reading text, e.g. with reasoning items.
			if continuationMessage(response.Get("output")) != "" {
				reply.id = response.Get("id").Str
			}
			reply.text = strings.TrimSpace(extractOpenAIResponsesCompletedText(response.Value()))
			reply.status = "ok"
			return reply
		}
	}
	if scanner.Err() != nil {
		reply.status = "network"
	}
	return reply
}
