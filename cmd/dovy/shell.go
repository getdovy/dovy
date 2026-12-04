package main

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/deb"
	"github.com/getdovy/dovy/internal/ui"
)

// Bash and zsh load dovy's shell parts through one line in their startup
// file, shown as a single command when it is missing; fish needs none.

var shellDir = deb.ShellDir // tests point it elsewhere

// startupFile: the file an interactive shell of this user runs.
func startupFile(shell string) string {
	home, _ := os.UserHomeDir()
	if d := os.Getenv("ZDOTDIR"); shell == "zsh" && d != "" {
		return filepath.Join(d, ".zshrc")
	}
	return filepath.Join(home, "."+shell+"rc")
}

// loadsDovy: the shell's startup file sources dovy's loader.
func loadsDovy(shell string) bool {
	b, err := os.ReadFile(startupFile(shell))
	return err == nil && strings.Contains(string(b), deb.LoaderPath(shell))
}

// partsFor: some installed recipe has a part for shell.
func partsFor(shell string) bool {
	m, _ := filepath.Glob(filepath.Join(shellDir, shell, "*."+shell))
	return len(m) > 0
}

// loaderLine is the one command that makes shell load dovy's parts.
func loaderLine(shell string) string {
	file := startupFile(shell)
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(file, home+"/") {
		file = "~" + strings.TrimPrefix(file, home)
	}
	return "echo '. " + deb.LoaderPath(shell) + "' >> " + file
}

// shellSteps: the loader line for the user's own shell when this run brings
// parts for it, and for a shell this run installs when it has parts; each
// only while its startup file does not load them yet.
func shellSteps(rs []*catalog.Recipe, actions []apt.Action) []ui.Pair {
	installed := map[string]bool{}
	for _, x := range actions {
		if x.Op == "Inst" && x.Old == "" {
			installed[x.Name] = true
		}
	}
	brings := map[string]bool{}
	for _, r := range rs {
		for sh := range r.Shell {
			brings[sh] = true
		}
	}
	current := filepath.Base(os.Getenv("SHELL"))
	var out []ui.Pair
	for _, sh := range []string{"bash", "zsh"} {
		if ((sh == current && brings[sh]) || installed[sh]) && partsFor(sh) && !loadsDovy(sh) {
			out = append(out, ui.Pair{Item: "shell", Reason: loaderLine(sh)})
		}
	}
	return out
}

// shellNotes, for dovy check: every installed shell with dovy parts that
// does not load them.
func shellNotes() []string {
	var out []string
	for _, sh := range []string{"bash", "zsh"} {
		if _, err := os.Stat("/usr/bin/" + sh); err == nil && partsFor(sh) && !loadsDovy(sh) {
			out = append(out, sh)
		}
	}
	return out
}
