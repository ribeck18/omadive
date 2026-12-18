package agent

import (
	"bufio"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
)

// App is a launchable desktop entry.
type App struct {
	ID       string // desktop file id, e.g. "chromium.desktop"
	Name     string
	Generic  string
	Keywords []string
	WMClass  string
	Exec     string
}

// LoadApps indexes .desktop files from the XDG data dirs (user dirs win).
func LoadApps() []App {
	var dirs []string
	home, _ := os.UserHomeDir()
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		dirs = append(dirs, d)
	} else {
		dirs = append(dirs, filepath.Join(home, ".local", "share"))
	}
	sys := os.Getenv("XDG_DATA_DIRS")
	if sys == "" {
		sys = "/usr/local/share:/usr/share"
	}
	dirs = append(dirs, strings.Split(sys, ":")...)
	dirs = append(dirs, "/var/lib/flatpak/exports/share", filepath.Join(home, ".local/share/flatpak/exports/share"))

	seen := map[string]bool{}
	var apps []App
	for _, d := range dirs {
		root := filepath.Join(d, "applications")
		_ = filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() || !strings.HasSuffix(p, ".desktop") {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			id := strings.ReplaceAll(rel, string(filepath.Separator), "-")
			if seen[id] {
				return nil
			}
			seen[id] = true
			if a, ok := parseDesktop(p, id); ok {
				apps = append(apps, a)
			}
			return nil
		})
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].Name < apps[j].Name })
	return apps
}

func parseDesktop(path, id string) (App, bool) {
	f, err := os.Open(path)
	if err != nil {
		return App{}, false
	}
	defer f.Close()
	a := App{ID: id}
	inMain := false
	hidden := false
	typ := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			inMain = line == "[Desktop Entry]"
			continue
		}
		if !inMain {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "Name":
			a.Name = v
		case "GenericName":
			a.Generic = v
		case "Keywords":
			for _, kw := range strings.Split(v, ";") {
				if kw = strings.TrimSpace(kw); kw != "" {
					a.Keywords = append(a.Keywords, kw)
				}
			}
		case "StartupWMClass":
			a.WMClass = v
		case "Exec":
			a.Exec = v
		case "NoDisplay", "Hidden":
			if strings.EqualFold(v, "true") {
				hidden = true
			}
		case "Type":
			typ = v
		}
	}
	if hidden || a.Name == "" || (typ != "" && typ != "Application") {
		return App{}, false
	}
	return a, true
}

func normalize(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// FindApp returns the best match for a spoken app name and a confidence
// score in [0,1]. Exact name matches score 1.
func FindApp(apps []App, query string) (App, float64) {
	q := normalize(query)
	if q == "" {
		return App{}, 0
	}
	var best App
	bestScore := 0.0
	for _, a := range apps {
		s := 0.0
		name := normalize(a.Name)
		idBase := normalize(strings.TrimSuffix(a.ID, ".desktop"))
		switch {
		case name == q || idBase == q:
			s = 1
		case normalize(a.WMClass) == q:
			s = 0.95
		case strings.HasPrefix(name, q) && len(q) >= 3:
			s = 0.85
		case strings.Contains(name, q) && len(q) >= 4:
			s = 0.7
		case normalize(a.Generic) == q:
			s = 0.65
		default:
			for _, kw := range a.Keywords {
				if normalize(kw) == q {
					s = 0.6
					break
				}
			}
		}
		// Prefer shorter names on ties ("Spotify" over "Spotify (Web)").
		if s > bestScore || (s == bestScore && s > 0 && len(a.Name) < len(best.Name)) {
			best, bestScore = a, s
		}
	}
	return best, bestScore
}

// WindowPattern is what omarchy-launch-or-focus matches against window
// classes/titles to decide whether the app is already open.
func (a App) WindowPattern() string {
	if a.WMClass != "" {
		return a.WMClass
	}
	f := strings.Fields(a.Exec)
	if len(f) > 0 {
		return filepath.Base(f[0])
	}
	return strings.TrimSuffix(a.ID, ".desktop")
}
