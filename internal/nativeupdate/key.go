package nativeupdate

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
)

const releaseFingerprint = "3a2f9789017e3672d9309efb8489710c77b6a17cdbb5610050c198787d9e23c2"

func ReleaseKey() (ed25519.PublicKey, error) {
	const path = "/etc/xirang/release-signing.pub"
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		return nil, errors.New("provision the release verification file at " + path)
	}
	raw, err := os.ReadFile(path)
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(raw)) != releaseFingerprint {
		return nil, errors.New("release verification file fingerprint mismatch")
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("decode release signing key")
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	publicKey, ok := key.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("release signing key must be Ed25519")
	}
	return publicKey, nil
}
