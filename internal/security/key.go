package security

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"strings"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

func loadKey(path string, required bool) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if !required {
			return "", nil
		}
		var raw [32]byte
		rand.Read(raw[:])
		key := hex.EncodeToString(raw[:])
		// WriteSecretFile replaces its target. Link a complete file into place
		// only if another startup has not already published a key.
		tmp := path + "." + rand.Text() + ".tmp"
		if err := config.WriteSecretFile(tmp, []byte(key)); err != nil {
			return "", err
		}
		defer os.Remove(tmp)
		err = os.Link(tmp, path)
		if err == nil {
			return key, nil
		}
		if errors.Is(err, os.ErrExist) {
			data, err = os.ReadFile(path)
		}
	}
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(data))
	if required && key == "" {
		return "", errors.New("api-key.txt is empty")
	}
	return key, nil
}

func requestKey(h http.Header) string {
	// net/http strips trailing whitespace, so a bare Bearer is also empty.
	scheme, token, _ := strings.Cut(h.Get("Authorization"), " ")
	if strings.EqualFold(scheme, "Bearer") {
		return strings.TrimSpace(token)
	}
	if keys := h.Values("X-Api-Key"); len(keys) > 0 {
		return strings.TrimSpace(keys[0])
	}
	return strings.TrimSpace(h.Get("X-Goog-Api-Key"))
}

func unauthorized(w http.ResponseWriter, path string) {
	const code = "local_authentication_error"
	const msg = "Missing or invalid local API key"
	if strings.HasPrefix(path, "/v1/messages") {
		// The local authentication envelope also requires error.code.
		httpx.WriteJSON(w, http.StatusUnauthorized, map[string]any{
			"type":  "error",
			"error": map[string]string{"type": "authentication_error", "code": code, "message": msg},
		})
		return
	}
	httpx.OpenAIError(w, http.StatusUnauthorized, "authentication_error", code, msg)
}
