package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/nativeupdate"
	"github.com/xirang-grid/xirang/pkg/version"
)

// The installer, running locally as root, owns the staging directory. No API
// request can publish a plan or choose a path on the controller.
func serveNativeUpdate(w http.ResponseWriter, r *http.Request, dir, id, arch string, build version.Info) {
	w.Header().Set("Cache-Control", "no-store")
	raw, err := os.ReadFile(filepath.Join(dir, "plan.json"))
	if errors.Is(err, os.ErrNotExist) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var p nativeupdate.Plan
	if err != nil || len(raw) > 16384 || json.Unmarshal(raw, &p) != nil {
		http.Error(w, "invalid local update plan", http.StatusServiceUnavailable)
		return
	}
	if !p.Valid(id, arch, time.Now()) || p.Version != build.Version || p.Commit != build.Commit {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.URL.RawQuery == "" {
		writeJSON(w, http.StatusOK, p)
		return
	}
	if r.URL.RawQuery != "download="+p.Nonce {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(dir, p.Name()+".tar.gz"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, p.Name(), time.Time{}, f)
}

// A historical page can omit long-running allocations. Inspect the active index
// and all MPI members, without fetching job logs or issuing a drain.
func blocksNativeSwitch(job domain.Job, node string) bool {
	if job.Status == domain.JobStatusQueued || job.Status == domain.JobStatusPending || (job.IsInteractive() && job.Status == domain.JobStatusRunning) {
		return false
	}
	if job.NodeID == node {
		return true
	}
	if job.Allocation != nil {
		for _, m := range job.Allocation.Members {
			if m.NodeID == node {
				return true
			}
		}
	}
	return job.NodeID == "" && (job.Allocation == nil || len(job.Allocation.Members) == 0)
}
