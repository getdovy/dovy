package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The manual and completions are written by hand: every command must appear in each.
func TestPackagingNamesEveryCommand(t *testing.T) {
	files := map[string]func(cmd string) string{ // a pattern naming cmd
		"../../packaging/dovy.1":                func(c string) string { return `(?m)^\.B[IR]? ` + c + `\b` },
		"../../packaging/completions/dovy.bash": func(c string) string { return `\b` + c + `\b` },
		"../../packaging/completions/_dovy":     func(c string) string { return `'` + c + `:` },
		"../../packaging/completions/dovy.fish": func(c string) string { return `-a ` + c + ` ` },
	}
	for path, form := range files {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for c := range commands {
			if !regexp.MustCompile(form(c)).Match(b) {
				t.Errorf("%s does not name the command %s", path, c)
			}
		}
	}
	man, _ := os.ReadFile("../../packaging/dovy.1")
	for _, opt := range []string{`\-\-help`, `\-\-version`, `\-\-all`, `\-\-installed`, `\-\-updates`, `\-\-orphaned`, `\-\-recipe`, `\-\-diff`} {
		if !strings.Contains(string(man), opt) {
			t.Errorf("dovy.1 does not name %s", strings.ReplaceAll(opt, `\`, ""))
		}
	}
}

// The package ships the loaders that the line in ~/.bashrc and ~/.zshrc sources.
func TestPackagingShipsShellLoaders(t *testing.T) {
	script, err := os.ReadFile("../../packaging/build-deb.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, sh := range []string{"bash", "zsh"} {
		b, err := os.ReadFile("../../packaging/shell/init." + sh)
		if err != nil || !strings.Contains(string(b), "/usr/share/dovy/shell/"+sh+"/*."+sh) {
			t.Errorf("init.%s: %v %q", sh, err, b)
		}
		if !strings.Contains(string(script), "packaging/shell/init."+sh) {
			t.Errorf("build-deb.sh does not install init.%s", sh)
		}
	}
}
