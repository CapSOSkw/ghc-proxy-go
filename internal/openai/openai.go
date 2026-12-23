// Package openai serves Chat Completions, Responses, images and native decisions.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

const (
	chatPath      = "/chat/completions"
	responsesPath = "/v1/responses"
	imagesPath    = "/v1/images/generations"
	editsPath     = "/v1/images/edits"
	systemOnePath = "/v1/systemone"
	decisionsPath = "/v1/decisions"
)

// Register only the known paths. Catalog entries cannot add routes.
func Register(mux *http.ServeMux, d core.Deps) {
	memory := &mediaMemory{}
	for route, path := range map[string]string{
		"/v1/chat/completions": chatPath, chatPath: chatPath,
		"/responses": responsesPath, responsesPath: responsesPath,
		imagesPath: imagesPath, editsPath: editsPath,
		systemOnePath: systemOnePath, decisionsPath: decisionsPath,
	} {
		mux.HandleFunc("POST "+route, func(w http.ResponseWriter, r *http.Request) {
			serve(w, r, d, path, memory)
		})
	}
}

func serve(w http.ResponseWriter, r *http.Request, d core.Deps, path string, memory *mediaMemory) {
	meta := core.MetaFrom(r.Context())
	reject := func(status int, code, message string) {
		meta.SetError(code)
		httpx.OpenAIError(w, status, "invalid_request_error", code, message)
	}
	responses := path == responsesPath
	r = r.WithContext(d.BindLogin(r.Context()))
	login := core.LoginFrom(r.Context())
	if responses {
		r = r.WithContext(withCodexClient(r.Context(), r))
	}
	limit := d.Config.MaxBodyBytes
	if path == systemOnePath || path == decisionsPath {
		limit = min(limit, maxDecisionBytes)
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			if responses && writeLocalSizeError(r.Context(), w) {
				meta.SetError("request_too_large")
				return
			}
			reject(413, "request_too_large", "Request body too large")
		} else {
			reject(400, "invalid_request_body", "Cannot read request body")
		}
		return
	}
	switch path {
	case imagesPath, editsPath, systemOnePath, decisionsPath:
		serveNative(w, r, d, login, path, body)
		return
	}
	valid := json.Valid(body)
	if responses && !valid {
		body = bytes.ReplaceAll(body, []byte("\r"), nil)
		body = bytes.ReplaceAll(body, []byte("\n"), nil)
		valid = json.Valid(body)
	}
	if !valid || httpx.CheckDepth(body, httpx.MaxJSONDepth) != nil {
		reject(400, "invalid_request_body", "Invalid JSON request")
		return
	}
	obj, err := httpx.Decode(body)
	requested, _ := obj["model"].(string)
	if err != nil || strings.TrimSpace(requested) == "" {
		reject(400, "invalid_model", "A model is required")
		return
	}
	// Wait for the startup load: an empty catalog would reject every Responses model.
	loaded := login.Err() == nil && d.Catalog.EnsureLoaded(r.Context())
	if login.Err() != nil {
		sendError(w, meta, core.ErrLoginChanged)
		return
	}
	model := d.Catalog.Resolve(requested)
	stream, _ := obj["stream"].(bool)
	meta.SetModel(requested, model)
	meta.SetStream(stream)
	entry, known := d.Catalog.Get(model)
	// Without a catalog, let upstream decide instead of rejecting a model we cannot check.
	if (known || (responses && loaded)) && !entry.Supports(path) {
		msg := "This model does not support " + path
		if !responses && entry.Supports(responsesPath) {
			msg += ". Use /v1/responses instead."
		}
		reject(400, "unsupported_model", msg)
		return
	}
	changed := responses && cleanTools(obj, model)
	if changed || model != requested {
		obj["model"] = model
		body, err = json.Marshal(obj)
		if err != nil {
			reject(400, "invalid_request_body", "Cannot encode request")
			return
		}
	}
	req := core.UpstreamRequest{Method: http.MethodPost, Path: path, Body: body, Header: requestHeaders(obj, responses)}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	release := func() {}
	if responses {
		ctx, release = watchLogin(ctx, login)
		defer release()
		turn, prepared := memory.begin(ctx, login, r, d, obj, req)
		defer func() { meta.SetMedia(turn.info) }()
		if turn.info.CachedRejection {
			meta.SetError("request_too_large")
			const message = "This request was recently rejected as too large." + sizeAdvice
			if !writeCodexSizeError(ctx, w, nil, message) {
				reject(413, "request_too_large", message)
			}
			return
		}
		ctx = context.WithValue(ctx, mediaTurnKey{}, turn)
		req = prepared
	}
	if stream {
		serveStream(ctx, cancel, w, d, req, release)
		return
	}
	resp, _, err := doRequest(ctx, d.Upstream, req)
	if err == nil {
		defer resp.Body.Close()
	}
	if responses && loginError(ctx, w, nil, resp, err) {
		return
	}
	if err != nil {
		sendError(w, meta, err)
		return
	}
	meta.SetUpstreamStatus(resp.StatusCode)
	if resp.StatusCode/100 != 2 {
		if responses && resp.StatusCode == http.StatusRequestEntityTooLarge {
			sizeFailed(ctx)
			meta.SetError("request_too_large")
			if writeSizeError(ctx, w, nil) {
				return
			}
		} else {
			meta.SetError("upstream_http_error")
		}
		httpx.CopyUpstreamError(w, resp)
		return
	}
	data, err := io.ReadAll(resp.Body)
	if responses && err != nil && loginError(ctx, w, nil, nil, err) {
		return
	}
	if err != nil {
		sendError(w, meta, err)
		return
	}
	var result struct {
		Usage  map[string]any
		Status string
		Error  any
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&result) == nil {
		recordUsage(meta, result.Usage)
		if result.Error == nil && (result.Status == "" || result.Status == "completed") {
			sizeAccepted(ctx)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

func sendError(w http.ResponseWriter, meta core.RequestMeta, err error) {
	if errors.Is(err, core.ErrLoginChanged) {
		meta.SetError("login_changed")
		httpx.OpenAIError(w, 503, "server_error", "login_changed", core.ErrLoginChanged.Error())
		return
	}
	if errors.Is(err, core.ErrNotSignedIn) {
		meta.SetError("not_signed_in")
		httpx.OpenAIError(w, 401, "authentication_error", "not_signed_in", "Not signed in to GitHub Copilot")
		return
	}
	meta.SetError("upstream_error")
	httpx.OpenAIError(w, 502, "server_error", "upstream_error", "Upstream request failed")
}

func object(v any) map[string]any { m, _ := v.(map[string]any); return m }
func array(v any) []any           { a, _ := v.([]any); return a }

func number(v any) (int, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	if err != nil || i < 0 {
		return 0, false
	}
	return int(i), true
}

func recordUsage(meta core.RequestMeta, usage map[string]any) {
	if usage == nil {
		return
	}
	in, out := "input_tokens", "output_tokens"
	if usage["prompt_tokens"] != nil || usage["completion_tokens"] != nil {
		in, out = "prompt_tokens", "completion_tokens"
	}
	input, _ := number(usage[in])
	output, _ := number(usage[out])
	cached, _ := number(object(usage[in+"_details"])["cached_tokens"])
	meta.SetUsage(input, output, cached)
}

func requestHeaders(obj map[string]any, responses bool) http.Header {
	items, imageType := array(obj["messages"]), "image_url"
	if responses {
		items, imageType = array(obj["input"]), "input_image"
	}
	h := http.Header{}
	h.Set("X-Initiator", "user")
	for _, v := range items {
		item := object(v)
		if item["role"] == "assistant" || (!responses && item["role"] == "tool") {
			h.Set("X-Initiator", "agent")
		}
		if responses {
			switch item["type"] {
			case "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output", "reasoning":
				h.Set("X-Initiator", "agent")
			case "input_image":
				h.Set("Copilot-Vision-Request", "true")
			}
			for _, part := range array(item["output"]) {
				if object(part)["type"] == imageType {
					h.Set("Copilot-Vision-Request", "true")
				}
			}
		}
		for _, part := range array(item["content"]) {
			if object(part)["type"] == imageType {
				h.Set("Copilot-Vision-Request", "true")
			}
		}
	}
	return h
}

func cleanTools(obj map[string]any, model string) bool {
	gpt := strings.HasPrefix(strings.ToLower(model), "gpt-")
	changed := cleanToolList(obj, gpt)
	for _, input := range array(obj["input"]) {
		if cleanToolList(object(input), gpt) {
			changed = true
		}
	}
	return changed
}

func cleanToolList(parent map[string]any, gpt bool) bool {
	tools := array(parent["tools"])
	kept := tools[:0]
	changed := false
	for _, v := range tools {
		tool := object(v)
		if tool["type"] == "image_generation" || (!gpt && tool["type"] == "web_search") {
			changed = true
			continue
		}
		namespace := tool["type"] == "namespace"
		if namespace && cleanToolList(tool, gpt) {
			changed = true
		}
		name, _ := tool["name"].(string)
		if desc, ok := tool["description"].(string); ok && strings.TrimSpace(desc) == "" && name != "" {
			if namespace {
				tool["description"] = "Tools in the " + name + " namespace."
			} else {
				tool["description"] = "Tool: " + name + "."
			}
			changed = true
		}
		kept = append(kept, v)
	}
	if len(kept) != len(tools) {
		parent["tools"] = kept
	}
	return changed
}
