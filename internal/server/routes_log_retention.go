package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
)

type LogRetentionStore interface {
	GetLogRetention(context.Context) (domain.LogRetention, error)
	SetLogRetention(context.Context, int64, domain.Principal) (domain.LogRetention, error)
}

// A lower limit can immediately discard older logs. Require exactly one
// explicitly supplied integer; duplicate keys or null must never select zero.
type logRetentionUpdate struct{ limitBytes int64 }

func (update *logRetentionUpdate) UnmarshalJSON(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		return identity.ErrInvalid
	}
	key, err := decoder.Token()
	if err != nil || key != "limitBytes" {
		return identity.ErrInvalid
	}
	var limit *int64
	if err := decoder.Decode(&limit); err != nil || limit == nil || decoder.More() {
		return identity.ErrInvalid
	}
	if *limit != 0 && *limit < domain.MinLogRetentionBytes {
		return identity.ErrInvalid
	}
	update.limitBytes = *limit
	return nil
}

func registerLogRetentionRoutes(mux *http.ServeMux, store LogRetentionStore, adminToken string) {
	mux.HandleFunc("GET /api/v1/system/log-retention", requireAuthenticated(adminToken, func(w http.ResponseWriter, r *http.Request) {
		if requestPrincipal(r).Role != "admin" {
			writeError(w, identity.ErrForbidden)
			return
		}
		policy, err := store.GetLogRetention(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, policy)
	}))
	mux.HandleFunc("PUT /api/v1/system/log-retention", requireAuthenticated(adminToken, func(w http.ResponseWriter, r *http.Request) {
		actor := requestPrincipal(r)
		if actor.Role != "admin" {
			writeError(w, identity.ErrForbidden)
			return
		}
		var change logRetentionUpdate
		if err := decodeJSON(w, r, &change); err != nil {
			writeError(w, err)
			return
		}
		policy, err := store.SetLogRetention(r.Context(), change.limitBytes, actor)
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, policy)
	}))
}
