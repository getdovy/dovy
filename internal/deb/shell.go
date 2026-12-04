package deb

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/getdovy/dovy/internal/catalog"
)

// ShellDir holds each recipe's bash and zsh parts, which dovy's loaders
// (init.bash, init.zsh, shipped by dovy) run in every interactive shell.
// Fish needs no loader: it runs vendor_conf.d by itself. Plain package
// files, not conffiles: they go with the package.
const ShellDir = "/usr/share/dovy/shell"

// ShellPath is where a recipe's part for shell is installed.
func ShellPath(shell, recipe string) string {
	if shell == "fish" {
		return "/usr/share/fish/vendor_conf.d/dovy-" + recipe + ".fish"
	}
	return ShellDir + "/" + shell + "/" + recipe + "." + shell
}

// LoaderPath is the file a shell's startup file sources for dovy's parts;
// "" for fish, which needs none.
func LoaderPath(shell string) string {
	if shell == "fish" {
		return ""
	}
	return ShellDir + "/init." + shell
}

// WriteShell puts the recipe's [shell] parts under root, the package's tree.
func WriteShell(r *catalog.Recipe, root string) error {
	for _, sh := range catalog.Shells {
		body := strings.TrimSpace(r.Shell[sh])
		if body == "" {
			continue
		}
		p := filepath.Join(root, ShellPath(sh, r.Name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		text := "# " + r.Name + "'s " + sh + " setup, from its dovy recipe; removed with it.\n" + body + "\n"
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			return err
		}
	}
	return nil
}
