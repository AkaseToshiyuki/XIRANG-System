package interactive

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/xirang-grid/xirang/internal/domain"
	"golang.org/x/crypto/ssh"
)

// The Agent receives only the public half of a one-attach SSH key. sshd also
// enforces expiry if the Agent goes offline. A shell still requires its own
// unconsumed controller grant and an active allocation.
func (manager *NodeManager) authorizeSSHKey(identity domain.InteractiveIdentity, raw []byte, expiry time.Time) error {
	if len(raw) > 256 || !domain.ValidInteractiveID(identity.OwnerID) {
		return ErrInvalid
	}
	key, err := ssh.ParsePublicKey(raw)
	if err != nil || key.Type() != ssh.KeyAlgoED25519 {
		return ErrInvalid
	}
	unlock, err := computeOwnerLock(manager.directory, identity.OwnerID)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := manager.account(identity); err != nil {
		return err
	}
	dir := filepath.Join(manager.directory, "login", identity.OwnerID, ".ssh")
	name := "authorized_keys"
	if !identity.Automatic {
		dir = boundKeyDirectory
		name = strconv.FormatUint(uint64(identity.UID), 10)
	}
	if err := rootOwned(dir, true); err != nil {
		return err
	}
	path := filepath.Join(dir, name)
	current, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(current) > 128<<10 {
		return errors.New("too many pending SSH keys")
	}
	var result bytes.Buffer
	const layout = "20060102150405Z"
	const prefix = "restrict,pty,expiry-time=\""
	for _, line := range strings.Split(string(current), "\n") {
		options, _, ok := strings.Cut(line, "\" ")
		stamp, owned := strings.CutPrefix(options, prefix)
		stored, parseErr := time.Parse(layout, stamp)
		if ok && owned && parseErr == nil && stored.After(time.Now()) {
			result.WriteString(line + "\n")
		}
	}
	fmt.Fprintf(&result, "%s%s\" %s", prefix, expiry.UTC().Format(layout), ssh.MarshalAuthorizedKey(key))
	if result.Len() > 64<<10 {
		return errors.New("too many pending SSH keys")
	}
	return writeAtomic(path, result.Bytes(), 0644)
}
