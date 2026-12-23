package models

import (
	"encoding/json"
	"net/http"

	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

func summary(m core.Model) map[string]any {
	name := m.Name
	if name == "" {
		name = m.ID
	}
	vendor := m.Vendor
	if vendor == "" {
		vendor = "copilot"
	}
	item := map[string]any{
		"id": m.ID, "object": "model", "type": "model",
		"created": 0, "created_at": "1970-01-01T00:00:00Z",
		"owned_by": vendor, "display_name": name, "provider": "copilot",
	}
	// These models need an explicit endpoint, even for clients that only
	// read the summary. Keep the original spellings from the full catalog.
	for _, path := range m.SupportedEndpoints {
		switch path {
		case "/v1/images/generations", "/v1/images/edits", "/v1/systemone", "/v1/decisions":
			item["supported_endpoints"] = m.SupportedEndpoints
			return item
		}
	}
	return item
}

// Register adds GET /v1/models, /models, /v1/models/{id}, /models/{id},
// /v1/models/full/, /models/full/ and POST /v1/models/full/refresh.
func Register(mux *http.ServeMux, d core.Deps) {
	c := d.Catalog
	list := func(w http.ResponseWriter, r *http.Request) {
		c.EnsureLoaded(r.Context())
		models := c.List()
		data := make([]map[string]any, len(models))
		for i, m := range models {
			data[i] = summary(m)
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data, "has_more": false})
	}
	get := func(w http.ResponseWriter, r *http.Request) {
		c.EnsureLoaded(r.Context())
		m, ok := c.Get(r.PathValue("id"))
		if !ok {
			httpx.OpenAIError(w, http.StatusNotFound, "invalid_request_error", "model_not_found", "Model not found")
			return
		}
		httpx.WriteJSON(w, http.StatusOK, summary(m))
	}
	full := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if err := c.Refresh(r.Context()); err != nil {
				httpx.OpenAIError(w, http.StatusBadGateway, "api_error", "refresh_failed", "Model catalog refresh failed")
				return
			}
		} else {
			c.EnsureLoaded(r.Context())
		}
		models := c.List()
		data := make([]json.RawMessage, len(models))
		for i, m := range models {
			data[i] = m.Raw
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
	}
	for _, base := range []string{"/v1/models", "/models"} {
		mux.HandleFunc("GET "+base, list)
		mux.HandleFunc("GET "+base+"/{id}", get)
		mux.HandleFunc("GET "+base+"/full/{$}", full)
	}
	mux.HandleFunc("POST /v1/models/full/refresh", full)
}
