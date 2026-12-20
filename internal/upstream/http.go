package upstream

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
)

// maxIdleConnsPerHost keeps HTTP/1.1 connections for concurrent streams
// (Codex sub-agents) instead of the net/http default of 2, so a burst does
// not pay a new TLS handshake per request.
const maxIdleConnsPerHost = 32

// NewHTTPClient returns the shared outbound client without an overall stream
// deadline. A nil proxy uses the startup setting from cfg.
func NewHTTPClient(cfg *config.Config, proxy *Proxy) *http.Client {
	if proxy == nil {
		proxy = NewProxy(cfg)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// Clone copies the TLS config that DefaultTransport's HTTP/2 setup fills
	// with ALPN "h2". An HTTP/1.1-only transport offering h2 gets EOF from
	// servers that choose it, so let this transport set its own ALPN list.
	tr.TLSClientConfig = nil
	tr.Proxy = proxy.For
	tr.ForceAttemptHTTP2 = cfg.UpstreamHTTP2
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetHTTP1(true)
	tr.Protocols.SetHTTP2(cfg.UpstreamHTTP2)
	tr.MaxIdleConnsPerHost = maxIdleConnsPerHost
	tr.ResponseHeaderTimeout = cfg.UpstreamReadTimeout.D()
	return &http.Client{
		Transport: &idleTransport{tr},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			first := via[0].URL
			if len(via) >= 10 || req.URL.Scheme != first.Scheme || !strings.EqualFold(req.URL.Host, first.Host) {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
}

// Cancel only the idle request, even when HTTP/2 streams share a connection.
type idleTransport struct{ *http.Transport }

func (tr *idleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	timeout := tr.ResponseHeaderTimeout
	if timeout <= 0 {
		return tr.Transport.RoundTrip(req)
	}
	ctx, cancel := context.WithCancelCause(req.Context())
	resp, err := tr.Transport.RoundTrip(req.WithContext(ctx))
	if err != nil || resp.Body == http.NoBody {
		cancel(nil)
		return resp, err
	}
	resp.Body = &idleBody{
		ReadCloser: resp.Body,
		ctx:        ctx,
		cancel:     cancel,
		timeout:    timeout,
		timer:      time.AfterFunc(timeout, func() { cancel(context.DeadlineExceeded) }),
	}
	return resp, nil
}

type idleBody struct {
	io.ReadCloser
	ctx     context.Context
	cancel  context.CancelCauseFunc
	timeout time.Duration
	timer   *time.Timer
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.timer.Stop()
		// HTTP/2 can return ctx.Err() instead of the idle timer's cause.
		if errors.Is(err, context.Canceled) && errors.Is(context.Cause(b.ctx), context.DeadlineExceeded) {
			err = context.DeadlineExceeded
		}
	} else if n > 0 {
		b.timer.Reset(b.timeout)
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.timer.Stop()
	b.cancel(nil)
	return b.ReadCloser.Close()
}
