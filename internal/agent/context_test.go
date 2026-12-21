package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCatalogResolvesLongestKnownRoute(t *testing.T) {
	c, err := ParseCatalog([]byte(`{"commands":[
		{"route":"omarchy region","group":"region"},
		{"route":"omarchy region set","group":"region","requires_sudo":true},
		{"route":"omarchy region set preview","group":"region"},
		{"route":"omarchy region set preview modes","group":"region"},
		{"route":"omarchy region private","group":"region","hidden":true},
		{"route":"omarchy setup factory reset","group":"setup",
		 "routes":["omarchy setup factory reset","omarchy region factory reset","omarchy region wipe"]},
		{"route":"omarchy region formats","group":"region"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"region set", "omarchy region set global", "region private xyz",
		"region factory reset", "region factory-reset", "region wipe",
		"region set 'preview modes'",
	} {
		if argv, err := c.Resolve(line); err == nil {
			t.Errorf("resolved denied command %q to %q", line, argv)
		}
	}
	for _, line := range []string{"region", "region formats en-DK", "region set preview global"} {
		argv, err := c.Resolve(line)
		if err != nil || strings.Join(argv, " ") != "omarchy "+line {
			t.Errorf("failed to resolve %q: %q, %v", line, argv, err)
		}
	}
	if c.Len() != 4 || c.Prompt() != "region\nregion formats\nregion set preview\nregion set preview modes" {
		t.Errorf("denied commands leaked into prompt: %q", c.Prompt())
	}
}

func TestLoadCatalogIncludesHiddenRoutesForDenial(t *testing.T) {
	dir := t.TempDir()
	const fake = `#!/bin/sh
[ "$*" = "commands --all --json" ] || exit 1
printf '%s' '[{"route":"omarchy region"},{"route":"omarchy region hidden","hidden":true}]'
`
	if err := os.WriteFile(filepath.Join(dir, "omarchy"), []byte(fake), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	c, err := LoadCatalog(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Resolve("region hidden"); err == nil || c.Prompt() != "region" {
		t.Fatal("hidden command inherited parent permissions")
	}
}
