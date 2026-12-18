package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// pluginID and pluginDir must match plugin/jac/manifest.json.
const pluginID = "jac.panel"

// pluginSource finds the plugin shipped with the package, or the repo copy
// when running from a checkout.
func pluginSource() (string, error) {
	cands := []string{"/usr/share/jac/omarchy-plugin/jac.panel"}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		cands = append(cands, filepath.Join(dir, "..", "plugin", "jac"), filepath.Join(dir, "..", "..", "plugin", "jac"))
	}
	for _, c := range cands {
		if _, err := os.Stat(filepath.Join(c, "manifest.json")); err == nil {
			return filepath.Clean(c), nil
		}
	}
	return "", errors.New("plugin files not found (expected /usr/share/jac/omarchy-plugin/jac.panel)")
}

func pluginInstall() error {
	src, err := pluginSource()
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(home, ".config")
	}
	dst := filepath.Join(base, "omarchy", "plugins", pluginID)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if cur, err := os.Readlink(dst); err == nil && cur == src {
		fmt.Println("✓ bar plugin already linked:", dst)
	} else {
		if fi, err := os.Lstat(dst); err == nil {
			if fi.Mode()&os.ModeSymlink == 0 {
				return fmt.Errorf("%s already exists and is not a link; remove it to reinstall", dst)
			}
			if err := os.Remove(dst); err != nil { // stale link from an older install
				return err
			}
		}
		if err := os.Symlink(src, dst); err != nil {
			return err
		}
		fmt.Println("✓ linked bar plugin:", dst, "->", src)
	}
	if _, err := exec.LookPath("omarchy"); err != nil {
		return nil
	}
	if out, err := exec.Command("omarchy", "plugin", "validate", src).CombinedOutput(); err != nil {
		return fmt.Errorf("omarchy plugin validate: %s", strings.TrimSpace(string(out)))
	}
	_ = exec.Command("omarchy-shell", "-q", "shell", "rescanPlugins").Run()
	out, err := exec.Command("omarchy", "plugin", "enable", pluginID, "right", "--before", "omarchy.clock").CombinedOutput()
	if err != nil {
		// The clock isn't always in the right section; any spot there works.
		out, err = exec.Command("omarchy", "plugin", "enable", pluginID, "right").CombinedOutput()
	}
	if err != nil {
		return fmt.Errorf("omarchy plugin enable: %s", strings.TrimSpace(string(out)))
	}
	fmt.Println("✓ enabled on the Omarchy bar")
	return nil
}

func pluginUninstall() error {
	home, _ := os.UserHomeDir()
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(home, ".config")
	}
	dst := filepath.Join(base, "omarchy", "plugins", pluginID)
	if _, err := exec.LookPath("omarchy"); err == nil {
		_ = exec.Command("omarchy", "plugin", "disable", pluginID).Run()
	}
	if fi, err := os.Lstat(dst); err == nil {
		if fi.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%s is not a link JAC created; leaving it alone", dst)
		}
		if err := os.Remove(dst); err != nil {
			return err
		}
	}
	fmt.Println("✓ bar plugin removed")
	return nil
}
