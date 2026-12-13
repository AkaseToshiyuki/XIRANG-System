package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/xirang-grid/xirang/internal/interactive"
)

func main() {
	var err error
	if strings.TrimPrefix(filepath.Base(os.Args[0]), "-") == "xirang-interactive-login" {
		err = interactive.RunLogin(os.Args[1:])
	} else if len(os.Args) == 3 {
		switch os.Args[1] {
		case "supervise":
			ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
			defer cancel()
			err = interactive.RunSupervisor(ctx, os.Args[2])
		case "workspace-meter":
			ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
			defer cancel()
			err = interactive.RunWorkspaceMeter(ctx, os.Args[2])
		case "device-mounts":
			err = interactive.RunDeviceMounts(os.Args[2])
		case "home-files":
			err = interactive.RunHomeFiles(os.Args[2])
		case "init-home":
			err = interactive.InitializeShellHome(os.Args[2])
		case "payload-init":
			err = interactive.RunPayloadInit(os.Args[2])
		case "payload-shell":
			err = interactive.RunPayloadShell(os.Args[2])
		case "check":
			_, err = interactive.OpenNodeManager(context.Background(), os.Args[2])
		default:
			err = interactive.ErrInvalid
		}
	} else if len(os.Args) == 4 && os.Args[1] == "prepare-workspace" {
		var limit uint64
		limit, err = strconv.ParseUint(os.Args[3], 10, 64)
		if err == nil {
			err = interactive.ProvisionWorkspace(os.Args[2], limit)
		}
	} else {
		err = fmt.Errorf("usage: xirang-interactive <check NODE_ID|supervise ALLOCATION_ID>")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
