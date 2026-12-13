package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"time"

	"github.com/xirang-grid/xirang/internal/clusterops"
	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/identity"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
)

func registerBackupRoutes(mux *http.ServeMux, manager BackupManager, adminToken string) {
	mux.HandleFunc("GET /api/v1/system/backups", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		list := manager.List
		if request.URL.Query().Get("view") == "inventory" {
			list = manager.Inventory
		}
		resume := storageResponseWindow(http.NewResponseController(writer))
		backups, err := list(request.Context())
		resume()
		if err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"items": backups})
	}))
	mux.HandleFunc("POST /api/v1/system/backups", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		resume := storageResponseWindow(http.NewResponseController(writer))
		manifest, err := manager.Create(request.Context())
		resume()
		if err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusCreated, manifest)
	}))
	mux.HandleFunc("POST /api/v1/system/backups/{id}/verify", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		resume := storageResponseWindow(http.NewResponseController(writer))
		manifest, err := manager.Verify(request.Context(), request.PathValue("id"))
		resume()
		if err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, manifest)
	}))
}

func registerSharedSpaceRoutes(mux *http.ServeMux, spaces SharedSpaceManager, adminToken string) {
	mux.HandleFunc("POST /api/v1/shared-spaces/{id}/owner-volume", requireAuthenticated(adminToken, func(w http.ResponseWriter, r *http.Request) {
		actor := requestPrincipal(r)
		if actor.Role != "admin" {
			writeError(w, clusterops.ErrForbidden)
			return
		}
		var input struct {
			Generation string `json:"generation"`
		}
		if err := decodeJSON(w, r, &input); err != nil {
			writeError(w, err)
			return
		}
		if !ownerstorage.ValidGeneration(input.Generation) {
			writeError(w, fmt.Errorf("%w: expected a prepared volume generation", clusterops.ErrInvalid))
			return
		}
		manager, ok := spaces.(interface {
			AttachOwnerVolume(context.Context, string, string) (domain.SharedSpace, error)
		})
		if !ok {
			http.Error(w, "owner volumes unavailable", http.StatusNotImplemented)
			return
		}
		space, err := manager.AttachOwnerVolume(identity.WithPrincipal(r.Context(), actor), r.PathValue("id"), input.Generation)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, publicSharedSpace(space))
	}))
	mux.HandleFunc("DELETE /api/v1/shared-spaces/{id}/owner-volume", requireAuthenticated(adminToken, func(w http.ResponseWriter, r *http.Request) {
		if requestPrincipal(r).Role != "admin" {
			writeError(w, clusterops.ErrForbidden)
			return
		}
		manager, ok := spaces.(interface {
			DetachOwnerVolume(context.Context, string, string) error
		})
		if !ok {
			http.Error(w, "owner volumes unavailable", http.StatusNotImplemented)
			return
		}
		if err := manager.DetachOwnerVolume(r.Context(), r.PathValue("id"), r.URL.Query().Get("generation")); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("PUT /api/v1/shared-spaces/{id}/quota", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		actor := requestPrincipal(request)
		if actor.Role != "admin" {
			writeError(writer, clusterops.ErrForbidden)
			return
		}
		manager, ok := spaces.(interface {
			UpdateQuota(context.Context, string, uint64) (domain.SharedSpace, error)
		})
		if !ok {
			http.Error(writer, "shared capacity limits are unavailable", http.StatusNotImplemented)
			return
		}
		var payload struct {
			QuotaBytes *uint64 `json:"quotaBytes"`
		}
		if err := decodeJSON(writer, request, &payload); err != nil {
			writeError(writer, err)
			return
		}
		if payload.QuotaBytes == nil {
			writeError(writer, fmt.Errorf("%w: quotaBytes is required", clusterops.ErrInvalid))
			return
		}
		space, err := manager.UpdateQuota(identity.WithPrincipal(request.Context(), actor), request.PathValue("id"), *payload.QuotaBytes)
		if err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, publicSharedSpace(space))
	}))
	mux.HandleFunc("GET /api/v1/shared-spaces", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		var items []domain.SharedSpace
		var pending []string
		var err error
		cached, supportsCached := spaces.(interface {
			ListCached(context.Context) ([]domain.SharedSpace, []string, error)
		})
		if request.URL.Query().Get("view") == "console" && supportsCached {
			items, pending, err = cached.ListCached(request.Context())
		} else {
			items, err = spaces.List(request.Context())
		}
		if err != nil {
			writeError(writer, err)
			return
		}
		public := make([]domain.SharedSpace, 0, len(items))
		for _, item := range items {
			public = append(public, publicSharedSpace(item))
		}
		response := map[string]any{"items": public, "summary": clusterops.SummarizeSharedStorage(items)}
		if len(pending) > 0 {
			response["pendingCapacitySpaceIds"] = pending
		}
		writeJSON(writer, http.StatusOK, response)
	}))
	mux.HandleFunc("POST /api/v1/shared-spaces", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		var input domain.SharedSpace
		if err := decodeJSON(writer, request, &input); err != nil {
			writeError(writer, err)
			return
		}
		space, err := spaces.Apply(identity.WithPrincipal(request.Context(), requestPrincipal(request)), input)
		if err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusCreated, publicSharedSpace(space))
	}))
	mux.HandleFunc("PUT /api/v1/shared-spaces/{id}", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		var input domain.SharedSpace
		if err := decodeJSON(writer, request, &input); err != nil {
			writeError(writer, err)
			return
		}
		input.ID = request.PathValue("id")
		space, err := spaces.Apply(identity.WithPrincipal(request.Context(), requestPrincipal(request)), input)
		if err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, publicSharedSpace(space))
	}))
	mux.HandleFunc("DELETE /api/v1/shared-spaces/{id}", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		if err := spaces.Delete(identity.WithPrincipal(request.Context(), requestPrincipal(request)), request.PathValue("id")); err != nil {
			writeError(writer, err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /api/v1/shared-spaces/{id}/unshare", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		if err := spaces.Delete(identity.WithPrincipal(request.Context(), requestPrincipal(request)), request.PathValue("id")); err != nil {
			writeError(writer, err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("GET /api/v1/shared-spaces/{id}/files", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Accept") == "application/x-ndjson" {
			if lister, ok := spaces.(interface {
				StreamFileList(context.Context, string, string, domain.Principal, func([]domain.SharedFile) error) error
			}); ok {
				control := http.NewResponseController(writer)
				defer storageResponseWindow(control)()
				sent := false
				enc := json.NewEncoder(writer)
				send := func(msg any) error {
					_ = control.SetWriteDeadline(time.Now().Add(30 * time.Second))
					defer control.SetWriteDeadline(time.Time{})
					if !sent {
						writer.Header().Set("Content-Type", "application/x-ndjson")
						writer.Header().Set("Cache-Control", "no-store")
						sent = true
					}
					if err := enc.Encode(msg); err != nil {
						return err
					}
					return control.Flush()
				}
				err := lister.StreamFileList(request.Context(), request.PathValue("id"), request.URL.Query().Get("path"), requestPrincipal(request), func(items []domain.SharedFile) error { return send(map[string]any{"items": items}) })
				if err != nil {
					if !sent {
						writeError(writer, err)
					} else {
						_ = send(map[string]string{"error": "file_list_failed"})
					}
					return
				}
				_ = send(map[string]bool{"done": true})
				return
			}
		}
		items, err := spaces.ListFiles(request.Context(), request.PathValue("id"), request.URL.Query().Get("path"), requestPrincipal(request))
		if err != nil {
			writeError(writer, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"items": items})
	}))
	mux.HandleFunc("GET /api/v1/shared-spaces/{id}/files/content", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		path := request.URL.Query().Get("path")
		send := spaces.DownloadFile
		name, contentType := filepath.Base(path), "application/octet-stream"
		switch request.URL.Query().Get("archive") {
		case "zip":
			send = spaces.DownloadDirectory
			name += ".zip"
			contentType = "application/zip"
		case "":
		default:
			writeError(writer, clusterops.ErrInvalid)
			return
		}
		writer.Header().Set("Content-Type", contentType)
		writer.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
		out := &downloadWriter{writer: writer, control: http.NewResponseController(writer)}
		if err := send(request.Context(), request.PathValue("id"), path, requestPrincipal(request), out); err != nil {
			if out.started {
				panic(http.ErrAbortHandler)
			}
			writer.Header().Del("Content-Disposition")
			writeError(writer, err)
		}
	}))
	mux.HandleFunc("PUT /api/v1/shared-spaces/{id}/files/content", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		defer request.Body.Close()
		control := http.NewResponseController(writer)
		input := &uploadReader{reader: http.MaxBytesReader(writer, request.Body, 64<<30), control: control}
		upload := spaces.UploadFile
		switch request.URL.Query().Get("mode") {
		case "":
		case "create":
			m, ok := spaces.(interface {
				CreateFile(context.Context, string, string, domain.Principal, io.Reader) error
			})
			if !ok {
				http.Error(writer, "exclusive upload unavailable", http.StatusNotImplemented)
				return
			}
			upload = m.CreateFile
		default:
			writeError(writer, clusterops.ErrInvalid)
			return
		}
		finish := storageResponseWindow(control)
		err := upload(request.Context(), request.PathValue("id"), request.URL.Query().Get("path"), requestPrincipal(request), input)
		finish()
		if err != nil {
			writeError(writer, err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /api/v1/shared-spaces/{id}/files/directory", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		var input struct {
			Path string `json:"path"`
		}
		if err := decodeJSON(writer, request, &input); err != nil {
			writeError(writer, err)
			return
		}
		if err := spaces.CreateDirectory(request.Context(), request.PathValue("id"), input.Path, requestPrincipal(request)); err != nil {
			writeError(writer, err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /api/v1/shared-spaces/{id}/files/copy", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		var input struct {
			OldPath string `json:"oldPath"`
			NewPath string `json:"newPath"`
		}
		if err := decodeJSON(writer, request, &input); err != nil {
			writeError(writer, err)
			return
		}
		m, ok := spaces.(interface {
			CopyFile(context.Context, string, string, string, domain.Principal) error
		})
		if !ok {
			http.Error(writer, "storage copy unavailable", http.StatusNotImplemented)
			return
		}
		copyPath := m.CopyFile
		if request.URL.Query().Get("directory") == "true" {
			service, ok := spaces.(interface {
				CopyDirectory(context.Context, string, string, string, domain.Principal) error
			})
			if !ok {
				http.Error(writer, "directory copy unavailable", http.StatusNotImplemented)
				return
			}
			copyPath = service.CopyDirectory
		}
		finish := storageResponseWindow(http.NewResponseController(writer))
		err := copyPath(request.Context(), request.PathValue("id"), input.OldPath, input.NewPath, requestPrincipal(request))
		finish()
		if err != nil {
			writeError(writer, err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /api/v1/shared-spaces/{id}/files/rename", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		var input struct {
			OldPath string `json:"oldPath"`
			NewPath string `json:"newPath"`
		}
		if err := decodeJSON(writer, request, &input); err != nil {
			writeError(writer, err)
			return
		}
		if err := spaces.RenameFile(request.Context(), request.PathValue("id"), input.OldPath, input.NewPath, requestPrincipal(request)); err != nil {
			writeError(writer, err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("DELETE /api/v1/shared-spaces/{id}/files", requireAuthenticated(adminToken, func(writer http.ResponseWriter, request *http.Request) {
		if err := spaces.DeleteFile(request.Context(), request.PathValue("id"), request.URL.Query().Get("path"), requestPrincipal(request)); err != nil {
			writeError(writer, err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
}

func publicSharedSpace(space domain.SharedSpace) domain.SharedSpace {
	space.FileOwners = nil
	return space
}

// File operations can legitimately take longer than a short JSON request.
// Bound network writes when there is a response, independently of disk latency.
func storageResponseWindow(control *http.ResponseController) func() {
	_ = control.SetWriteDeadline(time.Time{})
	return func() { _ = control.SetWriteDeadline(time.Now().Add(30 * time.Second)) }
}

type uploadReader struct {
	reader  io.Reader
	control *http.ResponseController
	refresh time.Time
}

func (r *uploadReader) Read(b []byte) (int, error) {
	now := time.Now()
	if !now.Before(r.refresh) {
		_ = r.control.SetReadDeadline(now.Add(60 * time.Second))
		r.refresh = now.Add(time.Second)
	}
	return r.reader.Read(b)
}

// Refresh the write deadline as bytes flow so a large download can outlive
// the control plane's ordinary request timeout. Flush the first bytes promptly.
type downloadWriter struct {
	writer  http.ResponseWriter
	control *http.ResponseController
	started bool
}

func (w *downloadWriter) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	_ = w.control.SetWriteDeadline(time.Now().Add(30 * time.Second))
	n, err := w.writer.Write(b)
	if n > 0 && !w.started {
		w.started = true
		if err == nil {
			err = w.control.Flush()
		}
	}
	return n, err
}
