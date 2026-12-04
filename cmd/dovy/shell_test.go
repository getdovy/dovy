package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/catalog"
)

func TestShellSteps(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("ZDOTDIR", "")
	shellDir = t.TempDir()
	defer func() { shellDir = "/usr/share/dovy/shell" }()
	part := func(sh string) {
		os.MkdirAll(filepath.Join(shellDir, sh), 0o755)
		os.WriteFile(filepath.Join(shellDir, sh, "fzf."+sh), []byte("x\n"), 0o644)
	}
	fzf := &catalog.Recipe{Name: "fzf", Shell: map[string]string{"bash": "b", "zsh": "z", "fish": "f"}}
	plain := &catalog.Recipe{Name: "btop"}
	reasons := func(ps []apt.Action, rs ...*catalog.Recipe) string {
		var s []string
		for _, p := range shellSteps(rs, ps) {
			s = append(s, p.Reason)
		}
		return strings.Join(s, "; ")
	}

	t.Setenv("SHELL", "/bin/bash")
	part("bash")
	part("zsh")
	if got := reasons(nil, fzf); got != "echo '. /usr/share/dovy/shell/init.bash' >> ~/.bashrc" {
		t.Errorf("bash user: %q", got)
	}
	if got := reasons(nil, plain); got != "" {
		t.Errorf("a run without shell parts: %q", got)
	}
	// zsh installed now: its line too, the parts being there already
	if got := reasons([]apt.Action{{Op: "Inst", Name: "zsh"}}, plain); got != "echo '. /usr/share/dovy/shell/init.zsh' >> ~/.zshrc" {
		t.Errorf("zsh installed: %q", got)
	}
	// once the line is there, nothing
	os.WriteFile(filepath.Join(home, ".bashrc"), []byte("# mine\n. /usr/share/dovy/shell/init.bash\n"), 0o644)
	if got := reasons(nil, fzf); got != "" {
		t.Errorf("bash loads dovy already: %q", got)
	}
	// fish needs no line
	t.Setenv("SHELL", "/usr/bin/fish")
	if got := reasons(nil, fzf); got != "" {
		t.Errorf("fish user: %q", got)
	}
	// ZDOTDIR is where zsh reads .zshrc
	t.Setenv("SHELL", "/usr/bin/zsh")
	t.Setenv("ZDOTDIR", filepath.Join(home, ".config/zsh"))
	if got := reasons(nil, fzf); got != "echo '. /usr/share/dovy/shell/init.zsh' >> ~/.config/zsh/.zshrc" {
		t.Errorf("ZDOTDIR: %q", got)
	}
}
