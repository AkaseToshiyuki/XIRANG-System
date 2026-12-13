package server

import (
	"net/http"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"github.com/xirang-grid/xirang/internal/mailnotify"
	"github.com/xirang-grid/xirang/internal/terminal"
)

func registerAccountMailRoutes(mux *http.ServeMux, s *identity.AccessService, terminals *terminal.Service, adminToken string) {
	mux.HandleFunc("PATCH /api/v1/access/me/profile", requireAuthenticated(adminToken, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			DisplayName *string `json:"displayName"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			writeError(w, err)
			return
		}
		if body.DisplayName == nil {
			writeError(w, identity.ErrInvalid)
			return
		}
		name, err := s.SetMyDisplayName(r.Context(), requestPrincipal(r), *body.DisplayName)
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]string{"displayName": name})
	}))
	mux.HandleFunc("GET /api/v1/access/me/email", requireAuthenticated(adminToken, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		v, err := s.EmailProfile(r.Context(), requestPrincipal(r))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, v)
	}))
	mux.HandleFunc("PUT /api/v1/access/me/email", requireAuthenticated(adminToken, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Email    string `json:"email"`
			Password string `json:"password"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			writeError(w, err)
			return
		}
		if err := s.SetEmail(r.Context(), requestPrincipal(r), body.Email, body.Password); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(204)
	}))
	mux.HandleFunc("POST /api/v1/auth/email/verify", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Username string `json:"username"`
			Code     string `json:"code"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			writeError(w, err)
			return
		}
		if err := s.ConfirmEmail(r.Context(), body.Username, body.Code); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(204)
	})
	mux.HandleFunc("POST /api/v1/auth/password/forgot", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Username string `json:"username"`
			Email    string `json:"email"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			writeError(w, err)
			return
		}
		if err := s.RequestReset(r.Context(), body.Username, body.Email); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(202)
	})
	mux.HandleFunc("POST /api/v1/auth/password/reset", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Username string `json:"username"`
			Code     string `json:"code"`
			Password string `json:"password"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			writeError(w, err)
			return
		}
		id, err := s.ResetPassword(r.Context(), body.Username, body.Code, body.Password)
		if err != nil {
			writeError(w, err)
			return
		}
		if terminals != nil {
			terminals.TerminateUsers([]string{id})
		}
		w.WriteHeader(204)
	})
}
func registerNotificationMailRoutes(mux *http.ServeMux, s *mailnotify.Service, adminToken string) {
	mux.HandleFunc("GET /api/v1/system/mail/status", requireAuthenticated(adminToken, func(w http.ResponseWriter, r *http.Request) {
		if requestPrincipal(r).Role != "admin" {
			writeError(w, identity.ErrForbidden)
			return
		}
		status, err := s.Status(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, status)
	}))
	mux.HandleFunc("GET /api/v1/system/mail", requireAuthenticated(adminToken, func(w http.ResponseWriter, r *http.Request) {
		if requestPrincipal(r).Role != "admin" {
			writeError(w, identity.ErrForbidden)
			return
		}
		v, err := s.Settings(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, struct {
			domain.MailSettings
			Presets map[string]domain.MailTemplate `json:"presets"`
			Fields  map[string][]string            `json:"fields"`
		}{v, domain.DefaultMailSettings().Templates, domain.MailFields})
	}))
	mux.HandleFunc("PUT /api/v1/system/mail", requireAuthenticated(adminToken, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			domain.MailSettings
			Password *string `json:"password,omitempty"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			writeError(w, err)
			return
		}
		if err := s.Configure(r.Context(), body.MailSettings, body.Password, requestPrincipal(r)); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(204)
	}))
	mux.HandleFunc("POST /api/v1/system/mail/announcements", requireAuthenticated(adminToken, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID      string `json:"id"`
			Title   string `json:"title"`
			Message string `json:"message"`
		}
		if err := decodeJSON(w, r, &body); err != nil {
			writeError(w, err)
			return
		}
		if err := s.Announce(r.Context(), body.ID, body.Title, body.Message, requestPrincipal(r)); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(202)
	}))
}
