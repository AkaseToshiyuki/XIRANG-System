package server

import (
	"errors"
	"github.com/xirang-grid/xirang/internal/scheduler"
	"net/http"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/interactive"
)

func registerInteractiveRoutes(mux *http.ServeMux, controller *interactive.Controller, adminToken string) {
	mux.HandleFunc("POST /api/v1/terminal/quota-check", requireAuthenticated(adminToken, func(w http.ResponseWriter, r *http.Request) {
		var input interactive.QuotaRequest
		if err := decodeJSON(w, r, &input); err != nil {
			writeError(w, err)
			return
		}
		err := controller.CheckQuota(r.Context(), requestPrincipal(r), input)
		var quota *scheduler.GroupQuotaError
		if errors.As(err, &quota) {
			writeJSON(w, http.StatusOK, map[string]any{"allowed": false, "violation": quota})
			return
		}
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"allowed": true})
	}))
	mux.HandleFunc("GET /api/v1/terminal/identities", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		items, err := controller.Identities(request.Context(), requestPrincipal(request), request.URL.Query().Get("all") == "true")
		if err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"items": items})
	}))
	mux.HandleFunc("PUT /api/v1/terminal/identities", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		var input struct {
			Identity         domain.InteractiveIdentity `json:"identity"`
			PreviousRevision uint64                     `json:"previousRevision"`
		}
		if err := decodeJSON(writer, request, &input); err != nil {
			writeError(writer, err)
			return
		}
		if err := controller.SetIdentity(request.Context(), requestPrincipal(request), input.Identity, input.PreviousRevision); err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, input.Identity)
	}))
	mux.HandleFunc("GET /api/v1/terminal/workspaces", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		items, err := controller.Workspaces(request.Context(), requestPrincipal(request))
		if err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"items": items})
	}))
	mux.HandleFunc("GET /api/v1/terminal/allocations", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		items, err := controller.List(request.Context(), requestPrincipal(request))
		if err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"items": items})
	}))
	mux.HandleFunc("POST /api/v1/terminal/allocations", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		var input interactive.CreateRequest
		if err := decodeJSON(writer, request, &input); err != nil {
			writeError(writer, err)
			return
		}
		job, err := controller.Create(request.Context(), requestPrincipal(request), input)
		if err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusCreated, job)
	}))
	mux.HandleFunc("PATCH /api/v1/terminal/allocations/{id}", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		var input interactive.ResizeRequest
		if err := decodeJSON(writer, request, &input); err != nil {
			writeError(writer, err)
			return
		}
		job, err := controller.Resize(request.Context(), requestPrincipal(request), request.PathValue("id"), input)
		if err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusAccepted, job)
	}))
	mux.HandleFunc("DELETE /api/v1/terminal/allocations/{id}", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		job, err := controller.Stop(request.Context(), requestPrincipal(request), request.PathValue("id"), false)
		if err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusAccepted, job)
	}))
}
