package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sync"

	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/interactive"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
	"golang.org/x/sys/unix"
)

// This runs in a separate root service. The ordinary Agent retains its
// read-only /etc mount and never receives account database write access.
func SyncComputeAccounts(ctx context.Context, directory string, storageOnly bool) error {
	state, err := LoadState(directory)
	if err != nil {
		return err
	}
	client, err := authenticatedHTTPClient(directory, state)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	endpoint := state.ServerURL + "/api/v1/compute-accounts"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return decodeAPIError(response)
	}
	var plan domain.ComputeAccountPlan
	reader := &io.LimitedReader{R: response.Body, N: 32 << 20}
	decoder := json.NewDecoder(reader)
	if err := decoder.Decode(&plan); err != nil {
		return err
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF || reader.N == 0 || plan.NodeID != state.NodeID {
		return errors.New("invalid compute account roster")
	}
	var setupErrors []error
	if build := plan.BuildVolume; build != nil {
		err := interactive.EnsureBuildWriterGroup(ctx)
		if err == nil && build.Source {
			err = prepareBuildVolume(ctx, *build, plan.Accounts)
		}
		if err != nil {
			setupErrors = append(setupErrors, fmt.Errorf("prepare Build: %w", err))
		}
	}
	// Only the controller needs storage for the local bbolt archive. Prepare
	// independently so a missing archive never blocks an account repair.
	if info, err := os.Lstat("/var/lib/xirang/xirang.db"); err == nil && info.Mode().IsRegular() {
		for _, volume := range plan.OwnerVolumes {
			if volume.Source {
				if err := PrepareStateArchive(volume.SpaceID, volume.Generation); err != nil {
					setupErrors = append(setupErrors, err)
				}
			}
		}
	}
	for _, volume := range plan.OwnerVolumes {
		if volume.Source {
			if err := provisionCommonDirectory(volume, plan.Accounts, ownerstorage.PublicDirectory); err != nil {
				setupErrors = append(setupErrors, err)
			}
		}
		if !volume.Build {
			continue
		}
		if err := interactive.EnsureBuildWriterGroup(ctx); err != nil {
			setupErrors = append(setupErrors, err)
			continue
		}
		if volume.Source {
			if err := provisionBuildDirectory(volume, plan.Accounts); err != nil {
				setupErrors = append(setupErrors, err)
			}
		}
	}
	sources, sourceErrors := openComputeOwnerSources(plan.OwnerVolumes)
	defer func() {
		for _, source := range sources {
			source.root.Close()
		}
	}()
	setupErrors = append(setupErrors, sourceErrors...)
	if storageOnly {
		failures := setupErrors
		for _, desired := range plan.Accounts {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := provisionSourceVolumes(plan.NodeID, sources, desired); err != nil {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	}
	if err := interactive.PrepareComputeAccounts(plan.NodeID); err != nil {
		return err
	}
	if err := interactive.RecordComputeStorage(plan); err != nil {
		return err
	}
	failures := setupErrors
	if err := interactive.ConfigureBoundSSH(ctx, plan.NodeID); err != nil {
		failures = append(failures, err)
	}
	var links interactive.OwnerVolumeLinker
	for _, desired := range plan.Accounts {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := interactive.ReconcileComputeAccount(ctx, plan.NodeID, desired); err != nil {
			failures = append(failures, fmt.Errorf("reconcile %s: %w", desired.Identity.Username, err))
			continue
		}
		provisionErr := provisionSourceVolumes(plan.NodeID, sources, desired)
		linkErr := links.Link(ctx, desired, plan.OwnerVolumes, plan.BuildVolume)
		if err := errors.Join(provisionErr, linkErr); err != nil {
			failures = append(failures, err)
			continue
		}
		if desired.NeedsBinding && desired.Status == domain.UserStatusActive {
			raw, err := json.Marshal(desired.Identity)
			if err != nil {
				return err
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err != nil {
				return err
			}
			if resp.StatusCode != http.StatusNoContent {
				failures = append(failures, decodeAPIError(resp))
			}
			resp.Body.Close()
		}
	}
	return errors.Join(failures...)
}

type computeOwnerSource struct {
	spaceID string
	root    *os.File
	device  uint64
}

func openComputeOwnerSources(volumes []domain.OwnerVolume) ([]computeOwnerSource, []error) {
	var sources []computeOwnerSource
	var failures []error
	for _, volume := range volumes {
		if !volume.Source {
			continue
		}
		root, err := openSharedOwnerQuotaRoot(volume.SpaceID, volume.LegacySourcePath, volume.Generation)
		if err != nil {
			failures = append(failures, fmt.Errorf("open %s: %w", volume.SpaceID, err))
			continue
		}
		var stat unix.Stat_t
		if err := unix.Fstat(int(root.Fd()), &stat); err != nil {
			root.Close()
			failures = append(failures, fmt.Errorf("stat %s: %w", volume.SpaceID, err))
			continue
		}
		sources = append(sources, computeOwnerSource{volume.SpaceID, root, uint64(stat.Dev)})
	}
	return sources, failures
}

// Linux user quotas cover a filesystem. Combine the splits of shares on
// the same filesystem and keep the splits of independent disks separate.
func computeOwnerQuotaByFilesystem(sources []computeOwnerSource, perVolume int64) (map[uint64]int64, error) {
	limits := make(map[uint64]int64)
	for _, source := range sources {
		if perVolume <= 0 {
			limits[source.device] = perVolume
			continue
		}
		if limits[source.device] > math.MaxInt64-perVolume {
			return nil, errors.New("owner quota exceeds supported size")
		}
		limits[source.device] += perVolume
	}
	return limits, nil
}

func provisionSourceVolumes(nodeID string, sources []computeOwnerSource, account domain.ComputeAccount) error {
	if len(sources) == 0 {
		return nil
	}
	if account.Identity.NodeID != nodeID || !account.Identity.Automatic || account.Identity.Validate() != nil {
		return errors.New("invalid owner-volume account")
	}
	limits, err := computeOwnerQuotaByFilesystem(sources, account.StorageLimitBytes)
	if err != nil {
		return err
	}
	quotas := map[uint64]func() error{}
	var failures []error
	for _, source := range sources {
		applyQuota := quotas[source.device]
		if applyQuota == nil {
			applyQuota = sync.OnceValue(func() error {
				return setOwnerQuota(int(source.root.Fd()), account.Identity.UID, limits[source.device])
			})
			quotas[source.device] = applyQuota
		}
		if err := provisionOwnerDataAt(source.root, account, applyQuota); err != nil {
			failures = append(failures, fmt.Errorf("provision %s/%s: %w", source.spaceID, account.Identity.OwnerID, err))
		}
	}
	return errors.Join(failures...)
}
