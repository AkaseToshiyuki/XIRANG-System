// Package webupdate verifies and serves operator-staged Web console releases.
package webupdate

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"

	"encoding/hex"
	"encoding/json"

	"errors"
	"io"
	"os"
	"path"
	"regexp"
	"strings"

	"github.com/xirang-grid/xirang/internal/safefile"
	"golang.org/x/net/html"
)

const (
	format        = "xirang-web-console-v1"
	maxArchive    = 16 << 20
	maxPayload    = 16 << 20
	maxEntry      = 4 << 20
	maxFiles      = 512
	maxManifest   = 128 << 10
	candidateFile = "candidate.zip"
)

var (
	commitPattern  = regexp.MustCompile(`^[a-f0-9]{40}$`)
	digestPattern  = regexp.MustCompile(`^[a-f0-9]{64}$`)
	versionPattern = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]{0,63}$`)
	assetPattern   = regexp.MustCompile(`^(assets|brand)/[0-9A-Za-z_-][.0-9A-Za-z_-]{0,159}\.(css|js|woff2|png|jpg|jpeg|webp|ico)$`)
	errInvalid     = errors.New("web console bundle is invalid")
	errTarget      = errors.New("web console bundle targets a different controller build")
)

type Release struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Commit  string `json:"commit"`
}

type bundle struct {
	Release
	files map[string][]byte
}

type manifest struct {
	Format           string            `json:"format"`
	ConsoleVersion   string            `json:"consoleVersion"`
	ConsoleCommit    string            `json:"consoleCommit"`
	ControllerCommit string            `json:"controllerCommit"`
	Files            map[string]string `json:"files"`
}

func readLimited(reader io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = errInvalid
	}
	return data, err
}

func readRegular(root, name string, limit int64) ([]byte, error) {
	file, err := safefile.OpenRegular(root, name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return readLimited(file, limit)
}

func readEntry(file *zip.File, limit int64) ([]byte, error) {
	if file == nil || !file.Mode().IsRegular() || file.UncompressedSize64 > uint64(limit) {
		return nil, errInvalid
	}
	reader, err := file.Open()
	if err != nil {
		return nil, errInvalid
	}
	defer reader.Close()
	return readLimited(reader, limit)
}

func decodeRecord(data []byte, destination any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return errInvalid
	}
	return nil
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func verifyBundle(data []byte, key ed25519.PublicKey, controllerCommit string) (*bundle, error) {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(archive.File) > maxFiles+2 {
		return nil, errInvalid
	}
	entries := make(map[string]*zip.File, len(archive.File))
	for _, file := range archive.File {
		if entries[file.Name] != nil {
			return nil, errInvalid
		}
		entries[file.Name] = file
	}
	rawManifest, err := readEntry(entries["manifest.json"], maxManifest)
	if err != nil {
		return nil, errInvalid
	}
	signature, err := readEntry(entries["manifest.sig"], ed25519.SignatureSize)
	if err != nil || !ed25519.Verify(key, rawManifest, signature) {
		return nil, errInvalid
	}
	var description manifest
	if decodeRecord(rawManifest, &description) != nil || description.Format != format ||
		!versionPattern.MatchString(description.ConsoleVersion) || !commitPattern.MatchString(description.ConsoleCommit) ||
		!commitPattern.MatchString(description.ControllerCommit) || len(entries) != len(description.Files)+2 {
		return nil, errInvalid
	}
	if description.ControllerCommit != controllerCommit {
		return nil, errTarget
	}
	files := make(map[string][]byte, len(description.Files))
	total := 0
	for name, expected := range description.Files {
		if name != "index.html" && !assetPattern.MatchString(name) {
			return nil, errInvalid
		}
		content, err := readEntry(entries["web/"+name], min(maxEntry, int64(maxPayload-total)))
		if err != nil || len(content) == 0 || digest(content) != expected {
			return nil, errInvalid
		}
		total += len(content)
		files[name] = content
	}
	if err := verifyIndex(files); err != nil {
		return nil, err
	}
	return &bundle{Release: Release{ID: digest(rawManifest), Version: description.ConsoleVersion, Commit: description.ConsoleCommit}, files: files}, nil
}

func verifyIndex(files map[string][]byte) error {
	doc, err := html.Parse(bytes.NewReader(files["index.html"]))
	if err != nil {
		return errInvalid
	}
	module := false
	for node := range doc.Descendants() {
		if node.Type != html.ElementNode || (node.Data != "link" && node.Data != "script") {
			continue
		}
		attrs := make(map[string]string, len(node.Attr))
		for _, attr := range node.Attr {
			attrs[attr.Key] = attr.Val
		}
		if node.Data == "link" && attrs["href"] != "" && files[strings.TrimPrefix(attrs["href"], "/")] == nil {
			return errInvalid
		}
		if node.Data == "script" {
			src := attrs["src"]
			if !strings.HasPrefix(src, "/assets/") || path.Ext(src) != ".js" || files[strings.TrimPrefix(src, "/")] == nil {
				return errInvalid
			}
			module = module || attrs["type"] == "module"
		}
	}
	if !module {
		return errInvalid
	}
	return nil
}

func baselineAsset(root, name string) ([]byte, error) {
	data, err := readRegular(root, name, maxEntry)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}
