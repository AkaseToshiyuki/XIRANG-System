package agent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/xirang-grid/xirang/internal/nativeupdate"
)

// PollNativeUpdate runs in a separate system unit, never in a task or heartbeat.
func PollNativeUpdate(ctx context.Context) error {
	const dir = "/var/lib/xirang-agent"
	state, err := LoadState(dir)
	if err != nil {
		return err
	}
	client, err := authenticatedHTTPClient(dir, state)
	if err != nil {
		return err
	}
	client.Timeout = 3 * time.Minute
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	url := state.ServerURL + nativeupdate.Endpoint
	get := func(suffix string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+suffix, nil)
		if err != nil {
			return nil, err
		}
		return client.Do(req)
	}
	plan := func() (nativeupdate.Plan, error) {
		var p nativeupdate.Plan
		res, err := get("")
		if err != nil {
			return p, err
		}
		defer res.Body.Close()
		if res.StatusCode == http.StatusNoContent {
			return p, nil
		}
		if res.StatusCode != http.StatusOK {
			return p, fmt.Errorf("native plan: %s", res.Status)
		}
		if json.NewDecoder(io.LimitReader(res.Body, 16384)).Decode(&p) != nil || !p.Valid(state.NodeID, runtime.GOARCH, time.Now()) {
			return p, errors.New("invalid native plan")
		}
		return p, nil
	}
	p, err := plan()
	if err != nil || p.NodeID == "" {
		return err
	}
	key, err := nativeupdate.ReleaseKey()
	if err != nil {
		return err
	}
	temp, err := os.MkdirTemp("/var/tmp", "xirang-native-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	archive, err := os.Create(filepath.Join(temp, p.Name()+".tar.gz"))
	if err != nil {
		return err
	}
	defer archive.Close()
	res, err := get("?download=" + p.Nonce)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("native package: %s", res.Status)
	}
	if err = p.Verify(archive, res.Body, key); err != nil {
		return err
	}
	if _, err = archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	script, err := nativeInstaller(archive, p.Name())
	if err != nil {
		return err
	}
	current, err := plan()
	if err != nil {
		return err
	}
	if p.Nonce != current.Nonce || p.Commit != current.Commit || p.Name() != current.Name() {
		return errors.New("native plan withdrawn")
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/python3", "-I", "-c", string(script), "worker", archive.Name(), p.Version, p.Commit, fmt.Sprint(p.Expires))
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// Only read the fixed installer from the already verified archive.
func nativeInstaller(archive io.Reader, name string) ([]byte, error) {
	gz, err := gzip.NewReader(archive)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	reader := tar.NewReader(io.LimitReader(gz, 1<<30))
	for {
		h, err := reader.Next()
		if err != nil {
			return nil, fmt.Errorf("read native installer: %w", err)
		}
		if h.Name != name+"/deploy/install/upgrade.py" {
			continue
		}
		if h.Typeflag != tar.TypeReg || h.Size < 1 || h.Size > 96<<10 {
			return nil, errors.New("invalid native installer")
		}
		return io.ReadAll(reader)
	}
}
