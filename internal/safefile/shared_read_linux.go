package safefile

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// OpenSharedRegular opens a regular file beneath root without blocking on a
// FIFO. A nonblocking open on the NFS server can return EAGAIN while it
// recalls a client's write delegation, even after the client has closed it.
func OpenSharedRegular(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	deadline := time.Now().Add(3 * time.Second)
	for delay := 10 * time.Millisecond; ; delay = min(2*delay, 200*time.Millisecond) {
		f, err := root.OpenFile(name, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
		if err == nil {
			info, err := f.Stat()
			if err == nil && info.Mode().IsRegular() {
				return f, info, nil
			}
			f.Close()
			if err != nil {
				return nil, nil, err
			}
			return nil, nil, &os.PathError{Op: "open", Path: name, Err: unix.EINVAL}
		}
		if !errors.Is(err, unix.EAGAIN) || time.Until(deadline) <= delay {
			return nil, nil, err
		}
		time.Sleep(delay)
	}
}
