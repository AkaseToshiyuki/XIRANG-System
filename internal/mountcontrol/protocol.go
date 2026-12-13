package mountcontrol

import (
	"errors"
	"net"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/domain"
	"github.com/xirang-grid/xirang/internal/networkhealth"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
)

const Capability = "shared-mount-control-v1"
const QuotaCapability = "shared-project-quota-v1"
const ScopedQuotaCapability = "shared-scoped-project-quota-v1"
const OwnerExportCapability = "shared-owner-export-clients-v1"
const BuildExportCapability = "shared-build-export-clients-v1"
const PathCapability = "shared-path-selection-v1"
const Timeout = 30 * time.Second

var ErrRepathDeferred = errors.New("shared path change deferred until tasks, builds and terminals are idle")

// Arguments is the complete remote mutation allowlist. File I/O and local
// systemd policy administration are deliberately not operations in this protocol.
func Arguments(operation *xirangv1.SharedMountOperation, now time.Time) ([]string, error) {
	if operation == nil || !safeToken(operation.OperationId, 96) || !safeToken(operation.SpaceId, 96) ||
		operation.ExpiresAt == nil || operation.ExpiresAt.CheckValid() != nil ||
		!operation.ExpiresAt.AsTime().After(now) || operation.ExpiresAt.AsTime().After(now.Add(Timeout)) {
		return nil, errors.New("invalid or expired shared mount operation")
	}
	args := []string{"", operation.SpaceId}
	if operation.Action != xirangv1.SharedMountOperation_ACTION_REPATH && (operation.ClientAddress != "" || operation.ClientInterface != "") {
		return nil, errors.New("client route is only valid for a path selection operation")
	}
	if operation.Action != xirangv1.SharedMountOperation_ACTION_QUOTA_SET && operation.QuotaBytes != 0 {
		return nil, errors.New("capacity limit is only valid for a quota operation")
	}
	if operation.Action != xirangv1.SharedMountOperation_ACTION_OWNER_EXPORT_CLIENTS && operation.Action != xirangv1.SharedMountOperation_ACTION_BUILD_EXPORT_CLIENTS {
		if len(operation.AuthorizedClientAddresses)+len(operation.RetainedClientAddresses) != 0 ||
			operation.OwnerGeneration != "" && operation.Action != xirangv1.SharedMountOperation_ACTION_QUOTA_SET {
			return nil, errors.New("invalid owner export fields")
		}
	}
	switch operation.Action {
	case xirangv1.SharedMountOperation_ACTION_OWNER_EXPORT_CLIENTS, xirangv1.SharedMountOperation_ACTION_BUILD_EXPORT_CLIENTS:
		if operation.SourceHost != "" || operation.MountPath != "" || len(operation.AuthorizedClientAddresses)+len(operation.RetainedClientAddresses) > 16384 {
			return nil, errors.New("invalid owner export request")
		}
		if operation.Action == xirangv1.SharedMountOperation_ACTION_BUILD_EXPORT_CLIENTS {
			if operation.SpaceId != domain.BuildSpaceID || !safePath(operation.SourcePath) || filepath.Base(operation.SourcePath) != "Build" || operation.OwnerGeneration != "" {
				return nil, errors.New("invalid Build export request")
			}
			args[0] = "build-export-clients"
			args = append(args, operation.SourcePath)
		} else {
			if !ownerstorage.ValidGeneration(operation.OwnerGeneration) || operation.SourcePath != "" || operation.SpaceId == domain.BuildSpaceID {
				return nil, errors.New("invalid owner export identity")
			}
			args[0] = "owner-export-clients"
			args = append(args, operation.OwnerGeneration)
		}
		for i, values := range [][]string{operation.AuthorizedClientAddresses, operation.RetainedClientAddresses} {
			for _, value := range values {
				ip, err := netip.ParseAddr(value)
				if err != nil || ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsLoopback() || ip.Unmap().String() != value {
					return nil, errors.New("invalid owner export client address")
				}
				if i == 1 {
					value = "keep=" + value
				}
				args = append(args, value)
			}
		}
	case xirangv1.SharedMountOperation_ACTION_REPATH:
		if net.ParseIP(operation.SourceHost) == nil || net.ParseIP(operation.ClientAddress) == nil || !networkhealth.ValidInterface(operation.ClientInterface) || !safePath(operation.SourcePath) || !safePath(operation.MountPath) {
			return nil, errors.New("invalid shared path selection")
		}
		args[0] = "repath"
		args = append(args, operation.SourceHost, operation.SourcePath, operation.MountPath, operation.ClientAddress, operation.ClientInterface)
	case xirangv1.SharedMountOperation_ACTION_QUOTA_SET:
		if !safePath(operation.SourcePath) || operation.SpaceId == domain.BuildSpaceID && filepath.Base(operation.SourcePath) != "Build" ||
			operation.SourceHost != "" || operation.MountPath != "" || operation.QuotaBytes > 1<<60 || operation.QuotaBytes%1024 != 0 {
			return nil, errors.New("invalid shared capacity limit")
		}
		args[0] = "quota-set"
		args = append(args, operation.SourcePath, strconv.FormatUint(operation.QuotaBytes, 10))
		if operation.OwnerGeneration != "" {
			if operation.SpaceId == domain.BuildSpaceID || !ownerstorage.ValidGeneration(operation.OwnerGeneration) {
				return nil, errors.New("invalid owner volume for quota operation")
			}
			args = append(args, "owner-local", operation.OwnerGeneration)
		}
	case xirangv1.SharedMountOperation_ACTION_PREPARE, xirangv1.SharedMountOperation_ACTION_EXPORT, xirangv1.SharedMountOperation_ACTION_UNEXPORT:
		if operation.SpaceId == domain.BuildSpaceID || !safePath(operation.SourcePath) || operation.SourceHost != "" || operation.MountPath != "" {
			return nil, errors.New("invalid shared source path")
		}
		args[0] = map[xirangv1.SharedMountOperation_Action]string{xirangv1.SharedMountOperation_ACTION_PREPARE: "prepare", xirangv1.SharedMountOperation_ACTION_EXPORT: "export", xirangv1.SharedMountOperation_ACTION_UNEXPORT: "unexport"}[operation.Action]
		args = append(args, operation.SourcePath)
	case xirangv1.SharedMountOperation_ACTION_MOUNT:
		if !safeHost(operation.SourceHost) || !safePath(operation.SourcePath) || !safePath(operation.MountPath) {
			return nil, errors.New("invalid shared mount paths or host")
		}
		args[0] = "mount"
		args = append(args, operation.SourceHost, operation.SourcePath, operation.MountPath)
	case xirangv1.SharedMountOperation_ACTION_UNMOUNT:
		if !safePath(operation.MountPath) || operation.SourceHost != "" || operation.SourcePath != "" {
			return nil, errors.New("invalid shared unmount path")
		}
		args[0] = "unmount"
		args = append(args, operation.MountPath)
	default:
		return nil, errors.New("unsupported shared mount action")
	}
	return args, nil
}

func QuotaOperationCapability(operation *xirangv1.SharedMountOperation) string {
	if operation.GetSpaceId() == domain.BuildSpaceID || operation.GetOwnerGeneration() != "" {
		return ScopedQuotaCapability
	}
	return QuotaCapability
}

func safeToken(value string, limit int) bool {
	if value == "" || len(value) > limit {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func safePath(value string) bool {
	if !filepath.IsAbs(value) || filepath.Clean(value) != value || value == "/" || len(value) > 512 {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("/._-", c)) {
			return false
		}
	}
	return true
}

func safeHost(value string) bool {
	if value == "" || len(value) > 253 || strings.HasPrefix(value, "-") {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return false
		}
	}
	return true
}
