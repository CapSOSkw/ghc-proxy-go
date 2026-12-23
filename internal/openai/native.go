package openai

import (
	"encoding/json/jsontext"
	"mime"
	"net/http"
	"strings"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

type nativeInput struct {
	model string
	body  []byte
}

// Keep decision JSON intact. Edits additionally accept local multipart
// files, which must be converted to inline JSON before dispatch.
func parseNative(r *http.Request, path string, body []byte) (nativeInput, string) {
	var empty nativeInput
	if len(r.Header.Values("Content-Type")) > 1 || r.Header.Get("Content-Encoding") != "" {
		return empty, "invalid_content_type"
	}
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	kind, params, err := mime.ParseMediaType(ct)
	if err != nil {
		return empty, "invalid_content_type"
	}
	if path == editsPath && kind == "multipart/form-data" {
		if len(params) != 1 || params["boundary"] == "" {
			return empty, "invalid_content_type"
		}
		return multipartEdit(r.Context(), body, params["boundary"])
	}
	if kind != "application/json" || len(params) > 0 && (len(params) != 1 || !strings.EqualFold(params["charset"], "utf-8")) {
		return empty, "invalid_content_type"
	}
	depth := httpx.MaxJSONDepth
	if path == systemOnePath || path == decisionsPath {
		depth = maxDecisionDepth
	}
	if httpx.CheckDepth(body, depth) != nil || !jsontext.Value(body).IsValid() {
		return empty, "invalid_request_body"
	}
	obj, err := httpx.Decode(body)
	if err != nil {
		return empty, "invalid_request_body"
	}
	model, _ := obj["model"].(string)
	if strings.TrimSpace(model) == "" {
		return empty, "invalid_model"
	}
	switch path {
	case systemOnePath, decisionsPath:
		if stream, ok := obj["stream"]; ok && stream != false {
			return empty, "invalid_stream"
		}
		if !safeDecisionFields(obj) || !validDecision(path, obj) {
			return empty, "invalid_request_body"
		}
	case imagesPath, editsPath:
		if prompt, _ := obj["prompt"].(string); strings.TrimSpace(prompt) == "" {
			return empty, "invalid_prompt"
		}
		if path == editsPath {
			return jsonEdit(r.Context(), obj)
		}
		if !validImageOptions(obj, false) {
			return empty, "invalid_image_options"
		}
	default:
		return empty, "invalid_request_body"
	}
	return nativeInput{model, body}, ""
}

// No caller-selected credentials, transport or account. Look inside nested
// options too. These fields never select a destination or login.
func safeDecisionFields(value any) bool {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			if !safeDecisionFields(item) {
				return false
			}
		}
	case map[string]any:
		for key, item := range v {
			k := strings.Map(func(c rune) rune {
				if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
					return c
				}
				return -1
			}, strings.ToLower(key))
			switch k {
			case "model", "stream":
				if key != k {
					return false
				}
			case "host", "url", "baseurl", "apibase", "apibaseurl", "apiurl", "endpoint", "endpointurl", "apiendpoint",
				"proxy", "proxyurl", "upstream", "upstreamurl", "upstreammodel", "provider", "headers", "extraheaders",
				"account", "accountid", "accounttype", "accountname", "organization", "organizationid", "tenantid", "githubuser",
				"githubaccount", "githubaccountid", "githubaccounttype", "copilotaccount", "copilotapibase", "githubapibaseurl", "githubbaseurl",
				"accountoverride", "accountselector", "upstreamproxy", "xgithubaccounttype", "githubuserid", "githubusername",
				"githubtokenoverride", "xgithubtoken", "githubaccesstoken", "authtoken", "apitoken", "copilotapitoken",
				"auth", "authentication", "authorization", "proxyauthorization", "cookie", "credential", "credentials",
				"apikey", "xapikey", "token", "accesstoken", "refreshtoken", "bearertoken", "githubtoken", "copilottoken":
				return false
			}
			if !safeDecisionFields(item) {
				return false
			}
		}
	}
	return true
}

// Keep the original usage object on the wire. Only mirror reported totals
// in recent requests. Cached input and reasoning are subsets, not additions.
func recordNativeUsage(meta core.RequestMeta, usage map[string]any) {
	if usage == nil {
		return
	}
	if usage["inputTokens"] != nil || usage["outputTokens"] != nil {
		in, _ := number(usage["inputTokens"])
		out, _ := number(usage["outputTokens"])
		cached, _ := number(usage["cachedInputTokens"])
		meta.SetUsage(in, out, cached)
		return
	}
	if usage["cached_input_tokens"] != nil && usage["input_tokens_details"] == nil {
		in, _ := number(usage["input_tokens"])
		out, _ := number(usage["output_tokens"])
		cached, _ := number(usage["cached_input_tokens"])
		meta.SetUsage(in, out, cached)
		return
	}
	recordUsage(meta, usage)
}
