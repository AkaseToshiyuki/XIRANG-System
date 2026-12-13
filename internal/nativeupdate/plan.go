// Package nativeupdate defines the on-demand, node-bound native release transfer.
package nativeupdate

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

const (
	Directory  = "/run/xirang-native"
	Endpoint   = "/api/v1/native-update"
	MaxArchive = 256 << 20
)

type Plan struct {
	NodeID    string `json:"nodeId"`
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	Arch      string `json:"architecture"`
	Nonce     string `json:"nonce"`
	Expires   int64  `json:"expires"`
	Sums      []byte `json:"checksums"`
	Signature []byte `json:"signature"`
}

var (
	versionRE = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})$`)
	commitRE  = regexp.MustCompile(`^[a-f0-9]{40}$`)
	nonceRE   = regexp.MustCompile(`^[a-f0-9]{32}$`)
)

func (p Plan) Valid(id, arch string, now time.Time) bool {
	return id != "" && id == p.NodeID && arch == p.Arch && (arch == "amd64" || arch == "arm64") && p.Expires > now.Unix() && p.Expires <= now.Add(15*time.Minute).Unix() && versionRE.MatchString(p.Version) && commitRE.MatchString(p.Commit) && nonceRE.MatchString(p.Nonce)
}
func (p Plan) Name() string { return fmt.Sprintf("xirang-%s-linux-%s", p.Version, p.Arch) }

func (p Plan) Verify(dst io.Writer, src io.Reader, key ed25519.PublicKey) error {
	if len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, p.Sums, p.Signature) {
		return errors.New("invalid native release signature")
	}
	var want []byte
	for _, line := range strings.Split(string(p.Sums), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[1] != p.Name()+".tar.gz" {
			continue
		}
		hash, err := hex.DecodeString(fields[0])
		if want != nil || err != nil || len(hash) != sha256.Size {
			return errors.New("ambiguous release digest")
		}
		want = hash
	}
	if want == nil {
		return errors.New("no signed digest for requested release")
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(hash, dst), io.LimitReader(src, MaxArchive+1))
	if err != nil {
		return err
	}
	if n == 0 || n > MaxArchive || !bytes.Equal(hash.Sum(nil), want) {
		return errors.New("native archive checksum mismatch")
	}
	return nil
}
