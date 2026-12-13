package jobtemplate

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/xirang-grid/xirang/internal/domain"
)

type builtinDefinition struct {
	name, description, artifact, architecture, body string
	sha256                                          string
	// legacyName and legacyDescription are the Simplified Chinese strings these
	// templates shipped with in earlier installations. They were written into every
	// cluster's database on first start, so the console rendered them verbatim
	// in both languages -- a Chinese description under an English heading. The
	// text is kept here so relabelLegacyBuiltins can recognise an untouched row
	// and move it to the English name the console now localises from.
	legacyName, legacyDescription string
}

var builtinDefinitions = []builtinDefinition{
	{
		name: "CPU pi calculation", artifact: "cpu-pi", architecture: "amd64",
		sha256:            "93815477115076e34fda2b992da61e98e886dd14e1aba99f29a44c2329d2bd55",
		description:       "Runs the Leibniz series across 4 parallel AWK processes and checks the value of pi. Adjust the last two arg lines to change the process count and the iterations per process.",
		legacyName:        "CPU 圆周率计算",
		legacyDescription: "使用 4 个并行 AWK 计算进程执行 Leibniz 级数并校验圆周率结果；可修改最后两个 arg 调整进程数和每进程迭代次数。",
		body: `project = parallel-pi
queue = default
priority = 0
attempts = 1
cpu = 4
memory = 256M
timeout = 10m
arg = 4
arg = 2500000`,
	},
}

// EnsureBuiltins publishes the versioned system templates once. The marker
// allows administrators to edit or remove them later without a restart
// silently recreating their changes.
//
// The legacy relabel runs ahead of the marker check, because a cluster that
// seeded the Chinese-named built-ins has that marker in place and would
// otherwise keep them forever.
func EnsureBuiltins(ctx context.Context, service *Service, markerPath, artifactRoot string, signingKeyPaths ...string) error {
	if service == nil || !filepath.IsAbs(markerPath) || !filepath.IsAbs(artifactRoot) {
		return ErrInvalid
	}
	var signingKey ed25519.PrivateKey
	if len(signingKeyPaths) > 0 {
		raw, err := os.ReadFile(signingKeyPaths[0])
		if err != nil {
			return err
		}
		key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil || len(key) != ed25519.PrivateKeySize {
			return errors.New("invalid built-in artifact signing key")
		}
		signingKey = ed25519.PrivateKey(key)
	}
	if err := relabelLegacyBuiltins(ctx, service); err != nil {
		return err
	}
	if _, err := os.Stat(markerPath); err == nil {
		return signLegacyBuiltinTemplates(ctx, service, artifactRoot, signingKey)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	existing, err := service.List(ctx)
	if err != nil {
		return err
	}
	names := make(map[string]bool, len(existing))
	for _, template := range existing {
		names[strings.ToLower(strings.TrimSpace(template.Name))] = true
	}
	actor := domain.Principal{Subject: "xirang-system", DisplayName: "XIRANG", Role: "admin", AuthMethod: "system"}
	for _, definition := range builtinDefinitions {
		if names[strings.ToLower(definition.name)] {
			continue
		}
		script, err := renderSignedBuiltinScript(artifactRoot, definition, signingKey)
		if err != nil {
			return err
		}
		if _, err := service.Create(ctx, definition.name, definition.description, script, actor); err != nil {
			return err
		}
	}
	if err := signLegacyBuiltinTemplates(ctx, service, artifactRoot, signingKey); err != nil {
		return err
	}
	return writeBuiltinMarker(markerPath)
}

// relabelLegacyBuiltins moves the built-in templates a previous release seeded
// under Simplified Chinese names onto their English ones, so that the console
// can localise them from a known key instead of showing whichever language the
// row happened to be written in.
//
// A row is only touched when both its name and its description still match what
// this package shipped. An administrator who renamed a template, or rewrote its
// description, has made it their content, and it is left exactly as it is. That
// makes the pass idempotent: once a row is renamed nothing matches it again, so
// it needs no schema marker of its own.
func relabelLegacyBuiltins(ctx context.Context, service *Service) error {
	existing, err := service.List(ctx)
	if err != nil {
		return err
	}
	legacy := make(map[string]builtinDefinition, len(builtinDefinitions))
	for _, definition := range builtinDefinitions {
		if definition.legacyName != "" {
			legacy[definition.legacyName] = definition
		}
	}
	taken := make(map[string]bool, len(existing))
	for _, template := range existing {
		taken[strings.ToLower(strings.TrimSpace(template.Name))] = true
	}
	actor := domain.Principal{Subject: "xirang-system", DisplayName: "XIRANG", Role: "admin", AuthMethod: "system"}
	for _, template := range existing {
		definition, ok := legacy[strings.TrimSpace(template.Name)]
		if !ok || strings.TrimSpace(template.Description) != definition.legacyDescription {
			continue
		}
		// Renaming onto a name an administrator already uses would collide, and
		// their template is the one that should keep it.
		if taken[strings.ToLower(definition.name)] {
			continue
		}
		if _, err := service.Update(ctx, template.ID, template.Revision, definition.name, definition.description, template.Script, actor); err != nil {
			return err
		}
		taken[strings.ToLower(definition.name)] = true
	}
	return nil
}

func renderBuiltinScript(root string, definition builtinDefinition) (string, error) {
	artifactPath := filepath.Join(root, "v1", definition.artifact)
	digest, err := sha256File(artifactPath)
	if err != nil {
		return "", fmt.Errorf("read built-in artifact %s: %w", definition.artifact, err)
	}
	artifactURL := (&url.URL{Scheme: "file", Path: artifactPath}).String()
	return fmt.Sprintf(`XIRANG 1
# Versioned system artifact available through the cluster shared path.
artifact = %s
sha256 = %s
architecture = %s
entrypoint = %s
%s
`, artifactURL, digest, definition.architecture, definition.artifact, definition.body), nil
}

// Only the reviewed versioned artifacts can receive the cluster signing key.
// A file substituted on shared storage is never silently trusted on restart.
func renderSignedBuiltinScript(root string, definition builtinDefinition, key ed25519.PrivateKey) (string, error) {
	script, err := renderBuiltinScript(root, definition)
	if err != nil || len(key) == 0 {
		return script, err
	}
	if !strings.Contains(script, "\nsha256 = "+definition.sha256+"\n") {
		return "", fmt.Errorf("built-in artifact %s differs from the shipped checksum", definition.artifact)
	}
	digest, err := hex.DecodeString(definition.sha256)
	if err != nil {
		return "", err
	}
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(key, digest))
	return strings.Replace(script, "\narchitecture = ", "\nsignature = "+signature+"\narchitecture = ", 1), nil
}

// Upgrade only untouched system scripts. Administrator edits/deletions remain
// authoritative; validate every replacement before updating any stored row.
func signLegacyBuiltinTemplates(ctx context.Context, service *Service, root string, key ed25519.PrivateKey) error {
	if len(key) == 0 {
		return nil
	}
	templates, err := service.List(ctx)
	if err != nil {
		return err
	}
	type replacement struct {
		template domain.JobTemplate
		script   string
	}
	var updates []replacement
	for _, template := range templates {
		if template.CreatedBy != "xirang-system" {
			continue
		}
		for _, definition := range builtinDefinitions {
			if template.Name != definition.name || template.Description != definition.description || strings.Contains(template.Script, "\nsignature = ") {
				continue
			}
			unsigned, err := renderBuiltinScript(root, definition)
			if err != nil {
				return err
			}
			signed, err := renderSignedBuiltinScript(root, definition, key)
			if err != nil {
				return err
			}
			if strings.TrimSpace(unsigned) != strings.TrimSpace(template.Script) {
				continue
			}
			updates = append(updates, replacement{template, signed})
		}
	}
	actor := domain.Principal{Subject: "xirang-system", DisplayName: "XIRANG", Role: "admin", AuthMethod: "system"}
	for _, update := range updates {
		t := update.template
		if _, err := service.Update(ctx, t.ID, t.Revision, t.Name, t.Description, update.script, actor); err != nil {
			return err
		}
	}
	return nil
}

func sha256File(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func writeBuiltinMarker(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".builtin-job-templates-*")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer os.Remove(temporary)
	// Both the chmod and the write must be assigned to the outer err. Declaring
	// a scoped one here discarded a failed write, so an empty marker could be
	// renamed into place and read back as a completed seeding.
	if err = file.Chmod(0o600); err == nil {
		_, err = file.WriteString("v1\n")
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(temporary, path)
}
