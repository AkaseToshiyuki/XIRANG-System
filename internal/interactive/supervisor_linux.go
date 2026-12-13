package interactive

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"
	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

type attachedClient struct {
	connection *net.UnixConn
	output     chan frame
}

var errPayloadSuspended = errors.New("interactive workload is suspended; retry after accounting recovers")

type supervisor struct {
	resourceBoundary    time.Time
	resizeFreezePending bool
	spec                Spec
	directory           string
	group               *workloadCgroup
	journal             *Journal
	mu                  sync.Mutex
	inputMu             sync.Mutex
	clients             map[*attachedClient]bool
	terminal            *os.File
	retired             []*os.File
	terminalExited      bool
	terminalGeneration  uint64
	lastOutput          []byte
	started             bool
	stopping            bool
	exitCode            int32
	reason              string
	closed              bool
}

func RunSupervisor(ctx context.Context, allocationID string) error {
	if os.Geteuid() != 0 {
		return errors.New("interactive supervisor requires root")
	}
	if err := rootOwned(DefaultConfigPath, false); err != nil {
		return err
	}
	config, err := allocationDeviceConfig(allocationID)
	if err != nil {
		return err
	}
	if len(config.GPUUUIDs) > 0 {
		if err := requireGPUControlCapabilities(); err != nil {
			return err
		}
	}
	manager := &NodeManager{config: config, directory: DefaultStateDirectory}
	spec, err := manager.loadSpec(allocationID)
	if err != nil {
		return err
	}
	account, settling, err := manager.supervisorAccount(spec)
	if err != nil {
		return err
	}
	directory := manager.allocationDirectory(allocationID)
	unlock, err := lockSupervisor(directory)
	if err != nil {
		return err
	}
	if unlock == nil {
		return errors.New("an interactive supervisor already owns the allocation")
	}
	defer unlock()
	journal, err := openJournal(filepath.Join(directory, "wal"))
	if err != nil {
		return err
	}
	last, found, err := journal.Last()
	if err != nil {
		return err
	}
	if found && last.Final {
		return nil
	}
	group, err := prepareCgroup(ctx, spec, directory)
	if err != nil {
		return err
	}
	if err := group.applyCPUSet(spec, config.ExclusiveCPUs); err != nil {
		// Before the first receipt there is no authorized launcher. Release
		// an unsatisfiable lease only after reading the frozen payload itself.
		if !found {
			sample, sampleErr := group.Sample()
			if sampleErr == nil && !sample.Populated {
				return recordUnstartedFinal(journal, spec, "CPU placement unavailable: "+err.Error(), 126)
			}
		}
		return err
	}
	if len(config.GPUUUIDs) > 0 {
		if err := group.authorizeDevices(spec.GPUs); err != nil {
			return err
		}
	}
	if spec.Resources.EphemeralStorageBytes > 0 && !settling {
		if err := applyWorkspaceQuota(account, uint64(spec.Resources.EphemeralStorageBytes)); err != nil {
			return err
		}
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return err
	}
	bootID := strings.TrimSpace(string(boot))
	epoch, err := randomID(16)
	if err != nil {
		return err
	}
	sample, err := group.Sample()
	if err != nil {
		return err
	}
	worker := &supervisor{spec: spec, directory: directory, group: group, journal: journal, clients: map[*attachedClient]bool{}}
	defer worker.close()
	if err := readJSON(filepath.Join(directory, "started"), &worker.started); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if sample.Populated && !worker.started {
		return errors.New("payload processes exist without a durable launch receipt")
	}
	worker.exitCode = last.ExitCode
	if err := worker.enforceStop(time.Now()); err != nil {
		return err
	}
	if found && !settling {
		last, err = worker.applyPendingResize(ctx, manager, last)
		if err != nil {
			return err
		}
		spec = worker.spec
		sample, err = group.Sample()
		if err != nil {
			return err
		}
	}
	worker.resourceBoundary = time.Time{}
	now := time.Now()
	initial := domain.InteractiveUsageRecord{JobID: spec.JobID, AllocationID: spec.AllocationID, NodeID: spec.Identity.NodeID, Revision: spec.Revision,
		BootID: bootID, Epoch: epoch, Sequence: last.Sequence + 1, IntervalStart: now.UTC(), IntervalEnd: now.UTC(), Phase: "prepared", KernelCPUUsageMicros: sample.CPUUsageMicros}
	if worker.started {
		initial.Phase = "running"
	}
	if worker.stopping {
		initial.Phase = "stopping"
	}
	if found {
		initial.Gap = true
		initial.IntervalStart = last.IntervalEnd
		if initial.IntervalEnd.Before(initial.IntervalStart) {
			return errors.New("node clock regressed during interactive recovery; reservation remains held")
		}
		initial.Counters.GPUDeviceSeconds, err = initial.Counters.GPUDeviceSeconds.Integrate(uint64(len(spec.GPUs)), initial.IntervalEnd.Sub(initial.IntervalStart))
		if err != nil {
			return err
		}
		if last.BootID == bootID && sample.CPUUsageMicros >= last.KernelCPUUsageMicros {
			initial.Counters.CPUUsageMicros = sample.CPUUsageMicros - last.KernelCPUUsageMicros
		}
		if worker.started && !sample.Populated && !worker.stopping {
			worker.exitCode = 1
			worker.reason = "workload ended before its final receipt; recovered with an accounting gap"
		}
	}
	if err := journal.Append(initial); err != nil {
		_ = group.Freeze(true)
		return err
	}
	last = initial
	if !settling {
		last, err = worker.applyPendingResize(ctx, manager, last)
		if err != nil {
			return err
		}
	}
	spec = worker.spec
	if err := worker.unfreezeIfAccounted(); err != nil {
		return err
	}
	socketPath := filepath.Join(directory, "attach.sock")
	_ = os.Remove(socketPath)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(socketPath, 0666); err != nil {
		return err
	}
	go worker.accept(listener)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastTime, lastMemory := now, sample.MemoryBytes
	if !worker.resourceBoundary.IsZero() {
		lastTime = worker.resourceBoundary
		worker.resourceBoundary = time.Time{}
	}
	gap := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			now = time.Now()
		}
		worker.mu.Lock()
		if err := worker.enforceStop(now); err != nil {
			worker.mu.Unlock()
			return err
		}
		if !worker.stopping {
			if err := group.verifyCPUSet(worker.spec.CPUs); err != nil {
				_ = group.Freeze(true)
				worker.mu.Unlock()
				return err
			}
		}
		current, err := group.Sample()
		if err != nil {
			freezeErr := group.Freeze(true)
			gap = true
			worker.mu.Unlock()
			if freezeErr != nil {
				return errors.Join(err, freezeErr)
			}
			continue
		}
		final := !current.Populated && (worker.started || worker.stopping)
		if final {
			if err := worker.resolveFinalExit(current); err != nil {
				worker.mu.Unlock()
				return err
			}
		}
		phase := "prepared"
		if worker.started {
			phase = "running"
		}
		if worker.stopping {
			phase = "stopping"
		}
		if final {
			phase = "final"
		}
		counters := last.Counters
		if current.CPUUsageMicros < last.KernelCPUUsageMicros {
			worker.mu.Unlock()
			return errors.New("interactive kernel CPU counter regressed")
		}
		cpuDelta := current.CPUUsageMicros - last.KernelCPUUsageMicros
		if ^uint64(0)-counters.CPUUsageMicros < cpuDelta {
			worker.mu.Unlock()
			return errors.New("interactive CPU usage overflow")
		}
		counters.CPUUsageMicros += cpuDelta
		elapsed := now.Sub(lastTime)
		if elapsed < 0 || ^uint64(0)-counters.WallTimeNanos < uint64(elapsed) {
			worker.mu.Unlock()
			return errors.New("interactive monotonic duration invalid")
		}
		counters.WallTimeNanos += uint64(elapsed)
		if elapsed > 3*time.Second {
			// Scheduling pauses and a stopped supervisor cannot be treated as
			// an uninterrupted one-second memory sample.
			gap = true
		}
		counters.GPUDeviceSeconds, err = counters.GPUDeviceSeconds.Integrate(uint64(len(spec.GPUs)), elapsed)
		if err != nil {
			worker.mu.Unlock()
			return err
		}
		if !gap {
			counters.MemoryByteSeconds, err = counters.MemoryByteSeconds.Integrate(lastMemory, elapsed)
		}
		if err != nil {
			worker.mu.Unlock()
			return err
		}
		record := domain.InteractiveUsageRecord{JobID: spec.JobID, AllocationID: spec.AllocationID, NodeID: spec.Identity.NodeID, Revision: spec.Revision,
			BootID: bootID, Epoch: epoch, Sequence: last.Sequence + 1, IntervalStart: last.IntervalEnd, IntervalEnd: now.UTC(), Counters: counters,
			KernelCPUUsageMicros: current.CPUUsageMicros, Gap: gap, Final: final, EmptyVerified: final, ExitCode: worker.exitCode, Reason: worker.reason, Phase: phase}
		if err := journal.Append(record); err != nil {
			freezeErr := group.Freeze(true)
			gap = true
			worker.mu.Unlock()
			if freezeErr != nil {
				return errors.Join(err, freezeErr)
			}
			continue
		}
		last, lastTime, lastMemory = record, now, current.MemoryBytes
		if !final && !worker.stopping {
			last, err = worker.applyPendingResize(ctx, manager, last)
			if err != nil {
				worker.mu.Unlock()
				return err
			}
			spec = worker.spec
			if !worker.resourceBoundary.IsZero() {
				lastTime = worker.resourceBoundary
				worker.resourceBoundary = time.Time{}
				updated, e := group.Sample()
				if e != nil {
					worker.mu.Unlock()
					return e
				}
				lastMemory = updated.MemoryBytes
			}
		}
		gap = false
		if final {
			worker.closed = true
			worker.mu.Unlock()
			return nil
		}
		if err := worker.unfreezeIfAccounted(); err != nil {
			worker.mu.Unlock()
			return err
		}
		worker.mu.Unlock()
	}
}

func allocationStopRequested(directory string) (bool, error) {
	var stop bool
	err := readJSON(filepath.Join(directory, "stop"), &stop)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return stop, err
}

func (worker *supervisor) enforceStop(now time.Time) error {
	stop, err := allocationStopRequested(worker.directory)
	if err != nil {
		return err
	}
	expired := !worker.spec.ExpiresAt.After(now)
	if stop || expired {
		worker.stopping = true
		if worker.reason == "" {
			worker.reason = "interactive allocation ended"
			if expired {
				worker.reason = "interactive allocation time limit reached"
				worker.exitCode = 124
			}
		}
	}
	if worker.stopping {
		return worker.group.Kill()
	}
	return nil
}

func (worker *supervisor) resolveFinalExit(sample cgroupSample) error {
	if sample.OOMKills > 0 {
		worker.exitCode = 137
		worker.reason = "interactive memory limit exceeded"
		return nil
	}
	if worker.stopping || worker.reason != "" {
		return nil
	}
	var exitCode int32
	if err := readJSON(filepath.Join(worker.directory, "shell-exit"), &exitCode); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read final shell exit: %w", err)
		}
		worker.exitCode = 1
		worker.reason = "workload ended without a durable shell exit receipt"
		return nil
	}
	worker.exitCode = exitCode
	return nil
}

func (worker *supervisor) close() {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	worker.closed = true
	for client := range worker.clients {
		_ = client.connection.Close()
	}
	if worker.terminal != nil {
		_ = worker.terminal.Close()
	}
	for _, terminal := range worker.retired {
		_ = terminal.Close()
	}
}

func (worker *supervisor) accept(listener *net.UnixListener) {
	slots := make(chan struct{}, 16)
	for {
		connection, err := listener.AcceptUnix()
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
			go func() {
				defer func() { <-slots }()
				worker.attach(connection)
			}()
		default:
			_ = connection.Close()
		}
	}
}

func (worker *supervisor) attach(connection *net.UnixConn) {
	defer connection.Close()
	_ = connection.SetDeadline(time.Now().Add(10 * time.Second))
	uid, err := socketPeerUID(connection)
	if err != nil {
		return
	}
	request, err := readFrame(connection)
	if err != nil || (request.Type != "attach" && request.Type != "files") || request.Columns < 20 || request.Columns > 500 || request.Rows < 5 || request.Rows > 300 || len(request.Token) != 64 {
		return
	}
	digest := sha256.Sum256([]byte(request.Token))
	request.Token = ""
	name := hex.EncodeToString(digest[:])
	worker.mu.Lock()
	if uid != worker.spec.Identity.UID || worker.closed || worker.stopping || !worker.spec.ExpiresAt.After(time.Now()) || (request.Type == "attach" && len(worker.clients) >= 4) {
		worker.mu.Unlock()
		return
	}
	if err := worker.consumeGrant(name, uid); err != nil {
		worker.mu.Unlock()
		return
	}
	if err := worker.awaitPayloadThawLocked(time.Now().Add(5 * time.Second)); err != nil {
		worker.mu.Unlock()
		_ = writeFrame(connection, frame{Type: "error", Message: err.Error()})
		return
	}
	if request.Type == "files" {
		active := worker.terminal != nil && !worker.terminalExited && worker.started
		worker.mu.Unlock()
		if active {
			// Transfer this authenticated socket into the existing workload.
			// No filesystem operation runs in the login process or supervisor.
			conduit, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: filepath.Join(worker.directory, "payload.sock"), Net: "unix"})
			if err != nil {
				return
			}
			defer conduit.Close()
			fd, err := connection.File()
			if err != nil {
				return
			}
			defer fd.Close()
			_, _, _ = conduit.WriteMsgUnix([]byte{2}, unix.UnixRights(int(fd.Fd())), nil)
		}
		return
	}
	if len(worker.clients) >= 4 {
		worker.mu.Unlock()
		return
	}
	_ = connection.SetDeadline(time.Now().Add(15 * time.Second))
	if worker.terminal == nil || worker.terminalExited {
		wasStarted := worker.started
		if err := worker.openTerminal(request.Columns, request.Rows); err != nil {
			fmt.Fprintf(os.Stderr, "managed terminal launch: %v\n", err)
			// Failure to open a new terminal must not terminate background work
			// belonging to an already-started allocation.
			if !wasStarted {
				worker.reason = "interactive shell launch failed"
				worker.exitCode = 126
				worker.stopping = true
			}
			worker.mu.Unlock()
			_ = writeFrame(connection, frame{Type: "error", Message: "shell_start_failed"})
			return
		}
	}
	client := &attachedClient{connection: connection, output: make(chan frame, 32)}
	worker.clients[client] = true
	if len(worker.lastOutput) > 0 {
		client.output <- frame{Type: "output", Data: append([]byte(nil), worker.lastOutput...)}
	}
	worker.mu.Unlock()
	done := make(chan struct{})
	defer close(done)
	defer func() { worker.mu.Lock(); delete(worker.clients, client); worker.mu.Unlock() }()
	_ = connection.SetDeadline(time.Time{})
	go func() {
		for {
			select {
			case message := <-client.output:
				_ = connection.SetWriteDeadline(time.Now().Add(10 * time.Second))
				if err := writeFrame(connection, message); err != nil {
					_ = connection.Close()
					return
				}
			case <-done:
				return
			}
		}
	}()
	for {
		message, err := readFrame(connection)
		if err != nil {
			return
		}
		worker.mu.Lock()
		terminal := worker.terminal
		if terminal == nil || worker.terminalExited || worker.closed {
			worker.mu.Unlock()
			return
		}
		if message.Type == "resize" {
			if message.Columns < 20 || message.Columns > 500 || message.Rows < 5 || message.Rows > 300 {
				worker.mu.Unlock()
				return
			}
			err = pty.Setsize(terminal, &pty.Winsize{Cols: uint16(message.Columns), Rows: uint16(message.Rows)})
			worker.mu.Unlock()
			if err != nil {
				return
			}
			continue
		}
		worker.mu.Unlock()
		if message.Type != "input" || len(message.Data) > 32<<10 {
			return
		}
		worker.inputMu.Lock()
		err = writePTY(terminal, message.Data)
		worker.inputMu.Unlock()
		if err != nil {
			return
		}
	}
}

// The caller holds mu on entry and return. Never wait for a frozen payload
// with mu held: the sampling loop needs that same lock to record recovery and
// thaw it. Attaching observes the freezer; only the durable accounting path
// is allowed to thaw, including during a pending resource change.
func (worker *supervisor) awaitPayloadThawLocked(deadline time.Time) error {
	for {
		if worker.closed || worker.stopping || !worker.spec.ExpiresAt.After(time.Now()) {
			return ErrUnavailable
		}
		if stopped, err := allocationStopRequested(worker.directory); err != nil {
			return err
		} else if stopped {
			return ErrUnavailable
		}
		frozen, err := worker.group.Frozen()
		if err != nil {
			return err
		}
		if !frozen {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errPayloadSuspended
		}
		worker.mu.Unlock()
		time.Sleep(25 * time.Millisecond)
		worker.mu.Lock()
	}
}

func (worker *supervisor) consumeGrant(name string, uid uint32) error {
	directory := filepath.Join(worker.directory, "grants")
	journal := &Journal{directory: directory}
	return journal.locked(func() error {
		path := filepath.Join(directory, name)
		var grant Grant
		if err := readJSON(path, &grant); err != nil {
			return err
		}
		if grant.JobID != worker.spec.JobID || grant.AllocationID != worker.spec.AllocationID || grant.UID != uid || grant.Revision != worker.spec.Revision ||
			!grant.ExpiresAt.After(time.Now()) || subtle.ConstantTimeCompare([]byte(grant.TokenSHA256), []byte(name)) != 1 {
			return ErrInvalid
		}
		if err := os.Rename(path, path+".used"); err != nil {
			return err
		}
		return syncDirectory(directory)
	})
}

func (worker *supervisor) openTerminal(columns, rows uint32) error {
	if len(worker.retired) >= 64 {
		return errors.New("too many background terminals still hold their PTY")
	}
	if worker.terminal != nil {
		worker.retired = append(worker.retired, worker.terminal)
		worker.terminal = nil
	}
	sample, err := worker.group.Sample()
	if err != nil {
		return err
	}
	if !sample.Populated {
		if worker.started {
			return errors.New("interactive workload has already finished")
		}
		if err := writeJSONAtomic(filepath.Join(worker.directory, "started"), true, 0600); err != nil {
			return err
		}
		worker.started = true
		command, err := startPayloadInit(worker.spec, worker.group)
		if err != nil {
			return err
		}
		start, err := processStartTime(command.Process.Pid)
		if err != nil {
			_ = worker.group.Kill()
			return err
		}
		if err := writeJSONAtomic(filepath.Join(worker.directory, "payload-process"), payloadProcess{PID: command.Process.Pid, StartTime: start}, 0600); err != nil {
			_ = worker.group.Kill()
			return err
		}
		go func() { _ = command.Wait() }()
	}
	var connection *net.UnixConn
	deadline := time.Now().Add(5 * time.Second)
	for {
		connection, err = net.DialUnix("unix", nil, &net.UnixAddr{Name: filepath.Join(worker.directory, "payload.sock"), Net: "unix"})
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = connection.SetDeadline(time.Now().Add(5 * time.Second))
	master, slave, err := openManagedPTY(worker.spec.Identity.UID, worker.spec.Identity.GID)
	if err != nil {
		connection.Close()
		return err
	}
	defer slave.Close()
	if err := unix.SetNonblock(int(master.Fd()), true); err != nil {
		master.Close()
		connection.Close()
		return err
	}
	if err := pty.Setsize(master, &pty.Winsize{Cols: uint16(columns), Rows: uint16(rows)}); err != nil {
		master.Close()
		connection.Close()
		return err
	}
	if _, _, err := connection.WriteMsgUnix([]byte{1}, unix.UnixRights(int(slave.Fd())), nil); err != nil {
		master.Close()
		connection.Close()
		return err
	}
	decoder := json.NewDecoder(io.LimitReader(connection, 4096))
	var response struct {
		Started  bool   `json:"started"`
		Error    string `json:"error"`
		ExitCode int32  `json:"exitCode"`
	}
	if err := decoder.Decode(&response); err != nil || !response.Started {
		master.Close()
		connection.Close()
		return fmt.Errorf("isolated shell failed to start: %v (%s)", err, response.Error)
	}
	_ = connection.SetDeadline(time.Time{})
	worker.terminal, worker.terminalExited = master, false
	worker.terminalGeneration++
	generation := worker.terminalGeneration
	worker.lastOutput = nil
	go worker.readOutput(master)
	go func() {
		defer connection.Close()
		err := decoder.Decode(&response)
		worker.mu.Lock()
		defer worker.mu.Unlock()
		if worker.terminalGeneration == generation {
			worker.terminalExited = true
			if err == nil {
				worker.exitCode = response.ExitCode
			}
		}
	}()
	return nil
}

func openManagedPTY(uid, gid uint32) (*os.File, *os.File, error) {
	// Neither side may become the supervisor's controlling terminal. The
	// payload bootstrap explicitly claims the slave before dropping identity.
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	master := os.NewFile(uintptr(fd), "interactive-pty")
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		master.Close()
		return nil, nil, err
	}
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	slave, err := os.OpenFile("/dev/pts/"+strconv.Itoa(number), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	if err := slave.Chown(int(uid), int(gid)); err != nil {
		master.Close()
		slave.Close()
		return nil, nil, err
	}
	if err := slave.Chmod(0600); err != nil {
		master.Close()
		slave.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

func ptyOperation(terminal *os.File, buffer []byte, write bool) (int, error) {
	raw, err := terminal.SyscallConn()
	if err != nil {
		return 0, err
	}
	n := 0
	var operationErr error
	err = raw.Control(func(fd uintptr) {
		if write {
			n, operationErr = unix.Write(int(fd), buffer)
		} else {
			n, operationErr = unix.Read(int(fd), buffer)
		}
	})
	if err != nil {
		return 0, err
	}
	return n, operationErr
}

func writePTY(terminal *os.File, data []byte) error {
	deadline := time.Now().Add(5 * time.Second)
	for len(data) > 0 {
		n, err := ptyOperation(terminal, data, true)
		if n > 0 {
			data = data[n:]
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
			if time.Now().After(deadline) {
				return errors.New("terminal input timed out")
			}
			time.Sleep(5 * time.Millisecond)
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (worker *supervisor) readOutput(terminal *os.File) {
	defer func() {
		worker.mu.Lock()
		defer worker.mu.Unlock()
		// EOF/EIO proves there is no remaining slave FD. It is then safe to
		// retire this master without delivering HUP to background processes.
		_ = terminal.Close()
		if worker.terminal == terminal {
			worker.terminal = nil
			worker.terminalExited = true
		}
		for i, retired := range worker.retired {
			if retired == terminal {
				worker.retired = append(worker.retired[:i], worker.retired[i+1:]...)
				break
			}
		}
	}()
	buffer := make([]byte, 16<<10)
	for {
		n, err := ptyOperation(terminal, buffer, false)
		if n > 0 {
			data := append([]byte(nil), buffer[:n]...)
			worker.mu.Lock()
			if worker.closed {
				worker.mu.Unlock()
				return
			}
			worker.lastOutput = append(worker.lastOutput, data...)
			if len(worker.lastOutput) > 32<<10 {
				worker.lastOutput = append([]byte(nil), worker.lastOutput[len(worker.lastOutput)-(32<<10):]...)
			}
			for client := range worker.clients {
				select {
				case client.output <- frame{Type: "output", Data: data}:
				default:
					_ = client.connection.Close()
					delete(worker.clients, client)
				}
			}
			worker.mu.Unlock()
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if err != nil || n == 0 {
			return
		}
	}
}

func (worker *supervisor) unfreezeIfAccounted() error {
	if worker.resizeFreezePending || worker.stopping {
		return nil // Keep the freezer request until the resize commits or the workload ends.
	}
	if worker.spec.Resources.EphemeralStorageBytes > 0 {
		state := filepath.Dir(filepath.Dir(worker.directory))
		id := domain.InteractiveWorkspaceID(worker.spec.Identity)
		journal, err := openJournal(filepath.Join(state, "workspaces", id, "wal"))
		if err != nil {
			return worker.group.Freeze(true)
		}
		last, found, err := journal.Last()
		age := time.Since(last.IntervalEnd)
		if err != nil || !found || last.Gap || age < 0 || age > 3*time.Second {
			return worker.group.Freeze(true)
		}
	}
	if _, err := os.Stat(filepath.Join(worker.directory, "storage-blocked")); err == nil {
		return worker.group.Freeze(true)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return worker.group.Freeze(false)
}
