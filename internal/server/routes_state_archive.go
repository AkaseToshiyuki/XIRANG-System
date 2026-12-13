package server

import (
	"context"
	"net/http"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
)

type StateArchiveManager interface {
	Status(context.Context) (domain.StateArchiveStatus, error)
	Update(context.Context, domain.StateArchivePolicy, domain.Principal) (domain.StateArchiveStatus, error)
}

func registerStateArchive(mux *http.ServeMux, service StateArchiveManager, token string) {
	handle := func(w http.ResponseWriter, r *http.Request) {
		actor := requestPrincipal(r)
		if actor.Role != "admin" {
			writeError(w, identity.ErrForbidden)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		var state domain.StateArchiveStatus
		var err error
		if r.Method == http.MethodPut {
			var policy struct {
				Limit     *int64  `json:"limitBytes"`
				Space     *string `json:"spaceId"`
				Directory *string `json:"directory"`
			}
			if err := decodeJSON(w, r, &policy); err != nil {
				writeError(w, err)
				return
			}
			if policy.Limit == nil || policy.Space == nil || policy.Directory == nil {
				writeError(w, identity.ErrInvalid)
				return
			}
			state, err = service.Update(r.Context(), domain.StateArchivePolicy{LimitBytes: *policy.Limit, SpaceID: *policy.Space, Directory: *policy.Directory}, actor)
		} else {
			state, err = service.Status(r.Context())
		}
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, state)
	}
	mux.HandleFunc("GET /api/v1/system/state-archive", requireAuthenticated(token, handle))
	mux.HandleFunc("PUT /api/v1/system/state-archive", requireAuthenticated(token, handle))
}
