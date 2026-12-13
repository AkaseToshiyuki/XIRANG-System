package main

import (
	"errors"
	"strings"
	"syscall"
)

const fileSSHAgent = "/usr/local/bin/xirang-agent"

// The controller encodes relative paths as URL-safe base64 and sends a
// space-separated command. Never interpret the requested command in a shell.
func fileSSHArgs(command string) ([]string, error) {
	denied := errors.New("this key only accepts shared file and capacity requests")
	fields := strings.Split(command, " ")
	if len(fields) < 7 || fields[0] != "sudo" || fields[1] != "-n" || fields[2] != fileSSHAgent || fields[3] != "mount-helper" {
		return nil, denied
	}
	switch fields[4] {
	case "stats", "file-list", "file-read", "file-write", "file-mkdir", "file-rename", "file-delete":
	default:
		return nil, denied
	}
	for _, field := range fields[5:] {
		if field == "" || strings.IndexFunc(field, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-/", r))
		}) >= 0 {
			return nil, denied
		}
	}
	return fields, nil
}

func serveFileSSH(command string) error {
	args, err := fileSSHArgs(command)
	if err != nil {
		return err
	}
	// The root helper independently verifies the export and all arguments.
	return syscall.Exec("/usr/bin/sudo", args, []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C"})
}
