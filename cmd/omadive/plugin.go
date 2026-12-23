package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// pluginID and pluginDir must match plugin/omadive/manifest.json.
const pluginID = "omadive.panel"

// A checkout build and its bundled QML must speak the same protocol, even
// when the user also has an older system package installed.
func pluginSource() (string, error) {
	exe, _ := os.Executable()
	return findPlugin(exe, "/usr/share/omadive/omarchy-plugin/omadive.panel")
}

func findPlugin(exe, installed string) (string, error) {
	if exe != "" {
		root := filepath.Dir(exe)
		// Only ascend for the known bin/ and cmd/omadive/ layouts. Never
		// auto-enable QML found next to a binary in a shared directory.
		dirs := []string{root}
		switch {
		case filepath.Base(root) == "bin":
			dirs = append(dirs, filepath.Dir(root))
		case filepath.Base(root) == "omadive" && filepath.Base(filepath.Dir(root)) == "cmd":
			dirs = append(dirs, filepath.Dir(filepath.Dir(root)))
		}
		for _, dir := range dirs {
			if st, err := os.Stat(dir); err != nil || st.Mode().Perm()&0o002 != 0 {
				continue
			}
			src := filepath.Join(dir, "plugin", "omadive")
			if _, err := os.Stat(filepath.Join(src, "manifest.json")); err == nil {
				return src, nil
			}
		}
	}
	if _, err := os.Stat(filepath.Join(installed, "manifest.json")); err == nil {
		return installed, nil
	}
	return "", fmt.Errorf("plugin files not found (expected %s)", installed)
}

// pluginLink is where the Omarchy shell looks for the plugin.
func pluginLink() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "omarchy", "plugins", pluginID)
}

// pluginOptOut marks that the user removed the plugin on purpose, so start
// doesn't put it back.
func pluginOptOut() string { return filepath.Join(stateDir(), "plugin-removed") }

// ensurePlugin installs the bar plugin on start when it isn't linked yet.
// Setup normally does this, but start skips setup once the API key and models
// exist (an older install, a copied config), which left Omadive running with
// nothing on screen. A correct link is left alone even if the plugin is
// disabled, and so is a plugin removed with `omadive plugin uninstall`.
func ensurePlugin() {
	if _, err := exec.LookPath("omarchy"); err != nil {
		return
	}
	if _, err := os.Stat(pluginOptOut()); err == nil {
		return
	}
	src, err := pluginSource()
	if err != nil {
		return
	}
	if fi, err := os.Lstat(pluginLink()); err == nil && fi.Mode()&os.ModeSymlink == 0 {
		return // a copy the user put there themselves
	}
	if cur, err := os.Readlink(pluginLink()); err == nil && cur == src {
		return
	}
	if err := pluginInstall(); err != nil {
		notify("Omadive could not add its bar plugin: " + err.Error())
	}
}

func pluginInstall() error {
	src, err := pluginSource()
	if err != nil {
		return err
	}
	_ = os.Remove(pluginOptOut())
	dst := pluginLink()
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
	markPluginLoaded(src) // enabling loads the current files
	fmt.Println("✓ enabled on the Omarchy bar")
	return nil
}

func pluginUninstall() error {
	dst := pluginLink()
	if _, err := exec.LookPath("omarchy"); err == nil {
		_ = exec.Command("omarchy", "plugin", "disable", pluginID).Run()
	}
	if fi, err := os.Lstat(dst); err == nil {
		if fi.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%s is not a link Omadive created; leaving it alone", dst)
		}
		if err := os.Remove(dst); err != nil {
			return err
		}
	}
	_ = os.MkdirAll(filepath.Dir(pluginOptOut()), 0o700)
	_ = os.WriteFile(pluginOptOut(), nil, 0o600)
	fmt.Println("✓ bar plugin removed")
	return nil
}

// pluginHash fingerprints the plugin's files.
func pluginHash(dir string) string {
	h := sha256.New()
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		h.Write([]byte(rel))
		h.Write(b)
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))
}

// refreshShellPlugin restarts the Omarchy shell when the installed plugin
// changed since Omadive last started. The shell keeps a plugin's service alive
// across reloads and caches its compiled QML, so after a package update
// only a restart loads the new code. Nothing happens on an ordinary start.
func refreshShellPlugin() {
	src, err := pluginSource()
	if err != nil {
		return
	}
	if out, err := exec.Command("omarchy", "plugin", "list").Output(); err != nil ||
		!strings.Contains(string(out), pluginID) || strings.Contains(lineOf(string(out), pluginID), "disabled") {
		return // not on the bar: nothing to refresh
	}
	sum := pluginHash(src)
	prev, err := os.ReadFile(pluginMark())
	markPluginLoaded(src)
	if err != nil || strings.TrimSpace(string(prev)) == sum {
		return // first run records the current files; unchanged means loaded
	}
	fmt.Println("Omadive's bar plugin was updated; restarting the Omarchy shell to load it")
	if out, err := exec.Command("omarchy", "restart", "shell").CombinedOutput(); err != nil {
		fmt.Println("  omarchy restart shell:", strings.TrimSpace(string(out)))
	}
}

func lineOf(text, needle string) string {
	for _, l := range strings.Split(text, "\n") {
		if strings.Contains(l, needle) {
			return l
		}
	}
	return ""
}

func pluginMark() string { return filepath.Join(stateDir(), "plugin-loaded") }

// markPluginLoaded records which plugin files the shell has loaded.
func markPluginLoaded(src string) {
	_ = os.MkdirAll(filepath.Dir(pluginMark()), 0o700)
	_ = os.WriteFile(pluginMark(), []byte(pluginHash(src)), 0o600)
}
