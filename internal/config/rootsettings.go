package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// Root-owned settings (#3597). On macOS foci.toml belongs to the user agents
// run as. Where root installed the gateway (scripts/macos-gateway.sh), the
// settings that decide where a saved password can go come from a file that
// only root can change, and foci.toml's are not used for them.

// RootInstallDir is where scripts/macos-gateway.sh puts the gateway. Only root
// can make it: its parent is root's.
const RootInstallDir = "/Library/foci"

// rootSettingsFile is the file in RootInstallDir.
const rootSettingsFile = "settings.toml"

// RootSettings says what the root-owned settings did to a loaded config. The
// zero value: there are none on this host.
type RootSettings struct {
	Path    string   // the file
	Problem error    // why it could not be read; the features it holds are then off
	Ignored []string // keys that foci.toml sets and that are not used
}

// rootInstallDir is RootInstallDir if root installed the gateway on this host,
// else "". Its existence decides, not the settings file's: with the file gone,
// the features are off and not back in the hands of foci.toml. Swappable in
// tests, which must not see an install of the host they run on.
var rootInstallDir = func() string {
	if runtime.GOOS != "darwin" || testing.Testing() {
		return ""
	}
	if _, err := os.Lstat(RootInstallDir); errors.Is(err, os.ErrNotExist) {
		return ""
	}
	return RootInstallDir
}

// RootInstalled reports whether root installed the gateway on this Mac.
func RootInstalled() bool { return rootInstallDir() != "" }

// rootSettings is the content of the file: the same keys as in foci.toml.
type rootSettings struct {
	Browser struct {
		ExecutablePath string `toml:"executable_path"`
		Logins         bool   `toml:"logins"`
	} `toml:"browser"`
	Bitwarden struct {
		ServerURL string `toml:"server_url"`
		// GWGroupGID is the marker group that a set-group-id foci-gw holds only
		// to register with the Bitwarden helper, then drops for good (#3597).
		// The install sets it; foci-gw and the helper read it. 0 = not set, so
		// the register-then-drop path stays dormant. It is not a foci.toml key.
		GWGroupGID int `toml:"gw_group_gid"`
	} `toml:"bitwarden"`
}

// rootSettingKeys are the keys above, as SetTarget and DefinedKeys name them.
var rootSettingKeys = []string{"browser.executable_path", "browser.logins", "bitwarden.server_url"}

func readRootSettings(path string) (rootSettings, error) {
	var s rootSettings
	md, err := toml.DecodeFile(path, &s)
	if err == nil && len(md.Undecoded()) > 0 {
		err = fmt.Errorf("%s: unknown setting %s", path, md.Undecoded()[0])
	}
	if err == nil && s.Browser.Logins && !filepath.IsAbs(s.Browser.ExecutablePath) {
		// Without one foci runs a Chromium from the user's cache directory.
		err = fmt.Errorf("%s: browser.logins needs the full path of a browser in browser.executable_path", path)
	}
	if err != nil {
		return rootSettings{}, err
	}
	return s, nil
}

// applyRootSettings puts the root-owned settings in the place of cfg's own. An
// agent's own browser.logins = false stays: it only takes something away.
func applyRootSettings(cfg *Config) {
	dir := rootInstallDir()
	if dir == "" {
		return
	}
	path := filepath.Join(dir, rootSettingsFile)
	s, err := readRootSettings(path)
	cfg.RootSettings = RootSettings{Path: path, Problem: err}
	for _, k := range rootSettingKeys {
		if cfg.DefinedKeys[k] {
			cfg.RootSettings.Ignored = append(cfg.RootSettings.Ignored, k)
		}
	}
	cfg.Bitwarden.ServerURL = s.Bitwarden.ServerURL
	cfg.Browser.ExecutablePath, cfg.Browser.Logins = &s.Browser.ExecutablePath, &s.Browser.Logins
	for i := range cfg.Agents {
		b := &cfg.Agents[i].Browser
		if b.ExecutablePath != nil {
			cfg.RootSettings.Ignored = append(cfg.RootSettings.Ignored, "agents."+cfg.Agents[i].ID+".browser.executable_path")
			b.ExecutablePath = nil
		}
		if DerefBool(b.Logins) {
			cfg.RootSettings.Ignored = append(cfg.RootSettings.Ignored, "agents."+cfg.Agents[i].ID+".browser.logins")
			b.Logins = nil
		}
	}
}

// RootGWGroupGID is the marker group foci-gw registers with and then drops
// (#3597), or 0 if root did not install the gateway or did not set it. foci-gw
// reads it at startup, before the full config load, so it is a direct read of
// the root-owned file, not a Config field.
func RootGWGroupGID() int {
	dir := rootInstallDir()
	if dir == "" {
		return 0
	}
	s, err := readRootSettings(filepath.Join(dir, rootSettingsFile))
	if err != nil {
		return 0
	}
	return s.Bitwarden.GWGroupGID
}

// Notes says, one line each, what the user should know of the root-owned
// settings: none on a host without them.
func (r RootSettings) Notes() []string {
	var notes []string
	if r.Problem != nil {
		notes = append(notes, fmt.Sprintf("the protected settings cannot be read, so browser logins are off: %v", r.Problem))
	}
	if len(r.Ignored) > 0 {
		notes = append(notes, fmt.Sprintf("foci.toml does not decide %s: %s does. Remove them from foci.toml", strings.Join(r.Ignored, ", "), r.Path))
	}
	return notes
}

// refuseRootSetting returns an error if writing value to key would have no
// effect, because a root-owned setting is in its place. agentID is empty for a
// global key.
func refuseRootSetting(agentID, key, value string) error {
	dir := rootInstallDir()
	if dir == "" || !slices.Contains(rootSettingKeys, key) || agentID != "" && key == "browser.logins" && value == "false" {
		return nil
	}
	if key == "browser.executable_path" {
		return fmt.Errorf("%s is protected on this Mac: foci's browser is a copy of Google Chrome that only root can change (docs/BITWARDEN.md, \"The protected gateway\")", key)
	}
	return fmt.Errorf("%s is protected on this Mac, so foci.toml does not decide it. To change it for all agents: sudo %s set %s=VALUE, then /restart",
		key, filepath.Join(dir, "bin", "macos-gateway.sh"), key)
}
