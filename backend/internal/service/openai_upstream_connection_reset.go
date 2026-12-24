package service

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
)

// A broken stream can still be executing and billable upstream. The absence
// of downstream bytes is not proof that a generation request is safe to replay.
// openAIUpstreamConnectionResetMarkers are transport error texts that mean the
// established connection or one of its streams was torn down, as opposed to a
// dial/proxy/timeout failure where replaying would only repeat the failure.
var openAIUpstreamConnectionResetMarkers = []string{
	"http: server closed idle connection",
	"connection reset",
	"connection was forcibly closed",
	"unexpected eof",
	"broken pipe",
	"http2: client connection lost",
	"server sent goaway",
	"stream error: stream id",
}

// openAIUpstreamNonResetMarkers exclude errors even when the wrapped error text
// also carries a reset signature. Dial, DNS and deadline failures need
// different handling and must keep their existing classification.
var openAIUpstreamNonResetMarkers = []string{
	"connection refused",
	"no route to host",
	"network is unreachable",
	"no such host",
	"dial tcp",
	"proxyconnect",
	"timeout",
	"deadline exceeded",
	"context canceled",
}

// A per-attempt deadline can expire after a complete POST, even if the
// caller's context is still live. Only known pre-connect timeouts can fail over.
func upstreamDeliveryAmbiguous(err error) bool {
	if err == nil {
		return false
	}
	if isUpstreamConnectionResetError(err) {
		return true
	}
	var op *net.OpError
	if errors.As(err, &op) {
		switch op.Op {
		case "dial", "proxyconnect":
			return false
		case "read", "write":
			return op.Timeout()
		}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return false
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "timeout awaiting response headers") || strings.Contains(message, "timeout exceeded while awaiting headers") {
		return true
	}
	if !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(message, "context deadline exceeded") {
		return false
	}
	return !strings.Contains(message, "dial tcp") && !strings.Contains(message, "tls handshake") && !strings.Contains(message, "proxyconnect")
}

// An upstream can accept a turn before there is anything to flush downstream.
// Explicit rejection events still follow their own retry policy.
func openAIStreamAccepted(eventType string) bool {
	switch eventType {
	case "response.created", "response.queued", "response.in_progress":
		return true
	}
	return false
}

// isUpstreamConnectionResetError reports whether err is a reset/EOF that
// happened on an already-established upstream connection. Timeouts, context
// cancellation and dialing failures are explicitly excluded: they are not the
// shared-connection incident that can leave an ambiguous delivery state.
func isUpstreamConnectionResetError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return false
	}
	// A reset during the TCP/TLS handshake belongs to dialing, not to an
	// established connection: nothing was sent upstream yet, so the normal
	// reachability handling must own it.
	var opErr *net.OpError
	if errors.As(err, &opErr) && (opErr.Op == "dial" || opErr.Op == "proxyconnect") {
		return false
	}
	if errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(err.Error()))
	for _, marker := range openAIUpstreamNonResetMarkers {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	// Some HTTP adapters retain only the text of the original io.EOF.
	if lower == "eof" || strings.HasSuffix(lower, ": eof") {
		return true
	}
	for _, marker := range openAIUpstreamConnectionResetMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}
