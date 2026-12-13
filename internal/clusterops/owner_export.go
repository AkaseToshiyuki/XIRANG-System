package clusterops

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/mountcontrol"
	"github.com/xirang-grid/xirang/internal/networkhealth"
)

type clientAddressVerifier func(context.Context, domain.Node, netip.Addr) (verified, conflict bool)

// A controller may use a live mTLS peer or the node's pinned SSH key as proof
// of ownership. Neither an advertised interface nor reciprocal ping alone is
// sufficient to add an NFS AUTH_SYS client.
func (s *Service) EnableOwnerExportVerification(verify clientAddressVerifier) {
	s.verifyClient = verify
}

type exportObservation struct {
	args    []string
	expires time.Time
}

type ownerClientPaths struct {
	paths        []networkhealth.Path
	keep         string
	verifiedKeep bool
	problem      string
}

func confirmedOwnerAddress(previous domain.SharedSpaceNodeResult, generation string) string {
	if previous.OwnerClientAddress != "" {
		return previous.OwnerClientAddress
	}
	if previous.OwnerGeneration == generation && previous.Status == "mounted" {
		return previous.ClientAddress
	}
	return ""
}

func ownerClientEligible(node domain.Node, now time.Time) bool {
	// Older installations may have a pre-existing certificate without an approval timestamp.
	return node.CertificateSerial != "" && (node.CertificateNotAfter == nil || node.CertificateNotAfter.After(now)) && node.CertificateRevokedAt == nil && node.RemovedAt == nil &&
		(node.Status == domain.NodeStatusReady || node.Status == domain.NodeStatusCordoned || node.Status == domain.NodeStatusDraining ||
			node.Status == domain.NodeStatusOffline || node.Status == domain.NodeStatusUnreachable)
}

func (s *Service) ownerClientPaths(ctx context.Context, node domain.Node, lookup func(context.Context, string) ([]networkhealth.Path, error), previous domain.SharedSpaceNodeResult, generation string) ownerClientPaths {
	var result ownerClientPaths
	if !ownerClientEligible(node, s.now()) {
		result.problem = "owner export requires an enrolled node with an active certificate"
		return result
	}
	old := confirmedOwnerAddress(previous, generation)
	if nodeNotOnline(node) {
		// A short control outage need not withdraw an established mount. Only
		// retain a rule which is already effective, never add an offline host.
		if ip, err := netip.ParseAddr(old); err == nil && s.now().Sub(node.LastSeenAt) <= networkhealth.ProbeMaxAge {
			if _, conflict := s.verifyClient(ctx, node, ip); !conflict {
				result.keep = old
			}
		}
		result.problem = "node is offline or unreachable"
		return result
	}
	paths, err := lookup(ctx, node.ID)
	verified := map[string]bool{}
	conflict := map[string]bool{}
	verify := func(value string) bool {
		if ok, seen := verified[value]; seen {
			return ok
		}
		addr, err := netip.ParseAddr(value)
		ok := err == nil && addr.Unmap().String() == value && addr.Zone() == "" && addr.IsGlobalUnicast() && !addr.IsLoopback()
		if ok {
			ok, conflict[value] = s.verifyClient(ctx, node, addr)
		}
		verified[value] = ok && !conflict[value]
		return verified[value]
	}
	for _, path := range paths {
		if verify(path.SourceAddress) {
			result.paths = append(result.paths, path)
		}
	}
	if old != "" && (len(result.paths) == 0 || result.paths[0].SourceAddress != old) {
		// An active mount may need its old path until the worker is idle.
		// Retain an existing rule only if the address still belongs to that
		// node. Avoid destructive changes while the topology warms after
		// controller restart; this grace can never add a missing permission.
		result.verifiedKeep = verify(old)
		if result.verifiedKeep || !conflict[old] && s.now().Sub(s.startedAt) < networkhealth.ProbeMaxAge && len(paths) == 0 {
			result.keep = old
		}
	}
	if len(result.paths) == 0 {
		result.problem = "waiting for a fresh reciprocal NFS path"
		if err == nil && len(paths) > 0 {
			result.problem = "waiting for authenticated ownership of the NFS client address"
		}
	}
	return result
}

// reconcileOwnerExport computes a complete policy for just this native volume.
// Probe failures are per-node. Address checks for SSH-only fabric routes have
// bounded fan-out; the source receives one exact set ahead of all native mounts.
func (s *Service) reconcileOwnerExport(ctx context.Context, source domain.Node, space domain.SharedSpace, targets []domain.Node, previous map[string]domain.SharedSpaceNodeResult) (map[string]ownerClientPaths, error) {
	build := space.Purpose == domain.SharedSpacePurposeBuild
	if build && (space.ID != domain.BuildSpaceID || s.paths == nil || !slices.Contains(source.Capabilities, mountcontrol.BuildExportCapability)) {
		return nil, errors.New("shared Build requires source Agent support and authenticated network paths")
	}
	if !build && (space.OwnerGeneration == "" || s.paths == nil || !slices.Contains(source.Capabilities, mountcontrol.OwnerExportCapability)) {
		return nil, nil
	}
	if s.verifyClient == nil {
		return nil, errors.New("NFS client identity verifier is unavailable")
	}
	lookup := s.paths.PathsTo(ctx, source.ID)
	plans := make(map[string]ownerClientPaths, len(targets))
	var mu sync.Mutex
	work := make(chan domain.Node)
	var workers sync.WaitGroup
	for range min(8, len(targets)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for node := range work {
				p := s.ownerClientPaths(ctx, node, lookup, previous[node.ID], space.OwnerGeneration)
				mu.Lock()
				plans[node.ID] = p
				mu.Unlock()
			}
		}()
	}
	for _, node := range targets {
		if node.ID != source.ID {
			work <- node
		}
	}
	close(work)
	workers.Wait()
	if err := ctx.Err(); err != nil {
		return plans, err
	}
	addresses := map[string]string{}
	for _, p := range plans {
		if p.keep != "" {
			if _, exists := addresses[p.keep]; !exists {
				addresses[p.keep] = "keep=" + p.keep
			}
		}
		for _, path := range p.paths {
			addresses[path.SourceAddress] = path.SourceAddress
		}
	}
	args := []string{"owner-export-clients", space.ID, space.OwnerGeneration}
	if build {
		args = []string{"build-export-clients", space.ID, space.SourcePath}
	}
	for _, arg := range addresses {
		args = append(args, arg)
	}
	slices.Sort(args[3:])
	cached := s.ownerExports[space.ID]
	if cached.expires.After(s.now()) && slices.Equal(cached.args, args) {
		return plans, nil
	}
	_, err := s.runner.Run(ctx, source, args...)
	if err != nil {
		delete(s.ownerExports, space.ID)
		return plans, fmt.Errorf("reconcile owner NFS export: %w", err)
	}
	s.ownerExports[space.ID] = exportObservation{args: args, expires: s.now().Add(2 * time.Minute)}
	return plans, nil
}
