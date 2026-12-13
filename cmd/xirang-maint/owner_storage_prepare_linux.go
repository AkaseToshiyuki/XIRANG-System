package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"syscall"

	"github.com/xirang-grid/xirang/internal/agent"
	"github.com/xirang-grid/xirang/internal/ownerstorage"
)

func prepareOwnerStorage(args []string) error {
	if len(args) < 4 || len(args) > 5 || os.Geteuid() != 0 {
		return errors.New("usage as root: xirang-maint prepare-owner-storage <space-id> <legacy-source> <backing-mount> <generation> [reviewed-plan.json]")
	}
	var plan *ownerstorage.LegacyPlan
	if len(args) == 5 {
		var err error
		plan, err = readOwnerStoragePlan(args[4])
		if err != nil {
			return err
		}
	}
	result, err := agent.PrepareOwnerStorage(args[0], args[1], args[2], args[3], plan)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func readOwnerStoragePlan(path string) (*ownerstorage.LegacyPlan, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Uid != 0 || info.Mode().Perm()&0077 != 0 || info.Size() > 64<<20 {
		return nil, errors.New("reviewed owner storage plan must be a root-owned, owner-only regular file of at most 64 MiB")
	}
	var plan ownerstorage.LegacyPlan
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&plan); err != nil {
		return nil, err
	}
	var trailing any
	if decoder.Decode(&trailing) != io.EOF {
		return nil, errors.New("trailing data in reviewed owner storage plan")
	}
	return &plan, nil
}
