package server

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/enrollment"
	"github.com/xirang-grid/xirang/internal/identity"
	"github.com/xirang-grid/xirang/internal/webupdate"
)

func registerWebRoutes(mux *http.ServeMux, root string, updates *webupdate.Service) {
	root = filepath.Clean(root)
	index := filepath.Join(root, "index.html")
	mux.HandleFunc("GET /", func(writer http.ResponseWriter, request *http.Request) {
		if strings.HasPrefix(request.URL.Path, "/api/") {
			http.NotFound(writer, request)
			return
		}
		relative := strings.TrimPrefix(filepath.Clean("/"+request.URL.Path), "/")
		if updates != nil {
			data, name, releaseID := updates.Content(relative)
			if data != nil {
				writer.Header().Set("Cache-Control", "no-store")
				if strings.HasPrefix(name, "assets/") {
					writer.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				}
				if name == "index.html" {
					writer.Header().Set("X-Xirang-Web-Release", releaseID)
				}
				http.ServeContent(writer, request, filepath.Base(name), time.Time{}, bytes.NewReader(data))
				return
			}
			if releaseID != webupdate.Installed && strings.HasPrefix(relative, "brand/") {
				http.NotFound(writer, request)
				return
			}
		}
		candidate := filepath.Join(root, relative)
		if relative == "" {
			candidate = index
		}
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			if updates != nil && strings.HasPrefix(relative, "assets/") {
				http.NotFound(writer, request)
				return
			}
			candidate = index
			if _, indexErr := os.Stat(candidate); indexErr != nil {
				http.NotFound(writer, request)
				return
			}
		}
		writer.Header().Set("Cache-Control", "no-store")
		if updates != nil && candidate == index {
			writer.Header().Set("X-Xirang-Web-Release", webupdate.Installed)
		}
		if strings.Contains(candidate, string(filepath.Separator)+"assets"+string(filepath.Separator)) {
			writer.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		http.ServeFile(writer, request, candidate)
	})
}

func registerArtifactRoutes(mux *http.ServeMux, root string, nodes *enrollment.Service, builds BuildManager, adminToken string) {
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return
	}
	if resolvedRoot, err := filepath.EvalSymlinks(absoluteRoot); err == nil {
		absoluteRoot = resolvedRoot
	}
	mux.HandleFunc("GET /artifacts/{path...}", func(writer http.ResponseWriter, request *http.Request) {
		if !artifactRequestAuthorized(request, nodes, adminToken) {
			writeJSON(writer, http.StatusUnauthorized, map[string]string{"error": "artifact authentication required"})
			return
		}
		relative := filepath.Clean(request.PathValue("path"))
		if relative == "." || filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			http.NotFound(writer, request)
			return
		}
		if principal, ok := identity.PrincipalFromContext(request.Context()); ok && principal.Role != "admin" {
			buildID, _, nested := strings.Cut(filepath.ToSlash(relative), "/")
			if !nested || !serviceAvailable(builds) {
				http.NotFound(writer, request)
				return
			}
			build, err := builds.Get(request.Context(), buildID)
			if err != nil || !canAccessBuild(principal, build) {
				http.NotFound(writer, request)
				return
			}
		}
		candidate := filepath.Join(absoluteRoot, relative)
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			http.NotFound(writer, request)
			return
		}
		contained, err := filepath.Rel(absoluteRoot, resolved)
		if err != nil || contained == ".." || strings.HasPrefix(contained, ".."+string(filepath.Separator)) {
			http.NotFound(writer, request)
			return
		}
		if principal, ok := identity.PrincipalFromContext(request.Context()); ok && principal.Role != "admin" {
			requestedBuild, _, _ := strings.Cut(filepath.ToSlash(relative), "/")
			resolvedBuild, _, _ := strings.Cut(filepath.ToSlash(contained), "/")
			if requestedBuild != resolvedBuild {
				http.NotFound(writer, request)
				return
			}
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "application/octet-stream")
		writer.Header().Set("Cache-Control", "private, no-store")
		http.ServeFile(writer, request, resolved)
	})
}

func artifactRequestAuthorized(request *http.Request, nodes *enrollment.Service, adminToken string) bool {
	if _, ok := identity.PrincipalFromContext(request.Context()); ok || adminToken != "" && identity.AuthenticateBearer(request.Header.Get("Authorization"), adminToken) {
		return true
	}
	nodeID, certificate, ok := authenticatedNodeCertificate(request)
	if !ok || nodes == nil {
		return false
	}
	node, err := nodes.GetNode(request.Context(), nodeID)
	return err == nil && node.CertificateRevokedAt == nil && node.CertificateSerial == certificate.SerialNumber.Text(16) &&
		node.Status != domain.NodeStatusRejected && node.Status != domain.NodeStatusPendingApproval && node.Status != domain.NodeStatusDiscovered
}
