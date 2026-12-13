package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	xirangv1 "github.com/xirang-grid/xirang/gen/xirang/v1"
	"github.com/xirang-grid/xirang/internal/nodepower"
)

type powerRunner func(context.Context, string, ...string) error

func hostPowerAvailable() bool {
	if os.Geteuid() != 0 {
		return false
	}
	if info, err := os.Stat("/run/systemd/system"); err != nil || !info.IsDir() {
		return false
	}
	for _, path := range []string{"/usr/bin/systemd-run", "/usr/bin/systemctl"} {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			return false
		}
	}
	return true
}

func schedulePower(ctx context.Context, directory, nodeID string, message *xirangv1.ControlMessage, run powerRunner) (bool, string) {
	if !nodepower.ValidCommand(nodeID, message, time.Now()) {
		return false, "expired"
	}
	if run == nil {
		return false, "unsupported"
	}
	// O_EXCL protects concurrent deliveries, including two Agent processes. Sync
	// the directory entry before contacting PID 1, even if the host powers down
	// before the normal Agent command ledger is written.
	claim, err := os.OpenFile(filepath.Join(directory, message.MessageId+".claim"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return false, nodepower.UnknownOutcome
	}
	if err != nil {
		return false, "journal_unavailable"
	}
	if err := claim.Sync(); err != nil {
		_ = claim.Close()
		return false, "journal_unavailable"
	}
	if err := claim.Close(); err != nil {
		return false, "journal_unavailable"
	}
	parent, err := os.Open(directory)
	if err != nil {
		return false, "journal_unavailable"
	}
	err = parent.Sync()
	_ = parent.Close()
	if err != nil {
		return false, "journal_unavailable"
	}
	verb := "reboot"
	if message.GetNodePower().Action == xirangv1.NodePowerCommand_ACTION_POWEROFF {
		verb = "poweroff"
	}
	deadline, cancel := context.WithTimeout(ctx, min(5*time.Second, time.Until(message.GetNodePower().ExpiresAt.AsTime())))
	defer cancel()
	if deadline.Err() != nil {
		return false, "expired"
	}
	// Give the authenticated stream time to deliver the scheduling receipt
	// before systemd begins stopping services. No shell or user arguments.
	err = run(deadline, "/usr/bin/systemd-run", "--quiet", "--no-ask-password", "--on-active=5s", "--timer-property=AccuracySec=1s", "--unit=xirang-"+message.MessageId, "/usr/bin/systemctl", "--no-ask-password", "--no-block", verb)
	if err != nil {
		if deadline.Err() != nil {
			return false, nodepower.UnknownOutcome
		}
		return false, "systemd_rejected"
	}
	return true, ""
}

func runPowerCommand(ctx context.Context, path string, args ...string) error {
	return exec.CommandContext(ctx, path, args...).Run()
}
