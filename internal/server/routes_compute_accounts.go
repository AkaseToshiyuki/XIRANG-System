package server

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/enrollment"
	"github.com/xirang-grid/xirang/internal/nativeupdate"
	"github.com/xirang-grid/xirang/pkg/version"
)

type ComputeAccountStore interface {
	ComputeAccountPlan(context.Context, string) (domain.ComputeAccountPlan, error)
	PutInteractiveIdentity(context.Context, domain.InteractiveIdentity, uint64, domain.AuditEvent) error
}

func registerComputeAccounts(mux *http.ServeMux, store ComputeAccountStore, nodes *enrollment.Service) {
	authenticated := func(r *http.Request) (domain.Node, bool) {
		id, cert, ok := authenticatedNodeCertificate(r)
		if !ok {
			return domain.Node{}, false
		}
		node, err := nodes.GetNode(r.Context(), id)
		if err != nil || node.CertificateRevokedAt != nil || node.RemovedAt != nil || node.CertificateSerial != cert.SerialNumber.Text(16) {
			return domain.Node{}, false
		}
		switch node.Status {
		case domain.NodeStatusReady, domain.NodeStatusCordoned, domain.NodeStatusDraining, domain.NodeStatusOffline, domain.NodeStatusUnreachable:
			return node, true
		}
		return domain.Node{}, false
	}
	mux.HandleFunc("GET /api/v1/native-update", func(w http.ResponseWriter, r *http.Request) {
		node, ok := authenticated(r)
		if !ok {
			writeError(w, enrollment.ErrUnauthorized)
			return
		}
		if node.Status != domain.NodeStatusCordoned || node.DesiredStatus != "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		serveNativeUpdate(w, r, nativeupdate.Directory, node.ID, node.Architecture, version.Current())
	})
	mux.HandleFunc("GET /api/v1/compute-accounts", func(w http.ResponseWriter, r *http.Request) {
		node, ok := authenticated(r)
		if !ok {
			writeError(w, enrollment.ErrUnauthorized)
			return
		}
		plan, err := store.ComputeAccountPlan(r.Context(), node.ID)
		if err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, plan)
	})
	mux.HandleFunc("POST /api/v1/compute-accounts", func(w http.ResponseWriter, r *http.Request) {
		node, ok := authenticated(r)
		if !ok {
			writeError(w, enrollment.ErrUnauthorized)
			return
		}
		id := node.ID
		var binding domain.InteractiveIdentity
		if err := decodeJSON(w, r, &binding); err != nil {
			writeError(w, err)
			return
		}
		if !binding.Automatic || binding.NodeID != id || binding.Revision == 0 || binding.Validate() != nil {
			writeError(w, enrollment.ErrUnauthorized)
			return
		}
		err := store.PutInteractiveIdentity(r.Context(), binding, binding.Revision-1, domain.AuditEvent{ID: "compute_" + id + "." + binding.OwnerID + "." + strconv.FormatUint(binding.Revision, 10), ActorType: "node", ActorID: id, Action: "compute.identity.provisioned", TargetKind: "user", TargetID: binding.OwnerID, Outcome: "succeeded", OccurredAt: time.Now().UTC()})
		if err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
