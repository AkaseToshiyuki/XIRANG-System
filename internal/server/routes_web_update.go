package server

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/xirang-grid/xirang/internal/identity"
	"github.com/xirang-grid/xirang/internal/webupdate"
	"github.com/xirang-grid/xirang/pkg/version"
)

func registerWebUpdateRoutes(mux *http.ServeMux, service *webupdate.Service, token string, logger *slog.Logger) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		mux.HandleFunc(method+" /api/v1/system/web-console", requireAuthenticated(token, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			actor := requestPrincipal(r)
			if actor.Role != "admin" {
				writeError(w, identity.ErrForbidden)
				return
			}
			if r.Method == http.MethodGet {
				if service == nil {
					writeJSON(w, http.StatusOK, webupdate.Status{CandidateStatus: "disabled",
						Active: webupdate.Release{ID: webupdate.Installed, Version: version.Version, Commit: version.Commit}})
				} else {
					writeJSON(w, http.StatusOK, service.Status())
				}
				return
			}
			if service == nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Web console updates are disabled"})
				return
			}
			var input struct {
				Action    string  `json:"action"`
				ID        string  `json:"id"`
				Revision  *uint64 `json:"revision"`
				Confirmed bool    `json:"confirmed"`
			}
			if err := decodeJSON(w, r, &input); err != nil {
				writeError(w, err)
				return
			}
			if !input.Confirmed || input.Revision == nil {
				writeError(w, identity.ErrInvalid)
				return
			}
			status, err := service.Change(input.Action, input.ID, actor.Subject, *input.Revision)
			switch {
			case errors.Is(err, webupdate.ErrInvalid):
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			case errors.Is(err, webupdate.ErrConflict):
				writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			case err != nil:
				logger.Error("persist Web console update", "error", err)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Unable to confirm the saved Web console release; refresh its status"})
			default:
				writeJSON(w, http.StatusOK, status)
			}
		}))
	}
}
