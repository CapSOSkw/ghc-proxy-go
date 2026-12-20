package core

import (
	"context"
	"time"
)

// RequestRecord is the metadata of one client request shown in the WebUI
// "recent requests" list. It never holds request or response bodies,
// tokens or API keys.
type RequestRecord struct {
	ID             string    `json:"id"`
	StartedAt      time.Time `json:"started_at"`
	DurationMs     int64     `json:"duration_ms"`
	Method         string    `json:"method"`
	Path           string    `json:"path"`
	Model          string    `json:"model,omitempty"`
	UpstreamModel  string    `json:"upstream_model,omitempty"`
	Stream         bool      `json:"stream"`
	Status         int       `json:"status"`
	UpstreamStatus int       `json:"upstream_status,omitempty"`
	RequestBytes   int       `json:"request_bytes,omitempty"`
	RetryBytes     int       `json:"retry_bytes,omitempty"`
	OmittedMedia   int       `json:"omitted_media,omitempty"`
	InputTokens    int       `json:"input_tokens,omitempty"`
	OutputTokens   int       `json:"output_tokens,omitempty"`
	CachedTokens   int       `json:"cached_tokens,omitempty"`
	Error          string    `json:"error,omitempty"`
}

// SetBodySizes records outgoing byte counts and how many historical media items were omitted.
func (r *RequestRecord) SetBodySizes(before, after, omitted int) {
	r.RequestBytes, r.RetryBytes, r.OmittedMedia = before, after, omitted
}

// RequestMeta lets handlers add details to the current request record.
// All methods are safe for concurrent use. Error text must not contain
// secrets or request bodies.
type RequestMeta interface {
	SetModel(requested, upstream string)
	SetStream(stream bool)
	SetUpstreamStatus(status int)
	SetBodySizes(before, after, omitted int)
	SetUsage(input, output, cached int)
	SetError(msg string)
}

type metaKey struct{}

// WithMeta returns a context that carries m.
func WithMeta(ctx context.Context, m RequestMeta) context.Context {
	return context.WithValue(ctx, metaKey{}, m)
}

// MetaFrom returns the RequestMeta in ctx, or a no-op value.
func MetaFrom(ctx context.Context) RequestMeta {
	if m, ok := ctx.Value(metaKey{}).(RequestMeta); ok && m != nil {
		return m
	}
	return nopMeta{}
}

type nopMeta struct{}

func (nopMeta) SetModel(string, string)    {}
func (nopMeta) SetStream(bool)             {}
func (nopMeta) SetUpstreamStatus(int)      {}
func (nopMeta) SetUsage(int, int, int)     {}
func (nopMeta) SetError(string)            {}
func (nopMeta) SetBodySizes(int, int, int) {}
