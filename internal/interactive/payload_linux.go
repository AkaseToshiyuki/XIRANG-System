package interactive

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// RunPayloadInit is PID 1 in the workload's private PID namespace. It mounts a
// matching /proc and reaps double-forked children. User shells are children of
// this reaper, so exiting a shell does not destroy a namespace with background
// work. Its root-only socket accepts only a terminal FD, never a command/PID.
func RunPayloadInit(allocationID string) error {
	if os.Geteuid() != 0 || os.Getpid() != 1 {
		return errors.New("payload init requires root in a new PID namespace")
	}
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return err
	}
	if err := unix.Mount("proc", "/proc", "proc", unix.MS_NOSUID|unix.MS_NOEXEC|unix.MS_NODEV, ""); err != nil {
		return err
	}
	config, err := allocationDeviceConfig(allocationID)
	if err != nil {
		return err
	}
	manager := &NodeManager{config: config, directory: DefaultStateDirectory}
	spec, err := manager.loadSpec(allocationID)
	if err != nil {
		return err
	}
	account, err := manager.account(spec.Identity)
	if err != nil {
		return err
	}
	membership, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return err
	}
	if !strings.Contains(string(membership), "/"+unitName(allocationID)+"/payload") {
		return errors.New("payload init is outside its allocation cgroup")
	}
	if len(config.GPUUUIDs) > 0 {
		if err := preparePayloadDeviceTree(); err != nil {
			return fmt.Errorf("prepare private GPU device tree: %w", err)
		}
	}
	// The new private /dev starts without accelerators. Resize still reconciles
	// the full old and new sets, including removal of the last GPU.
	if len(spec.GPUs) != 0 {
		if err := syncGPUMounts(config, spec.GPUs); err != nil {
			return err
		}
	}
	if err := restrictPayloadNamespaces(); err != nil {
		return err
	}
	socketPath := filepath.Join(manager.allocationDirectory(allocationID), "payload.sock")
	_ = os.Remove(socketPath)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(socketPath, 0600); err != nil {
		return err
	}
	var mu sync.Mutex
	children := map[int]chan int{}
	fileWorkers := map[int]bool{}
	everStarted := false
	stopping := false
	pendingNotifications := 0
	go func() {
		for {
			connection, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			go func(connection *net.UnixConn) {
				defer connection.Close()
				uid, err := socketPeerUID(connection)
				if err != nil || uid != 0 {
					return
				}
				_ = connection.SetDeadline(time.Now().Add(10 * time.Second))
				data := make([]byte, 1)
				control := make([]byte, unix.CmsgSpace(4))
				n, controlN, flags, _, err := connection.ReadMsgUnix(data, control)
				if err != nil || n != 1 || (data[0] != 1 && data[0] != 2) || flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
					return
				}
				messages, err := unix.ParseSocketControlMessage(control[:controlN])
				if err != nil {
					return
				}
				fds := []int{}
				for _, message := range messages {
					rights, e := unix.ParseUnixRights(&message)
					if e != nil {
						for _, fd := range fds {
							unix.Close(fd)
						}
						return
					}
					fds = append(fds, rights...)
				}
				if len(fds) != 1 {
					for _, fd := range fds {
						unix.Close(fd)
					}
					return
				}
				terminal := os.NewFile(uintptr(fds[0]), "interactive-terminal")
				defer terminal.Close()
				if data[0] == 2 {
					// This descriptor must be the admitted owner's connected Unix stream.
					ty, err := unix.GetsockoptInt(fds[0], unix.SOL_SOCKET, unix.SO_TYPE)
					if err != nil || ty != unix.SOCK_STREAM {
						return
					}
					peer, err := unix.GetsockoptUcred(fds[0], unix.SOL_SOCKET, unix.SO_PEERCRED)
					if err != nil || peer.Uid != spec.Identity.UID {
						return
					}
					mu.Lock()
					defer mu.Unlock()
					if stopping || len(children) == 0 || len(fileWorkers) >= 4 {
						return
					}
					groups, err := computeSupplementaryGroups(manager.directory, spec.Identity)
					if err != nil {
						return
					}
					cmd := exec.Command(DefaultBinaryPath, "home-files", spec.Identity.OwnerID)
					cmd.Dir = account.WorkDirectory
					cmd.Env = []string{"HOME=" + account.WorkDirectory, "PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
					cmd.Stdin, cmd.Stdout, cmd.Stderr = terminal, terminal, os.Stderr
					cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: spec.Identity.UID, Gid: spec.Identity.GID, Groups: groups}}
					if err = cmd.Start(); err != nil {
						return
					}
					fileWorkers[cmd.Process.Pid] = true
					_ = cmd.Process.Release()
					return
				}
				if _, err := unix.IoctlGetTermios(fds[0], unix.TCGETS); err != nil {
					return
				}
				mu.Lock()
				if stopping {
					mu.Unlock()
					return
				}
				// Establish the controlling terminal while still privileged, then
				// let a fixed trusted bootstrap drop identity and exec the shell.
				// Go's Credential path drops UID before TIOCSCTTY, which can fail
				// for a PTY received from the supervisor's session.
				command := exec.Command(DefaultBinaryPath, "payload-shell", spec.AllocationID)
				command.Env = []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
				command.Stdin, command.Stdout, command.Stderr = terminal, terminal, terminal
				command.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
				launchRead, launchWrite, err := os.Pipe()
				if err != nil {
					mu.Unlock()
					_ = json.NewEncoder(connection).Encode(map[string]any{"error": err.Error()})
					return
				}
				command.ExtraFiles = []*os.File{launchWrite}
				if err := command.Start(); err != nil {
					launchRead.Close()
					launchWrite.Close()
					mu.Unlock()
					fmt.Fprintf(os.Stderr, "managed payload shell uid=%d gid=%d: %v\n", spec.Identity.UID, spec.Identity.GID, err)
					_ = json.NewEncoder(connection).Encode(map[string]any{"error": err.Error()})
					return
				}
				launchWrite.Close()
				_ = launchRead.SetReadDeadline(time.Now().Add(5 * time.Second))
				launchError, launchErr := io.ReadAll(io.LimitReader(launchRead, 4096))
				launchRead.Close()
				if launchErr != nil || len(launchError) != 0 {
					_ = command.Process.Kill()
					_ = command.Process.Release()
					mu.Unlock()
					message := fmt.Sprintf("shell bootstrap failed: %s (status read: %v)", launchError, launchErr)
					fmt.Fprintln(os.Stderr, message)
					_ = json.NewEncoder(connection).Encode(map[string]any{"error": message})
					return
				}
				exited := make(chan int, 1)
				children[command.Process.Pid] = exited
				pendingNotifications++
				everStarted = true
				_ = command.Process.Release() // the namespace's single reaper owns wait4
				mu.Unlock()
				defer func() {
					mu.Lock()
					pendingNotifications--
					mu.Unlock()
				}()
				if err := json.NewEncoder(connection).Encode(map[string]any{"started": true}); err != nil {
					return
				}
				_ = connection.SetDeadline(time.Time{})
				exitCode := <-exited
				_ = connection.SetWriteDeadline(time.Now().Add(5 * time.Second))
				_ = json.NewEncoder(connection).Encode(map[string]any{"exitCode": exitCode})
			}(connection)
		}
	}()
	for {
		time.Sleep(50 * time.Millisecond)
		// PID 1 owns an independent expiry guard. Its exit terminates every
		// process in this PID namespace even while the supervisor is down.
		if !spec.ExpiresAt.After(time.Now()) {
			return errors.New("managed payload time limit reached")
		}
		mu.Lock()
		for {
			var status syscall.WaitStatus
			pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
			if err != nil && err != syscall.ECHILD && err != syscall.EINTR {
				mu.Unlock()
				return err
			}
			if pid <= 0 {
				break
			}
			delete(fileWorkers, pid)
			if channel, ok := children[pid]; ok {
				code := status.ExitStatus()
				if status.Signaled() {
					code = 128 + int(status.Signal())
				}
				if err := writeJSONAtomic(filepath.Join(manager.allocationDirectory(allocationID), "shell-exit"), int32(code), 0600); err != nil {
					mu.Unlock()
					return fmt.Errorf("persist shell exit: %w", err)
				}
				channel <- code
				delete(children, pid)
			}
		}
		if everStarted && len(children) == 0 && pendingNotifications == 0 {
			entries, err := os.ReadDir("/proc")
			if err != nil {
				mu.Unlock()
				return err
			}
			others := false
			for _, entry := range entries {
				pid, err := strconv.Atoi(entry.Name())
				if err == nil && pid != 1 && !fileWorkers[pid] {
					others = true
					break
				}
			}
			if !others {
				stopping = true
				mu.Unlock()
				return nil
			}
		}
		mu.Unlock()
	}
}

func startPayloadInit(spec Spec, group *workloadCgroup) (*exec.Cmd, error) {
	fd, err := unix.Open(group.path, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	command := exec.Command(DefaultBinaryPath, "payload-init", spec.AllocationID)
	command.Env = []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
	command.Stdout, command.Stderr = os.Stderr, os.Stderr
	command.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWPID | unix.CLONE_NEWNS | unix.CLONE_NEWIPC, UseCgroupFD: true, CgroupFD: fd}
	// A concurrent meter failure can freeze the cgroup between the readiness
	// check and clone3. exec.Cmd.Start then waits for the frozen child's exec
	// handshake. Bound that wait and kill this initially empty payload group;
	// never thaw a workload to make an unaccounted launch succeed.
	if err := boundedPayloadStart(func() error {
		defer unix.Close(fd)
		return command.Start()
	}, group.Kill, func() {
		if command.Process != nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	}, 5*time.Second); err != nil {
		return nil, fmt.Errorf("start isolated payload init: %w", err)
	}
	return command, nil
}

func boundedPayloadStart(start func() error, abort func() error, reap func(), timeout time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- start() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		err := abort()
		go func() {
			// A late successful fork must also be killed and reaped. Accessing
			// its Process is safe only after Start has finished.
			if <-done == nil {
				reap()
			}
		}()
		return errors.Join(errors.New("payload process start timed out"), err)
	}
}
