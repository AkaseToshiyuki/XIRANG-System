package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/mountcontrol"
	"github.com/xirang-grid/xirang/internal/networkhealth"
)

func nfsSource(host, path string) string {
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return host + ":" + path
}

// A failed/timed-out switch must not let new work write into the local mount
// placeholder. Read the Agent's own namespace each time, including after a new
// control session or process restart; a previous acknowledgement is insufficient.
func verifySharedMountsForWork() error {
	fstab, err := os.ReadFile("/etc/fstab")
	if err != nil {
		return err
	}
	if err := checkWorkMounts(fstab, readSystemMount); err != nil {
		return err
	}
	return checkWorkMounts(fstab, readAgentMount)
}

func readSystemMount(target string) (hostMount, bool, error) {
	return readNamespaceMount("/proc/1/mountinfo", target)
}

func checkWorkMounts(fstab []byte, read func(string) (hostMount, bool, error)) error {
	for _, line := range strings.Split(string(fstab), "\n") {
		entry, marker, found := strings.Cut(line, "#")
		if !found || !strings.HasPrefix(strings.TrimSpace(marker), "xirang:") {
			continue
		}
		fields := strings.Fields(entry)
		if len(fields) != 6 || !safeMountPath(fields[1]) || fields[2] != "nfs" && fields[2] != "nfs4" {
			return errors.New("managed shared mount configuration is invalid")
		}
		mount, present, err := read(fields[1])
		if err != nil {
			return err
		}
		if !present || mount.source != fields[0] || mount.kind != "nfs" && mount.kind != "nfs4" {
			return errors.New("shared network mount is unavailable; wait for reconciliation")
		}
	}
	return nil
}

// A normal unmount is the busy check. Never use lazy/forced unmounts or replace
// another owner's filesystem. Failed mounts restore the preceding source.
func switchNFSMount(target, previous, desired, options string, read func(string) (hostMount, bool, error), run func(string, ...string) error) error {
	current, present, err := read(target)
	if err != nil {
		return err
	}
	rollbackOptions := current.restoreNFSOptions()
	if present && (current.kind != "nfs" && current.kind != "nfs4" || current.source != previous && current.source != desired) {
		return errors.New("shared path contains an unrelated mount")
	}
	if present && current.source == desired {
		return nil
	}
	if present {
		if err := run("umount", target); err != nil {
			return fmt.Errorf("shared path change deferred: %w", err)
		}
	}
	err = run("mount", "-t", "nfs", "-o", options, desired, target)
	if err == nil {
		current, present, err = read(target)
		if err == nil && (!present || current.source != desired || current.kind != "nfs" && current.kind != "nfs4") {
			err = errors.New("selected NFS source was not observed")
		}
	}
	if err != nil && previous != "" {
		_, present, readErr := read(target)
		if readErr == nil && !present {
			err = errors.Join(err, run("mount", "-t", "nfs", "-o", rollbackOptions, previous, target))
		}
	}
	return err
}

func repathSharedMount(arguments []string) error {
	if len(arguments) != 7 || net.ParseIP(arguments[2]) == nil || net.ParseIP(arguments[5]) == nil ||
		!safeMountPath(arguments[3]) || !safeMountPath(arguments[4]) || !networkhealth.ValidInterface(arguments[6]) {
		return errors.New("invalid shared path selection arguments")
	}
	id, host, sourcePath, target, client, iface := arguments[1], arguments[2], arguments[3], arguments[4], arguments[5], arguments[6]
	if err := probeSharedRoute(context.Background(), host, client, iface); err != nil {
		return err
	}
	desired := nfsSource(host, sourcePath)
	current, present, err := readHostMount(target)
	if err != nil {
		return err
	}
	if arguments[0] == "recover-mount" {
		return restoreMissingNFSMount(id, target, desired, current, present)
	}
	fstab, err := os.ReadFile("/etc/fstab")
	if err != nil {
		return err
	}
	previous, err := recoveryFSTabSource(fstab, id, target, present)
	if err != nil {
		return err
	}
	if present && previous != current.source || previous != "" && !strings.HasSuffix(previous, ":"+sourcePath) {
		return errors.New("shared path ownership or source directory changed")
	}
	if !present {
		if err := updateSystemdSharedPathPolicy(id+"-mount", target, true); err != nil {
			return err
		}
		directory, err := openOrCreateSharedDirectory(target)
		if err != nil {
			return err
		}
		err = requireEmptyMountDirectory(directory)
		directory.Close()
		if err != nil {
			return err
		}
	}
	options := managedNFSOptions(target)
	if err := switchNFSMount(target, previous, desired, options, readHostMount, runMountCommand); err != nil {
		return err
	}
	if err := putFSTab(id, desired, target, options); err != nil {
		if previous != "" {
			err = errors.Join(err, switchNFSMount(target, desired, previous, current.restoreNFSOptions(), readHostMount, runMountCommand))
		}
		return err
	}
	return nil
}

// The busy recovery action can register a mount reauthorized by the controller
// after target removal. It may only add to an empty, protected mountpoint.
func restoreMissingNFSMount(id, target, desired string, current hostMount, present bool) error {
	fstab, err := os.ReadFile("/etc/fstab")
	if err != nil {
		return err
	}
	owned, err := recoveryFSTabSource(fstab, id, target, present)
	if err != nil {
		return err
	}
	if present {
		if owned == desired && current.source == desired && (current.kind == "nfs" || current.kind == "nfs4") {
			return nil
		}
		return mountcontrol.ErrRepathDeferred
	}
	if owned != "" && owned != desired {
		return mountcontrol.ErrRepathDeferred
	}
	if err := checkMountRecoveryDirectory(target); err != nil {
		return err
	}
	directory, err := openSharedDirectory("/", strings.TrimPrefix(target, "/"))
	if err != nil {
		return err
	}
	defer directory.Close()
	if err := requireEmptyMountDirectory(directory); err != nil {
		return err
	}
	options := managedNFSOptions(target)
	if owned == "" {
		if err := updateSystemdSharedPathPolicy(id+"-mount", target, true); err != nil {
			return err
		}
		// Persist the authorization before mounting so an interrupted helper
		// cannot leave an active, unowned mount. A retry uses the same source.
		if err := putFSTab(id, desired, target, options); err != nil {
			return err
		}
	}
	// Catch a systemd or external mount arriving after the directory check.
	if mounted, err := matchingSharedMount(target, desired); err != nil || mounted {
		return err
	}
	return runMountCommand("mount", "-t", "nfs", "-o", options, desired, target)
}

func recoveryFSTabSource(fstab []byte, id, target string, mounted bool) (string, error) {
	source, err := ownedFSTabSource(fstab, id, target)
	if !mounted && errors.Is(err, errMissingManagedFSTab) {
		if !safeSharedPolicyPath(target) {
			return "", errors.New("invalid mount recovery path")
		}
		return "", nil
	}
	return source, err
}

func checkMountRecoveryDirectory(target string) error {
	// An account able to rename the placeholder or create entries between
	// the emptiness check and mount could have its files covered.
	for p := target; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("unsafe mount recovery directory %s", p)
		}
		if p == "/" {
			break
		}
	}
	return nil
}

func requireEmptyMountDirectory(directory *os.File) error {
	_, err := directory.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return fmt.Errorf("refusing to cover files in shared mount directory %s", directory.Name())
	}
	return err
}

func probeSharedRoute(ctx context.Context, host, client, iface string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ipTool, err := fixedMountTool("ip")
	if err != nil {
		return err
	}
	output, err := exec.CommandContext(ctx, ipTool, "-j", "route", "get", host).Output()
	if err != nil {
		return fmt.Errorf("selected shared path unavailable: %w", err)
	}
	if err = networkhealth.CheckRouteJSON(output, iface); err != nil {
		return fmt.Errorf("selected shared path unavailable: %w", err)
	}
	var routes []struct {
		Source string `json:"prefsrc"`
	}
	if json.Unmarshal(output, &routes) != nil || len(routes) != 1 || routes[0].Source != client {
		return errors.New("selected shared path unavailable: NFS source route differs from selected client address")
	}
	// Check that the selected service accepts TCP before withdrawing a mount.
	dialer := net.Dialer{Timeout: 2 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(client)}}
	connection, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, "2049"))
	if err != nil {
		return fmt.Errorf("selected shared path unavailable: %w", err)
	}
	connection.Close()
	return nil
}

// A running workload permits inspection and adding an absent mount. An existing
// endpoint is never replaced. The helper independently checks the host state.
func confirmBusySharedPath(ctx context.Context, op *xirangv1.SharedMountOperation, args []string, run mountExecution) error {
	fstab, err := os.ReadFile("/etc/fstab")
	if err != nil {
		return err
	}
	desired := nfsSource(op.SourceHost, op.SourcePath)
	host, present, err := readSystemMount(op.MountPath)
	if err != nil {
		return err
	}
	owned, err := recoveryFSTabSource(fstab, op.SpaceId, op.MountPath, present)
	if err != nil {
		return err
	}
	if present {
		if err := checkBusyNFSMount(host, owned, desired, op); err != nil {
			return err
		}
	} else {
		if owned != "" && owned != desired {
			return mountcontrol.ErrRepathDeferred
		}
		if err := checkMountRecoveryDirectory(op.MountPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return mountcontrol.ErrRepathDeferred
			}
			return err
		}
		visible, ok, err := readAgentMount(op.MountPath)
		if err != nil {
			return err
		}
		// A systemd sandbox can expose the local placeholder as a bind
		// until the host mount propagates.
		if ok {
			if visible.kind == "nfs" || visible.kind == "nfs4" {
				return mountcontrol.ErrRepathDeferred
			}
			hostDir, err := os.Lstat("/proc/1/root" + op.MountPath)
			if err != nil {
				return err
			}
			agentDir, err := os.Lstat(op.MountPath)
			if err != nil {
				return err
			}
			if !hostDir.IsDir() || !os.SameFile(hostDir, agentDir) {
				return mountcontrol.ErrRepathDeferred
			}
		}
		args[0] = "recover-mount"
		if err := run(ctx, op, args); err != nil {
			return err
		}
		owned = desired // The host helper checked or registered the same source.
		host, present, err = readSystemMount(op.MountPath)
		if err != nil || !present {
			return errors.Join(err, mountcontrol.ErrRepathDeferred)
		}
		if err := checkBusyNFSMount(host, owned, desired, op); err != nil {
			return err
		}
	}
	visible, ok, err := readAgentMount(op.MountPath)
	if err != nil || !ok {
		return errors.Join(err, mountcontrol.ErrRepathDeferred)
	}
	if err := checkBusyNFSMount(visible, owned, desired, op); err != nil {
		return err
	}
	return probeSharedRoute(ctx, op.SourceHost, op.ClientAddress, op.ClientInterface)
}

func checkBusyNFSMount(mount hostMount, owned, desired string, op *xirangv1.SharedMountOperation) error {
	if mount.kind != "nfs" && mount.kind != "nfs4" || mount.source != owned || !strings.HasSuffix(owned, ":"+op.SourcePath) {
		return errors.New("shared path ownership or source directory changed")
	}
	opts := "," + mount.options + ","
	if owned != desired || !strings.Contains(opts, ",addr="+op.SourceHost+",") ||
		!strings.Contains(opts, ",clientaddr="+op.ClientAddress+",") {
		return mountcontrol.ErrRepathDeferred
	}
	return nil
}
