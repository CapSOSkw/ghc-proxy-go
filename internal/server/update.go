package server

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/buildinfo"
	"github.com/CapSOSkw/ghc-proxy-go/internal/httpx"
)

type installRelease func(context.Context, *http.Client, string) (string, func() error, error)

func updateHandler(hc *http.Client, install installRelease, ready chan<- func() error) http.HandlerFunc {
	var busy atomic.Bool
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-GHC-Update") != "latest" {
			fail(w, http.StatusBadRequest, "Use the dashboard update button.")
			return
		}
		if !busy.CompareAndSwap(false, true) {
			fail(w, http.StatusConflict, "An update is already in progress.")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
		defer cancel()
		tag, restart, err := install(ctx, hc, buildinfo.Version)
		if err != nil {
			busy.Store(false)
			fail(w, http.StatusBadGateway, err.Error())
			return
		}
		if restart == nil {
			busy.Store(false)
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"version": tag, "restarting": restart != nil})
		if restart != nil {
			// Shutdown waits for this response and existing model streams to finish.
			ready <- restart
		}
	}
}
