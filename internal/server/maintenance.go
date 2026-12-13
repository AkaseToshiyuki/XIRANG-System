package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/enrollment"
	"github.com/xirang-grid/xirang/internal/identity"
	"github.com/xirang-grid/xirang/internal/scheduler"
)

type MaintenanceStore interface {
	GetMaintenance(context.Context) (domain.Maintenance, error)
	SaveMaintenance(context.Context, domain.Maintenance, uint64) error
	ListActiveJobs(context.Context) ([]domain.Job, error)
}
type maintenanceProgress struct {
	ObservedAt   time.Time `json:"observedAt"`
	Jobs         int       `json:"jobs"`
	Builds       int       `json:"builds"`
	PendingNodes []string  `json:"pendingNodes"`
	Issue        string    `json:"issue,omitempty"`
}
type maintenanceView struct {
	Active    bool                 `json:"active"`
	Revision  uint64               `json:"revision"`
	Restoring bool                 `json:"restoring"`
	Progress  *maintenanceProgress `json:"progress,omitempty"`
}
type maintenanceCommands interface {
	CommandQueue
	NodeActive(string) bool
}

type MaintenanceService struct {
	mu              sync.Mutex
	store           MaintenanceStore
	nodes           *enrollment.Service
	commands        maintenanceCommands
	jobs            JobManager
	stopInteractive func(context.Context, domain.Principal, string, bool) (domain.Job, error)
	builds          BuildManager
	wake            chan struct{}
	progress        *maintenanceProgress
}

func NewMaintenance(store MaintenanceStore, nodes *enrollment.Service, commands maintenanceCommands, jobs JobManager, stop func(context.Context, domain.Principal, string, bool) (domain.Job, error), builds BuildManager) *MaintenanceService {
	return &MaintenanceService{store: store, nodes: nodes, commands: commands, jobs: jobs, stopInteractive: stop, builds: builds, wake: make(chan struct{}, 1)}
}

func (m *MaintenanceService) view(s domain.Maintenance) maintenanceView {
	return maintenanceView{s.Active, s.Revision, !s.Active && len(s.RestoreModes) > 0, m.progress}
}
func (m *MaintenanceService) status(ctx context.Context) (maintenanceView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.store.GetMaintenance(ctx)
	return m.view(s), err
}

func (m *MaintenanceService) change(ctx context.Context, actor domain.Principal, active bool, revision uint64) (maintenanceView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.store.GetMaintenance(ctx)
	if err != nil {
		return maintenanceView{}, err
	}
	if actor.Role != "admin" {
		return maintenanceView{}, identity.ErrForbidden
	}
	if revision != s.Revision {
		return maintenanceView{}, enrollment.ErrConflict
	}
	if s.Active == active {
		return m.view(s), nil
	}
	if !active && m.progress == nil {
		// A rapid exit must not overtake the first cancellation sweep.
		if err := m.cancelWork(ctx, s.Actor, &maintenanceProgress{}); err != nil {
			return maintenanceView{}, err
		}
	}
	s.Active = active
	s.Revision++
	s.Actor = actor.Subject
	s.ChangedAt = time.Now().UTC()
	if err = m.store.SaveMaintenance(ctx, s, revision); err != nil {
		return maintenanceView{}, err
	}
	m.progress = nil
	select {
	case m.wake <- struct{}{}:
	default:
	}
	return m.view(s), nil
}

// Manual mode changes and maintenance use the same serialization and command path.
func (m *MaintenanceService) manualMode(ctx context.Context, id string, send func() error) error {
	if m == nil {
		return send()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.store.GetMaintenance(ctx)
	if err != nil {
		return err
	}
	if s.Active || s.RestoreModes[id] != "" {
		return domain.ErrMaintenance
	}
	return send()
}

func (m *MaintenanceService) Run(ctx context.Context, onError func(error)) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := m.reconcile(ctx); err != nil && ctx.Err() == nil {
			onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
		case <-ticker.C:
		}
	}
}

func (m *MaintenanceService) reconcile(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.store.GetMaintenance(ctx)
	if err != nil {
		m.progress = nil
		return err
	}
	if !s.Active && len(s.RestoreModes) == 0 {
		m.progress = nil
		return nil
	}
	p := &maintenanceProgress{ObservedAt: time.Now().UTC(), PendingNodes: []string{}}
	var problems []error
	if s.Active {
		problems = append(problems, m.cancelWork(ctx, s.Actor, p))
	}
	problems = append(problems, m.reconcileNodes(ctx, s, p))
	err = errors.Join(problems...)
	if err != nil {
		p.Issue = err.Error()
	}
	m.progress = p
	return err
}

func (m *MaintenanceService) cancelWork(ctx context.Context, subject string, p *maintenanceProgress) error {
	actor := domain.Principal{Subject: subject, Role: "admin", AuthMethod: "maintenance"}
	jobs, err := m.store.ListActiveJobs(ctx)
	var problems []error
	problems = append(problems, err)
	p.Jobs = len(jobs)
	for _, job := range jobs {
		// Each controller replays its durable cancellation until settlement.
		if job.Status == domain.JobStatusCanceling {
			continue
		}
		if job.IsInteractive() {
			_, err = m.stopInteractive(ctx, actor, job.ID, true)
		} else {
			_, err = m.jobs.Cancel(ctx, job.ID, scheduler.CancelRequest{Reason: "cluster maintenance"})
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", job.ID, err))
		}
	}
	if manager, ok := m.builds.(interface{ ActiveBuildIDs() []string }); ok {
		ids := manager.ActiveBuildIDs()
		p.Builds = len(ids)
		for _, id := range ids {
			if _, err = m.builds.Cancel(ctx, id, actor); err != nil {
				problems = append(problems, fmt.Errorf("%s: %w", id, err))
			}
		}
	}
	return errors.Join(problems...)
}

func (m *MaintenanceService) reconcileNodes(ctx context.Context, s domain.Maintenance, p *maintenanceProgress) error {
	nodes, err := m.nodes.ListNodes(ctx)
	if err != nil {
		return err
	}
	if s.RestoreModes == nil {
		s.RestoreModes = make(map[string]domain.NodeStatus)
	}
	seen := make(map[string]bool, len(nodes))
	var problems []error
	changed := false
	for _, n := range nodes {
		if n.CertificateRevokedAt != nil {
			continue
		}
		switch n.Status {
		case domain.NodeStatusReady, domain.NodeStatusCordoned, domain.NodeStatusDraining, domain.NodeStatusUnreachable, domain.NodeStatusOffline, domain.NodeStatusEnrolling:
		default:
			continue
		}
		seen[n.ID] = true
		target := s.RestoreModes[n.ID]
		if s.Active {
			target = domain.NodeStatusDraining
		}
		if target == "" {
			continue
		}
		label := n.DisplayName
		if label == "" {
			label = n.Name
		}
		if label == "" {
			label = n.ID
		}
		if n.PendingModeCommandID != "" || !m.commands.NodeActive(n.ID) || n.Status == domain.NodeStatusOffline || n.Status == domain.NodeStatusUnreachable || n.Status == domain.NodeStatusEnrolling {
			p.PendingNodes = append(p.PendingNodes, label)
			continue
		}
		if s.Active && n.Status == target && !slices.Contains(n.Capabilities, domain.MaintenanceDrainCapability) {
			p.PendingNodes = append(p.PendingNodes, label)
			problems = append(problems, fmt.Errorf("%s: Agent does not support maintenance drain confirmation", label))
			continue
		}
		verified := n.MaintenanceDrainRevision == s.Revision
		if !s.Active {
			verified = n.MaintenanceDrainRevision == 0
		}
		if n.Status == target && verified {
			if !s.Active {
				delete(s.RestoreModes, n.ID)
				changed = true
			}
			continue
		}
		p.PendingNodes = append(p.PendingNodes, label)
		if s.Active && s.RestoreModes[n.ID] == "" {
			// Commit restoration intent before issuing a command, including across a restart.
			s.RestoreModes[n.ID] = n.Status
			if err := m.store.SaveMaintenance(ctx, s, s.Revision); err != nil {
				return err
			}
		}
		next := target
		if n.Status == domain.NodeStatusReady && target == domain.NodeStatusDraining || n.Status == domain.NodeStatusDraining && target == domain.NodeStatusReady {
			next = domain.NodeStatusCordoned
		}
		prefix := domain.MaintenanceRestorePrefix
		if s.Active {
			prefix = domain.MaintenanceCommandPrefix(s.Revision)
		}
		_, _, err := sendNodeMode(ctx, m.nodes, m.commands, n.ID, next, "cluster maintenance", prefix)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", n.ID, err))
		}
	}
	for id := range s.RestoreModes {
		if !seen[id] {
			delete(s.RestoreModes, id)
			changed = true
		}
	}
	if changed {
		problems = append(problems, m.store.SaveMaintenance(ctx, s, s.Revision))
	}
	slices.Sort(p.PendingNodes)
	return errors.Join(problems...)
}

func registerMaintenanceRoutes(mux *http.ServeMux, m *MaintenanceService, token string) {
	mux.HandleFunc("GET /api/v1/system/native-readiness", requireAuthenticated(token, func(w http.ResponseWriter, r *http.Request) {
		if requestPrincipal(r).Role != "admin" {
			writeError(w, identity.ErrForbidden)
			return
		}
		id := r.URL.Query().Get("nodeId")
		if _, err := m.nodes.GetNode(r.Context(), id); err != nil {
			writeError(w, err)
			return
		}
		jobs, err := m.store.ListActiveJobs(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		ready := !slices.ContainsFunc(jobs, func(job domain.Job) bool { return blocksNativeSwitch(job, id) })
		if manager, ok := m.builds.(interface{ ActiveBuildIDs() []string }); ok {
			ready = ready && len(manager.ActiveBuildIDs()) == 0
		} else if m.builds != nil {
			ready = false
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]bool{"ready": ready})
	}))
	for _, method := range []string{"GET", "PUT"} {
		mux.HandleFunc(method+" /api/v1/system/maintenance", requireAuthenticated(token, func(w http.ResponseWriter, r *http.Request) {
			actor := requestPrincipal(r)
			if actor.Role != "admin" {
				writeError(w, identity.ErrForbidden)
				return
			}
			var view maintenanceView
			var err error
			if r.Method == http.MethodGet {
				view, err = m.status(r.Context())
			} else {
				var input struct {
					Active    *bool   `json:"active"`
					Revision  *uint64 `json:"revision"`
					Confirmed bool    `json:"confirmed"`
				}
				if err = decodeJSON(w, r, &input); err == nil {
					if input.Active == nil || input.Revision == nil || !input.Confirmed {
						err = identity.ErrInvalid
					} else {
						view, err = m.change(r.Context(), actor, *input.Active, *input.Revision)
					}
				}
			}
			if err != nil {
				writeError(w, err)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusOK, view)
		}))
	}
}
