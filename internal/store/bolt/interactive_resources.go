package bolt

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/xirang-grid/xirang/internal/cpuplacement"
	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/scheduler"
	"go.etcd.io/bbolt"
)

// Batch reservations do not identify individual GPUs. A terminal and a batch
// job can share a node when they use independent GPU driver pools.
func enforceInteractiveIsolation(tx *bbolt.Tx, job domain.Job, nodeID string) error {
	requestedCPU, err := domain.ParseCPUSet(job.Task.Placement.CPUSet)
	if err != nil {
		return scheduler.ErrInvalidJob
	}
	return eachActiveJob(tx, func(other domain.Job) error {
		if other.ID == job.ID || other.NodeID != nodeID || other.Interactive == nil {
			return nil
		}
		for resource, quantity := range job.Task.Resources.Devices {
			if quantity > 0 && other.HoldsInteractiveGPUResource(resource) {
				return scheduler.ErrNoCapacity
			}
		}
		leases := []domain.InteractiveResourceSet{other.Interactive.AppliedResources(other.Task.Resources)}
		if other.Interactive.Resize != nil {
			leases = append(leases, other.Interactive.Resize.Target)
		}
		for _, lease := range leases {
			for _, cpu := range requestedCPU {
				if slices.Contains(lease.CPUs, cpu) {
					return scheduler.ErrNoCapacity
				}
			}
		}
		return nil
	})
}

// A UID may be shared only by the identical binding on an upgraded node.
// Concurrent terminals access one kernel project quota. A quota change must
// finish before another terminal can join that workspace.
func checkInteractivePeers(tx *bbolt.Tx, node domain.Node, job domain.Job, limit int64) error {
	return eachActiveJob(tx, func(other domain.Job) error {
		if other.ID == job.ID || other.NodeID != node.ID || other.Interactive == nil || other.Interactive.Identity.UID != job.Interactive.Identity.UID {
			return nil
		}
		peer := other.Interactive
		if !slices.Contains(node.Capabilities, domain.InteractiveMultiCapability) || peer.Identity != job.Interactive.Identity {
			return scheduler.ErrConflict
		}
		if peer.AppliedResources(other.Task.Resources).Resources.EphemeralStorageBytes != limit || peer.Resize != nil && peer.Resize.Target.Resources.EphemeralStorageBytes != limit {
			return scheduler.ErrConflict
		}
		return nil
	})
}

func selectInteractiveResources(tx *bbolt.Tx, job domain.Job, node domain.Node, resources domain.ResourceVector, coreCount uint32, now time.Time) (domain.InteractiveResourceSet, error) {
	if job.Interactive != nil {
		workspace, found, err := workspaceFromBucket(tx, domain.InteractiveWorkspaceID(job.Interactive.Identity))
		if err != nil {
			return domain.InteractiveResourceSet{}, err
		}
		if found && resources.EphemeralStorageBytes == 0 {
			resources.EphemeralStorageBytes = workspace.LimitBytes
		}
	}
	if node.InteractiveResources != nil && slices.Contains(node.InteractiveResources.StorageOwners, job.OwnerID) && resources.EphemeralStorageBytes == 0 {
		return domain.InteractiveResourceSet{}, scheduler.ErrInvalidJob
	}
	if err := checkInteractivePeers(tx, node, job, resources.EphemeralStorageBytes); err != nil {
		return domain.InteractiveResourceSet{}, err
	}
	selected := domain.InteractiveResourceSet{Resources: resources}
	if coreCount == 0 && len(resources.Devices) == 0 && resources.EphemeralStorageBytes == 0 {
		return selected, selected.Validate()
	}
	inventory, err := domain.InteractiveInventoryForNode(node, now)
	if err != nil {
		return selected, err
	}
	if coreCount > 4096 {
		return selected, scheduler.ErrInvalidJob
	}
	totalGPU := int64(0)
	for resource, quantity := range resources.Devices {
		if !domain.IsComputeGPUResource(resource) || quantity <= 0 || quantity > 256-totalGPU {
			return selected, scheduler.ErrInvalidJob
		}
		totalGPU += quantity
	}
	topo, free := inventoryLocality(inventory.NUMADomains)
	usedGPU, usedCPU := map[string]bool{}, map[uint32]bool{}
	err = eachActiveJob(tx, func(other domain.Job) error {
		if other.ID == job.ID {
			return nil
		}
		onNode := other.NodeID == node.ID
		if other.Allocation != nil {
			for _, member := range other.Allocation.Members {
				onNode = onNode || member.NodeID == node.ID
			}
		}
		if !onNode {
			return nil
		}
		if other.Interactive == nil {
			for resource := range resources.Devices {
				if other.Task.Resources.Devices[resource] > 0 {
					return scheduler.ErrNoCapacity
				}
			}
			cpus, e := domain.ParseCPUSet(other.Task.Placement.CPUSet)
			if e != nil {
				return e
			}
			for _, cpu := range cpus {
				usedCPU[cpu] = true
			}
			return nil
		}
		applied := other.Interactive.AppliedResources(other.Task.Resources)
		leases := []domain.InteractiveResourceSet{applied}
		if coreCount == 0 {
			discountRecentQuota(free, inventory, other, applied)
		}
		if other.Interactive.Resize != nil {
			leases = append(leases, other.Interactive.Resize.Target)
		}
		for _, lease := range leases {
			for _, g := range lease.GPUs {
				usedGPU[g.UUID] = true
			}
			for _, cpu := range lease.CPUs {
				usedCPU[cpu] = true
			}
		}
		return nil
	})
	if err != nil {
		return selected, err
	}
	// Preserve existing identities first during growth/shrink; a request never
	// silently trades a live device for another GPU from the same vendor.
	old := domain.InteractiveResourceSet{}
	if job.Interactive != nil {
		old = job.Interactive.AppliedResources(job.Task.Resources)
	}
	var cores [][]uint32
	retainedCPUs := make(map[uint32]bool, len(old.CPUs))
	for _, cpu := range old.CPUs {
		retainedCPUs[cpu] = true
	}
	requestedCPUs := int((resources.MilliCPU + 999) / 1000)
	if coreCount > 0 {
		requestedCPUs = int(coreCount)
		cores, free = exclusiveCoreCandidates(inventory.Cores, usedCPU, retainedCPUs, requestedCPUs, topo)
		topo.AvailableCores = map[uint32]uint32{}
		for _, siblings := range cores {
			for _, c := range siblings {
				topo.AvailableCores[c] = siblings[0]
			}
		}
		if len(cores) < requestedCPUs {
			return selected, scheduler.ErrNoCapacity
		}
	}
	devices, err := selectInteractiveGPUs(inventory, resources.Devices, usedGPU, old.GPUs, requestedCPUs, free, topo)
	if err != nil {
		return selected, err
	}
	byID := make(map[string]domain.InteractiveGPU, len(inventory.GPUs))
	for _, gpu := range inventory.GPUs {
		byID[gpu.UUID] = gpu
	}
	for _, d := range devices {
		selected.GPUs = append(selected.GPUs, byID[d.ID])
	}
	if coreCount > 0 {
		ranks := topo.CPURanks(devices)
		rank := func(cpu uint32) int {
			if r, ok := ranks[cpu]; ok {
				return r
			}
			return len(ranks)
		}
		slices.SortStableFunc(cores, func(a, b []uint32) int {
			keepA, keepB := retainedCPUs[a[0]], retainedCPUs[b[0]]
			if keepA != keepB {
				if keepA {
					return -1
				}
				return 1
			}
			return cmp.Compare(rank(a[0]), rank(b[0]))
		})
		for _, core := range cores[:coreCount] {
			selected.CPUs = append(selected.CPUs, core...)
		}
	}
	slices.Sort(selected.CPUs)
	if coreCount > 0 {
		selected.Resources.MilliCPU = int64(len(selected.CPUs)) * 1000
	}
	return selected, selected.ValidateInventory(inventory, job.OwnerID)
}

// Keep cards already held by the lease. Additional cards must match their
// vendor quota, and should be local to all the cards selected so far.
func selectInteractiveGPUs(inventory domain.InteractiveInventory, requested map[string]int64, used map[string]bool, previous []domain.InteractiveGPU, cpuCount int, free map[int]int, topo cpuplacement.Locality) ([]cpuplacement.DeviceCandidate, error) {
	if len(requested) == 0 {
		return nil, nil
	}
	groups := map[string][]cpuplacement.DeviceCandidate{}
	byID := map[string]domain.InteractiveGPU{}
	candidate := func(g domain.InteractiveGPU) cpuplacement.DeviceCandidate {
		node := -1
		if n, ok := inventory.GPUNUMANodes[g.UUID]; ok {
			node = int(n)
		}
		return cpuplacement.DeviceCandidate{ID: g.UUID, Node: node, Affinity: inventory.GPUAffinity[g.UUID]}
	}
	for _, gpu := range inventory.GPUs {
		resource := gpu.ResourceName()
		if used[gpu.UUID] || requested[resource] == 0 {
			continue
		}
		groups[resource] = append(groups[resource], candidate(gpu))
		byID[gpu.UUID] = gpu
	}
	kept := map[string]int64{}
	var retained []cpuplacement.DeviceCandidate
	for _, gpu := range previous {
		resource := gpu.ResourceName()
		if kept[resource] >= requested[resource] {
			continue
		}
		if byID[gpu.UUID] != gpu {
			return nil, scheduler.ErrNoCapacity
		}
		retained = append(retained, candidate(gpu))
		kept[resource]++
	}
	selected := cpuplacement.RankDevicePools(groups, requested, retained, cpuCount, free, topo)
	if selected == nil {
		return nil, scheduler.ErrNoCapacity
	}
	return selected, nil
}

// Account for known terminal demand admitted since the agent's last sample.
// This is only a ranking hint. Masks on shared CPUs are chosen on the host.
// A lease spanning multiple or unknown GPU nodes has no unique CPU locality.
func discountRecentQuota(free map[int]int, inventory domain.InteractiveInventory, job domain.Job, applied domain.InteractiveResourceSet) {
	if len(free) == 0 {
		return
	}
	localWidth := func(lease domain.InteractiveResourceSet) (int, int) {
		if len(lease.CPUs) > 0 || len(lease.GPUs) == 0 {
			return -1, 0
		}
		node, known := inventory.GPUNUMANodes[lease.GPUs[0].UUID]
		if !known {
			return -1, 0
		}
		for _, g := range lease.GPUs[1:] {
			if n, ok := inventory.GPUNUMANodes[g.UUID]; !ok || n != node {
				return -1, 0
			}
		}
		return int(node), int((lease.Resources.MilliCPU + 999) / 1000)
	}
	node, width := localWidth(applied)
	if node < 0 {
		return
	}
	charge := 0
	if job.CreatedAt.After(inventory.ObservedAt) {
		charge = width
	}
	if resize := job.Interactive.Resize; resize != nil && resize.RequestedAt.After(inventory.ObservedAt) {
		if targetNode, targetWidth := localWidth(resize.Target); targetNode == node {
			charge += max(0, targetWidth-width)
		}
	}
	if charge > 0 {
		free[node] = max(0, free[node]-charge)
	}
}

func exclusiveCoreCandidates(pool [][]uint32, used, retained map[uint32]bool, count int, topo cpuplacement.Locality) ([][]uint32, map[int]int) {
	var cores [][]uint32
	free, kept := map[int]int{}, map[int]int{}
	numRetained := 0
	for _, core := range pool {
		if slices.ContainsFunc(core, func(cpu uint32) bool { return used[cpu] }) {
			continue
		}
		cores = append(cores, core)
		node, known := topo.CPUs[core[0]]
		if known {
			free[node]++
		}
		if retained[core[0]] {
			numRetained++
			if known {
				kept[node]++
			}
		}
	}
	// GPUs added during resize must also suit the physical cores being kept.
	growth := max(0, count-numRetained)
	for node, capacity := range free {
		free[node] = min(capacity, kept[node]+growth)
	}
	return cores, free
}

// The inventory is validated before admission. Missing domains on older agents
// leave the original GPU order and exclusive-core order intact.
func inventoryLocality(domains []domain.InteractiveNUMADomain) (cpuplacement.Locality, map[int]int) {
	t := cpuplacement.Locality{CPUs: map[uint32]int{}, Sockets: map[int]int{}, Distances: map[int]map[int]int{}}
	free := map[int]int{}
	for _, d := range domains {
		node := int(d.ID)
		cpus, _ := domain.ParseCPUSet(d.CPUs)
		for _, cpu := range cpus {
			t.CPUs[cpu] = node
		}
		if d.Socket != nil {
			t.Sockets[node] = int(*d.Socket)
		}
		if d.FreeQuotaCores != nil {
			free[node] = int(*d.FreeQuotaCores)
		}
		if len(d.Distances) > 0 {
			t.Distances[node] = map[int]int{}
			for dest, value := range d.Distances {
				t.Distances[node][int(dest)] = int(value)
			}
		}
	}
	return t, free
}

func (store *Store) RequestInteractiveResize(ctx context.Context, jobID string, previous uint64, id string, resources domain.ResourceVector, cores uint32, now time.Time) (domain.Job, error) {
	if err := ctx.Err(); err != nil {
		return domain.Job{}, err
	}
	if !domain.ValidInteractiveID(id) || resources.Validate() != nil || resources.MilliCPU <= 0 || resources.MilliCPU > 1_000_000 || resources.MemoryBytes < 16<<20 || resources.EphemeralStorageBytes%1024 != 0 || cores > 4096 {
		return domain.Job{}, scheduler.ErrInvalidJob
	}
	var result domain.Job
	err := store.database.Update(func(tx *bbolt.Tx) error {
		if err := admitWork(tx); err != nil {
			return err
		}
		job, err := jobFromBucket(tx, jobID)
		if err != nil {
			return err
		}
		if job.Interactive == nil || job.Status.Terminal() || job.Status == domain.JobStatusCanceling || job.Interactive.Final || !job.Interactive.ExpiresAt.After(now) {
			return scheduler.ErrConflict
		}
		current := job.Interactive
		if current.Revision != previous || current.Resize != nil || previous == ^uint64(0) {
			return scheduler.ErrConflict
		}
		node, err := nodeFromBucket(tx, job.NodeID)
		if err != nil {
			return err
		}
		if _, err := domain.InteractiveInventoryForNode(node, now); err != nil {
			return err
		}
		target, err := selectInteractiveResources(tx, job, node, resources, cores, now)
		if err != nil {
			return err
		}
		original := current.AppliedResources(job.Task.Resources)
		if target.Equal(original) {
			result = job
			return nil
		}
		if original.Resources.EphemeralStorageBytes == 0 && target.Resources.EphemeralStorageBytes > 0 {
			return scheduler.ErrInvalidJob
		}
		held := domain.HeldInteractiveResources(original, target)
		node.Allocated, err = node.Allocated.Subtract(job.Task.Resources)
		if err != nil {
			return err
		}
		job.Task.Resources = held
		current.Lease = &original
		if err := reserveWorkspace(tx, &job, &node, now); err != nil {
			return err
		}
		available, err := node.Allocatable.Subtract(node.Allocated)
		if err != nil || !available.Fits(job.Task.Resources) {
			return scheduler.ErrNoCapacity
		}
		if err := enforceOwnerAdmission(tx, job); err != nil {
			return err
		}
		if err := enforceQueueAdmission(tx, job, now); err != nil {
			return err
		}
		if err := enforceNodeReservation(tx, job, job.NodeID, now); err != nil {
			return err
		}
		current.Resize = &domain.InteractiveResize{ID: id, Revision: previous + 1, Target: target, ExclusiveCores: cores, RequestedAt: now.UTC()}
		current.LastResize = nil
		node.Allocated = node.Allocated.Add(job.Task.Resources)
		node.Revision++
		node.UpdatedAt = now.UTC()
		job.UpdatedAt = now.UTC()
		if err := putNode(tx, node); err != nil {
			return err
		}
		if err := putJob(tx, job); err != nil {
			return err
		}
		result = job
		return requireInteractiveSchema(tx)
	})
	return result, err
}

// Only an ordered durable usage receipt may retire the transition envelope.
// A command acknowledgement, timeout, or disconnected node never does so.
func commitInteractiveResize(tx *bbolt.Tx, job *domain.Job, receipt *domain.InteractiveResizeReceipt, now time.Time) error {
	current := job.Interactive
	pending := current.Resize
	if pending == nil || pending.ID != receipt.ID || pending.Revision != receipt.Revision || len(receipt.Reason) > 2048 {
		return scheduler.ErrConflict
	}
	target := current.AppliedResources(job.Task.Resources)
	if receipt.Applied {
		target = pending.Target
		current.ExclusiveCores = pending.ExclusiveCores
	}
	if err := target.Validate(); err != nil {
		return err
	}
	node, err := nodeFromBucket(tx, job.NodeID)
	if err != nil {
		return err
	}
	node.Allocated, err = node.Allocated.Subtract(job.Task.Resources)
	if err != nil {
		return errors.New("interactive resize reservation underflow")
	}
	job.Task.Resources = target.Resources
	job.Task.Resources.EphemeralStorageBytes = 0
	node.Allocated = node.Allocated.Add(job.Task.Resources)
	node.Revision++
	node.UpdatedAt = now.UTC()
	if target.Resources.EphemeralStorageBytes > 0 {
		workspace, found, err := workspaceFromBucket(tx, domain.InteractiveWorkspaceID(current.Identity))
		if err != nil {
			return err
		}
		if !found {
			return scheduler.ErrConflict
		}
		if err := setWorkspaceReservation(tx, &workspace, &node, target.Resources.EphemeralStorageBytes); err != nil {
			return err
		}
	}
	current.Lease = &target
	// Every terminal transition consumes the revision, including a verified
	// rollback. Delayed old commands cannot match a subsequent resize request.
	current.Revision = pending.Revision
	current.Resize = nil
	copy := *receipt
	current.LastResize = &copy
	return putNode(tx, node)
}
