package interactive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const boundKeyDirectory = DefaultStateDirectory + "/bound-keys"

// The main sshd drop-in includes this file through a glob. Only names from
// the local root-owned dedicated-account configuration can enter Match User.
func ConfigureBoundSSH(ctx context.Context, nodeID string) error {
	if err := rootOwned(DefaultConfigPath, false); err != nil {
		return err
	}
	var cfg NodeConfig
	if err := readJSON(DefaultConfigPath, &cfg); err != nil {
		return err
	}
	if !cfg.Enabled || cfg.NodeID != nodeID {
		return ErrUnavailable
	}
	var names []string
	for _, a := range cfg.Accounts {
		if a.Identity.Automatic {
			continue
		}
		if a.Identity.Validate() != nil || !a.Identity.Enabled || a.Identity.NodeID != nodeID {
			return ErrInvalid
		}
		names = append(names, a.Identity.Username)
	}
	slices.Sort(names)
	var desired bytes.Buffer
	for _, name := range names {
		settings, err := sshSettings(ctx, name)
		if err != nil {
			return err
		}
		stanza, err := boundSSHStanza(name, settings)
		if err != nil {
			return err
		}
		desired.WriteString(stanza)
	}
	const configDir = "/etc/ssh/xirang-bound.d"
	// Only the root account synchronization service can change the sshd include.
	// The agent can publish expiring keys in its writable state directory.
	if err := ensureRootDirectory(configDir, 0755); err != nil {
		return err
	}
	path := filepath.Join(configDir, "accounts.conf")
	previous, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	stamp := filepath.Join(configDir, ".applied")
	applied, err := os.ReadFile(stamp)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if bytes.Equal(previous, desired.Bytes()) && bytes.Equal(applied, desired.Bytes()) {
		return nil
	}
	if len(names) > 0 {
		if err := verifyHost(ctx, cfg); err != nil {
			return err
		}
		if err := ensureRootDirectory(boundKeyDirectory, 0711); err != nil {
			return err
		}
	}
	if err := writeAtomic(path, desired.Bytes(), 0644); err != nil {
		return err
	}

	if err := reloadBoundSSH(ctx, names); err != nil {
		return errors.Join(err, writeAtomic(path, previous, 0644))
	}
	return writeAtomic(stamp, desired.Bytes(), 0600)
}

// Add the managed key to existing single-factor SSH access. When public keys
// were disabled, only the new managed key source may authenticate with them.
func boundSSHStanza(name string, settings map[string]string) (string, error) {
	methods := settings["authenticationmethods"]
	keyFile := boundKeyDirectory + "/%U"
	files := []string{keyFile}
	var options strings.Builder
	switch methods {
	case "password":
		methods = "publickey password"
	case "publickey", "publickey password", "password publickey", "any":
	default:
		return "", fmt.Errorf("dedicated account %s requires a custom SSH authentication policy", name)
	}
	existingKeys := settings["pubkeyauthentication"] == "yes" && settings["authenticationmethods"] != "password"
	if existingKeys {
		for _, file := range strings.Fields(settings["authorizedkeysfile"]) {
			if file != "none" && file != keyFile {
				files = append(files, file)
			}
		}
	}
	if !existingKeys || settings["authorizedkeyscommand"] == "none" {
		options.WriteString("    AuthorizedKeysCommand none\n")
	}
	if !existingKeys || settings["trustedusercakeys"] == "none" {
		options.WriteString("    TrustedUserCAKeys none\n")
	}
	return fmt.Sprintf("Match User %s\n    AuthenticationMethods %s\n    PubkeyAuthentication yes\n    AuthorizedKeysFile %s\n%sMatch all\n", name, methods, strings.Join(files, " "), options.String()), nil
}

func reloadBoundSSH(ctx context.Context, names []string) error {
	if _, err := runSystemd(ctx, "/usr/sbin/sshd", "-t"); err != nil {
		return err
	}
	for _, name := range names {
		settings, err := sshSettings(ctx, name)
		if err != nil {
			return err
		}
		if !slices.Contains(strings.Fields(settings["authorizedkeysfile"]), boundKeyDirectory+"/%U") || (settings["authenticationmethods"] != "any" && !slices.Contains(strings.Fields(settings["authenticationmethods"]), "publickey")) || settings["pubkeyauthentication"] != "yes" {
			return errors.New("dedicated account SSH key configuration is not effective")
		}
	}
	if _, err := runSystemd(ctx, "/usr/bin/systemctl", "reload", "ssh.service"); err != nil {
		_, err = runSystemd(ctx, "/usr/bin/systemctl", "reload", "sshd.service")
		return err
	}
	return nil
}
