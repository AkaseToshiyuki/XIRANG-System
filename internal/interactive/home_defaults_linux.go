package interactive

import (
	"errors"
	"os"
	"path/filepath"
)

// Inspect directory entries without following links the account owner created.
func shellDefaultsMissing(home string) (bool, error) {
	for _, name := range []string{".bashrc", ".profile"} {
		if _, err := os.Lstat(filepath.Join(home, name)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return true, nil
			}
			return false, err
		}
	}
	return false, nil
}

// Publish complete defaults once, as the compute user. A retry preserves edits,
// existing links and any file the user created during provisioning.
func InitializeShellHome(home string) error {
	if os.Geteuid() == 0 {
		return ErrInvalid
	}
	defaults := map[string]string{
		".profile": `# Login environment. Add personal tools to PATH here.
if [ -d "$HOME/.local/bin" ]; then
    case ":$PATH:" in
        *":$HOME/.local/bin:"*) ;;
        *) export PATH="$HOME/.local/bin:$PATH" ;;
    esac
fi
if [ -n "${BASH_VERSION:-}" ] && [ -r "$HOME/.bashrc" ]; then
    . "$HOME/.bashrc"
fi
`,
		".bashrc": `# Interactive Bash settings. Add aliases and functions below.
case $- in
    *i*) ;;
    *) return ;;
esac
`,
	}
	for name, contents := range defaults {
		if err := publishDefault(home, name, contents); err != nil {
			return err
		}
	}
	return nil
}

func publishDefault(home, name, contents string) error {
	target := filepath.Join(home, name)
	if _, err := os.Lstat(target); err == nil || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.CreateTemp(home, ".xirang-shell-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(contents)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	err = os.Link(f.Name(), target)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	return err
}
