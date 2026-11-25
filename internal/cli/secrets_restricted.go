package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/chadit/CairnOS/internal/config"
)

// restrictedKeyWarning is logged, with the key, each time a restricted run
// passes over a [secrets.bitwarden] path key and uses the default instead.
const restrictedKeyWarning = "a root run against a CairnOS home another account controls " +
	"ignores this [secrets.bitwarden] key and uses the default"

// homeRestricted reports whether a vault command runs as root against a home
// another account controls, in which case it takes no paths from its config.
// Such an account owns the home, config.toml or the tools folder the copy
// lives under, or may write one, so it chose the config or could swap the
// copy. A home root controls restricts nothing.
func (a *App) homeRestricted(dir string) (bool, error) {
	if a.euid != 0 {
		return false, nil
	}

	for _, path := range []string{dir, filepath.Join(dir, configFileName), filepath.Join(dir, bwToolsDir)} {
		controlled, err := rootAlone(path)
		if err != nil {
			return false, err
		}

		if !controlled {
			return true, nil
		}
	}

	return false, nil
}

// rootAlone reports whether only root can change path: the entry itself, a
// link counting by its own owner, and what it leads to. Nothing there yet
// counts as root's, since this run would be the one to make it.
func rootAlone(path string) (bool, error) {
	for _, stat := range []func(string) (fs.FileInfo, error){os.Lstat, os.Stat} {
		info, err := stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return false, fmt.Errorf("check who controls %s: %w", path, err)
		}

		if !rootControls(info) {
			return false, nil
		}
	}

	return true, nil
}

// pathSetting is one [secrets.bitwarden] path key: its name, the value the
// config gave it, and the default it falls back to.
type pathSetting struct {
	key      string
	value    string
	fallback string
}

// credentialsSetting is the credentials_file key as the config gave it.
func credentialsSetting(value string) pathSetting {
	return pathSetting{key: "credentials_file", value: value, fallback: config.DefaultBitwardenCredentialsFile}
}

// blockPath resolves one path key. A restricted run takes the default for its
// mode instead, warning once when the key resolves anywhere else, so a key the
// config spells as the default in full is no override.
func (a *App) blockPath(opts pullOptions, setting pathSetting) (string, error) {
	target, err := opts.resolve(setting.value, setting.fallback)
	if !opts.restricted {
		return target, err
	}

	defaultPath, defaultErr := opts.resolve(setting.fallback, setting.fallback)
	if defaultErr != nil {
		return "", defaultErr
	}

	if err != nil || filepath.Clean(target) != filepath.Clean(defaultPath) {
		a.logger.Warn(restrictedKeyWarning, "key", setting.key)
	}

	return defaultPath, nil
}
