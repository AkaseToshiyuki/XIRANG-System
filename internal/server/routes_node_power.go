package server

import (
	"net/http"

	"github.com/xirang-grid/xirang/internal/identity"
	"github.com/xirang-grid/xirang/internal/nodepower"
)

func registerPowerRoutes(mux *http.ServeMux, service *nodepower.Service, adminToken string) {
	admin := func(next http.HandlerFunc) http.HandlerFunc {
		return requireAuthenticated(adminToken, func(w http.ResponseWriter, r *http.Request) {
			if requestPrincipal(r).Role != "admin" {
				writeError(w, identity.ErrForbidden)
				return
			}
			next(w, r)
		})
	}
	mux.HandleFunc("POST /api/v1/system/power-actions", admin(func(w http.ResponseWriter, r *http.Request) {
		var input nodepower.Request
		if err := decodeJSON(w, r, &input); err != nil {
			writeError(w, err)
			return
		}
		value, err := service.Submit(r.Context(), input, requestPrincipal(r))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, value)
	}))
	mux.HandleFunc("GET /api/v1/system/power-actions/{id}", admin(func(w http.ResponseWriter, r *http.Request) {
		value, err := service.Get(r.Context(), r.PathValue("id"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, value)
	}))
}
