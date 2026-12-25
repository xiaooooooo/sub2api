package repository

import (
	"context"
	"io"
	"sync"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// gatewayTimingBody logs one final transport timing record when the response
// body closes. It covers protocol handlers that do not use GatewayService's
// shared Anthropic streaming loop.
type gatewayTimingBody struct {
	io.ReadCloser
	ctx      context.Context
	protocol string
	failed   bool
	once     sync.Once
}

func (b *gatewayTimingBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() {
		if b.failed {
			service.RecordGatewayFailedUpstreamAttempt(b.ctx)
		}
		if service.ShouldLogGatewayOutputTimingOnBodyClose(b.ctx) {
			service.LogGatewayOutputTimingContext(b.ctx, b.protocol)
		}
	})
	return err
}
