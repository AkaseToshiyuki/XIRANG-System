package interactive

import (
	"bufio"
	"errors"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/sys/unix"
)

// RunLogin is the managed account's actual passwd shell. It never interprets a
// shell command, executes startup files, or launches user work. sshd authenticates
// the password; a one-use allocation grant arrives on the encrypted stdin after
// the exec request. The token is absent from argv, environment and audit logs.
func RunLogin(arguments []string) error {
	if os.Geteuid() == 0 || os.Getuid() != os.Geteuid() {
		return errors.New("managed login requires a non-root authenticated Unix identity")
	}
	if len(arguments) != 2 || arguments[0] != "-c" {
		return errors.New("use the XIRANG panel to attach a managed terminal")
	}
	parts := strings.Fields(arguments[1])
	if len(parts) != 2 || (parts[0] != "attach" && parts[0] != "files") || !domain.ValidInteractiveID(parts[1]) || len(parts[1]) > 48 {
		return ErrInvalid
	}
	os.Clearenv()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return err
	}
	if parts[0] == "attach" {
		fd := int(os.Stdin.Fd())
		previous, err := unix.IoctlGetTermios(fd, unix.TCGETS)
		if err != nil {
			return errors.New("managed login requires an SSH terminal")
		}
		raw := *previous
		raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
		raw.Oflag &^= unix.OPOST
		raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
		raw.Cflag &^= unix.CSIZE | unix.PARENB
		raw.Cflag |= unix.CS8
		raw.Cc[unix.VMIN], raw.Cc[unix.VTIME] = 1, 0
		if err := unix.IoctlSetTermios(fd, unix.TCSETS, &raw); err != nil {
			return err
		}
		defer unix.IoctlSetTermios(fd, unix.TCSETS, previous)
	}
	reader := bufio.NewReaderSize(os.Stdin, 4096)
	// A newline is the only authentication framing; never consume an unbounded
	// line or retain its bytes after the one-use local authentication.
	token := make([]byte, 0, 64)
	for len(token) <= 64 {
		value, err := reader.ReadByte()
		if err != nil {
			return err
		}
		if value == '\n' {
			break
		}
		token = append(token, value)
	}
	if len(token) != 64 {
		return ErrInvalid
	}
	for _, value := range token {
		if !(value >= '0' && value <= '9' || value >= 'a' && value <= 'f') {
			clear(token)
			return ErrInvalid
		}
	}
	connection, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: filepath.Join(DefaultStateDirectory, "allocations", parts[1], "attach.sock"), Net: "unix"})
	if err != nil {
		clear(token)
		return errors.New("managed workload is unavailable")
	}
	defer connection.Close()
	peer, err := socketPeerUID(connection)
	if err != nil || peer != 0 {
		clear(token)
		return errors.New("untrusted managed workload endpoint")
	}
	columns, rows := loginWindowSize()
	_ = connection.SetWriteDeadline(time.Now().Add(10 * time.Second))
	err = writeFrame(connection, frame{Type: parts[0], Token: string(token), Columns: columns, Rows: rows})
	clear(token)
	if err != nil {
		return err
	}
	if parts[0] == "files" {
		// A separate, non-PTY SSH channel carries only file messages.
		_ = connection.SetWriteDeadline(time.Time{})
		go func() { _, _ = io.Copy(connection, reader); _ = connection.CloseWrite() }()
		_, err = io.Copy(os.Stdout, connection)
		return err
	}
	var writeMu sync.Mutex
	write := func(message frame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = connection.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return writeFrame(connection, message)
	}
	done := make(chan struct{})
	defer close(done)
	windowChanged := make(chan os.Signal, 1)
	signal.Notify(windowChanged, syscall.SIGWINCH)
	defer signal.Stop(windowChanged)
	go func() {
		for {
			select {
			case <-done:
				return
			case <-windowChanged:
				columns, rows := loginWindowSize()
				if err := write(frame{Type: "resize", Columns: columns, Rows: rows}); err != nil {
					connection.Close()
					return
				}
			}
		}
	}()
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, err := reader.Read(buffer)
			if n > 0 {
				if err := write(frame{Type: "input", Data: buffer[:n]}); err != nil {
					connection.Close()
					return
				}
			}
			if err != nil {
				connection.Close()
				return
			}
		}
	}()
	for {
		message, err := readFrame(connection)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch message.Type {
		case "output":
			if _, err := os.Stdout.Write(message.Data); err != nil {
				return err
			}
		case "closed":
			return nil
		case "error":
			return errors.New("managed terminal: " + message.Message)
		default:
			return ErrInvalid
		}
	}
}

func loginWindowSize() (uint32, uint32) {
	size, err := pty.GetsizeFull(os.Stdin)
	if err != nil || size.Cols < 20 || size.Cols > 500 || size.Rows < 5 || size.Rows > 300 {
		return 80, 24
	}
	return uint32(size.Cols), uint32(size.Rows)
}
