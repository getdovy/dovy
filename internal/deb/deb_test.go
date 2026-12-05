package deb

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getdovy/dovy/internal/capability"
	"github.com/getdovy/dovy/internal/catalog"
)

func pfetch() *catalog.Recipe {
	return &catalog.Recipe{
		Name: "pfetch", Kind: catalog.UpstreamBinary, Version: "3.1.1",
		Maintainer: "hmwassim", Description: "Pretty system information tool",
		Install: map[string]string{"/usr/bin/pfetch": "pfetch", "/usr/share/doc/pfetch/README": "README"},
	}
}

func TestRelease(t *testing.T) {
	p := filepath.Join(t.TempDir(), "os-release")
	os.WriteFile(p, []byte("PRETTY_NAME=\"Debian GNU/Linux 13 (trixie)\"\nVERSION_ID=\"13\"\n"), 0o644)
	if n, err := Release(p); n != 13 || err != nil {
		t.Errorf("got %d %v", n, err)
	}
	os.WriteFile(p, []byte("ID=debian\n"), 0o644)
	if _, err := Release(p); err == nil {
		t.Error("no VERSION_ID accepted")
	}
}

func TestVersion(t *testing.T) {
	r := pfetch()
	if v := Version(r, 13); v != "3.1.1-1~dovy13" {
		t.Errorf("got %s", v)
	}
	r.Revision = 2
	if v := Version(r, 14); v != "3.1.1-2~dovy14" {
		t.Errorf("got %s", v)
	}
}

func TestControl(t *testing.T) {
	want := `Package: pfetch
Version: 3.1.1-1~dovy13
Architecture: amd64
Maintainer: hmwassim
Installed-Size: 7
Section: misc
Priority: optional
X-Dovy-Recipe: pfetch
Description: Pretty system information tool
`
	if got := Control(pfetch(), "3.1.1-1~dovy13", 7); got != want {
		t.Errorf("got:\n%s", got)
	}
}

func TestStageAndBuild(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	src, stage, out := t.TempDir(), t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(src, "pfetch"), []byte("#!/bin/sh\n"), 0o700)
	os.WriteFile(filepath.Join(src, "README"), []byte("doc\n"), 0o600)
	r := pfetch()
	if err := Stage(r, src, stage); err != nil {
		t.Fatal(err)
	}
	deb, err := Build(r, "3.1.1-1~dovy13", stage, out)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(deb) != "pfetch_3.1.1-1~dovy13_amd64.deb" {
		t.Errorf("name %s", deb)
	}
	b, _ := exec.Command("dpkg-deb", "-f", deb, "X-Dovy-Recipe", "Version").Output()
	if !strings.Contains(string(b), "X-Dovy-Recipe: pfetch") || !strings.Contains(string(b), "Version: 3.1.1-1~dovy13") {
		t.Errorf("fields:\n%s", b)
	}
	b, _ = exec.Command("dpkg-deb", "-c", deb).Output()
	for _, w := range []string{"-rwxr-xr-x root/root", "./usr/bin/pfetch", "-rw-r--r-- root/root", "./usr/share/doc/pfetch/README"} {
		if !strings.Contains(string(b), w) {
			t.Errorf("contents lack %q:\n%s", w, b)
		}
	}
}

func TestStageRefuses(t *testing.T) {
	src := t.TempDir()
	os.Symlink("/etc/passwd", filepath.Join(src, "pfetch"))
	r := pfetch()
	r.Install = map[string]string{"/usr/bin/pfetch": "pfetch"}
	if err := Stage(r, src, t.TempDir()); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("link: %v", err)
	}
	r.Install = map[string]string{"/usr/bin/x": "missing"}
	if err := Stage(r, src, t.TempDir()); err == nil || !strings.Contains(err.Error(), "not in the sources") {
		t.Errorf("missing: %v", err)
	}
}

func TestSetup(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	r := &catalog.Recipe{
		Name: "zram", Kind: catalog.Setup, Version: "1", Maintainer: "test",
		Description: "Compressed swap in RAM", Packages: []string{"systemd-zram-generator"},
		Files: []catalog.File{{Path: "/etc/systemd/zram-generator.conf.d/00-dovy.conf", Content: "\n[zram0]\n"}},
	}
	stage := t.TempDir()
	if err := Stage(r, "", stage); err != nil {
		t.Fatal(err)
	}
	deb, err := Build(r, Version(r, 13), stage, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(deb) != "dovy-zram_1-1~dovy13_all.deb" {
		t.Errorf("name %s", deb)
	}
	b, _ := exec.Command("dpkg-deb", "-f", deb, "Depends", "Architecture").Output()
	if !strings.Contains(string(b), "Depends: systemd-zram-generator") || !strings.Contains(string(b), "Architecture: all") {
		t.Errorf("fields:\n%s", b)
	}
	b, _ = exec.Command("dpkg-deb", "--ctrl-tarfile", deb).Output()
	if !strings.Contains(string(b), "/etc/systemd/zram-generator.conf.d/00-dovy.conf") {
		t.Error("conffiles missing")
	}
	b, _ = exec.Command("dpkg-deb", "--fsys-tarfile", deb).Output()
	if !strings.Contains(string(b), "[zram0]\n") || strings.Contains(string(b), "\n\n[zram0]") {
		t.Error("drop-in content")
	}
}

// Every file a build puts under /etc is a conffile, so dpkg keeps a user's
// edits (sway's /etc/sway/config came from its build.sh and was overwritten
// on every install); links are not, nor is dovy's own apt pin.
func TestBuiltConffiles(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	r := &catalog.Recipe{Name: "sway", Kind: catalog.UpstreamBuild, Version: "1.12", Maintainer: "test",
		Description: "Tiling Wayland compositor", Replaces: []string{"sway"}}
	stage := t.TempDir()
	pin, _ := r.PinFile()
	for _, f := range []string{"/etc/sway/config", "/etc/sway/config.d/50-systemd-user.conf", "/usr/bin/sway", pin} {
		if err := os.MkdirAll(filepath.Join(stage, filepath.Dir(f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stage, f), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("config", filepath.Join(stage, "etc/sway/link")); err != nil {
		t.Fatal(err)
	}
	deb, err := Build(r, Version(r, 13), stage, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	got, err := exec.Command("sh", "-c", "dpkg-deb --ctrl-tarfile "+deb+" | tar -xO ./conffiles").Output()
	if err != nil {
		t.Fatal(err)
	}
	want := "/etc/sway/config\n/etc/sway/config.d/50-systemd-user.conf\n"
	if string(got) != want {
		t.Errorf("conffiles %q, want %q", got, want)
	}
}

// Nothing under /etc: no conffiles file at all.
func TestNoConffiles(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	r := &catalog.Recipe{Name: "btop", Kind: catalog.UpstreamBuild, Version: "1.4.8", Maintainer: "test", Description: "Resource monitor"}
	stage := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stage, "usr/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "usr/bin/btop"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	deb, err := Build(r, Version(r, 13), stage, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := exec.Command("sh", "-c", "dpkg-deb --ctrl-tarfile "+deb+" | tar -t").Output(); strings.Contains(string(b), "conffiles") {
		t.Errorf("conffiles in %s", b)
	}
}

// A plan's stub holds only the control file.
func TestStub(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	r := &catalog.Recipe{Name: "zram", Kind: catalog.Setup, Version: "1", Maintainer: "test", Description: "d",
		Files: []catalog.File{{Path: "/etc/x.d/a.conf", Content: "a"}}}
	if _, err := Build(r, "1-1~dovy13", t.TempDir(), t.TempDir()); err != nil {
		t.Error(err)
	}
}

func TestControlCapability(t *testing.T) {
	r := capability.BackportsRecipe("x")
	c := Control(r, "1-1~dovy13", 1)
	for _, w := range []string{"Package: dovy-backports\n", "Architecture: all\n", "X-Dovy-Capability: backports\n"} {
		if !strings.Contains(c, w) {
			t.Errorf("lacks %q:\n%s", w, c)
		}
	}
	m := &catalog.Recipe{Name: "mesa", Kind: catalog.Setup, Packages: []string{"libgbm1"}, Conflicts: []string{"dovy-mesa-backports"}}
	if c := Control(m, "1-1~dovy13", 1); !strings.Contains(c, "Depends: libgbm1 (>= 0)\nConflicts: dovy-mesa-backports\n") {
		t.Errorf("relations:\n%s", c)
	}
}

func TestControlReplaces(t *testing.T) {
	r := &catalog.Recipe{Name: "firefox", Kind: catalog.VendorRepository, Maintainer: "t", Description: "Firefox",
		Packages: []string{"firefox"}, Replaces: []string{"firefox-esr"}, Replaced: []string{"firefox-esr manual"}}
	got := control(r, "1-1~dovy13", 1, []string{"libc6"})
	for _, want := range []string{"Depends: firefox (>= 0), libc6\n", "Conflicts: firefox-esr (>= 0)\n", "X-Dovy-Replaced: firefox-esr manual\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	y := &catalog.Recipe{Name: "yad", Kind: catalog.UpstreamBuild, Replaces: []string{"yad"}}
	if c := Conflicts(y); len(c) != 0 {
		t.Errorf("same name conflicts: %v", c)
	}
}

func TestControlBundle(t *testing.T) {
	r := &catalog.Recipe{Name: "dovy-defaults", Kind: catalog.Bundle, Maintainer: "t", Description: "Baseline",
		Recommends: []string{"dovy-zram", "dovy-bash"}, Release: "catalog-2026.11.11.1"}
	got := Control(r, "1-1~dovy13", 0)
	for _, want := range []string{"Package: dovy-defaults\n", "Architecture: all\n", "Recommends: dovy-zram, dovy-bash\n", "X-Dovy-Release: catalog-2026.11.11.1\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	y := &catalog.Recipe{Name: "yad", Kind: catalog.UpstreamBuild, Replaces: []string{"yad"}}
	if p, c := y.PinFile(); p != "/etc/apt/preferences.d/dovy-yad.pref" || !strings.Contains(c, "Pin: release l=dovy\nPin-Priority: 1001") {
		t.Errorf("pin: %s %q", p, c)
	}
}

func TestStageDirectory(t *testing.T) {
	src, stage := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(src, "nvim", "bin"), 0o755)
	os.MkdirAll(filepath.Join(src, "nvim", "share"), 0o755)
	os.WriteFile(filepath.Join(src, "nvim", "bin", "nvim"), []byte("x"), 0o755)
	os.WriteFile(filepath.Join(src, "nvim", "share", "a.vim"), []byte("x"), 0o644)
	os.Symlink("../share/a.vim", filepath.Join(src, "nvim", "bin", "link"))
	r := &catalog.Recipe{Name: "neovim", Install: map[string]string{"/usr/lib/nvim": "nvim"}}
	if err := Stage(r, src, stage); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(stage, "usr/lib/nvim/bin/nvim")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("exec: %v %v", fi, err)
	}
	if l, _ := os.Readlink(filepath.Join(stage, "usr/lib/nvim/bin/link")); l != "../share/a.vim" {
		t.Errorf("link %q", l)
	}
	os.Symlink("/etc/passwd", filepath.Join(src, "nvim", "bad"))
	if err := Stage(r, src, t.TempDir()); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("outside link: %v", err)
	}
}

func TestStageLinks(t *testing.T) {
	src, stage := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(src, "zig"), 0o755)
	os.WriteFile(filepath.Join(src, "zig", "zig"), []byte("x"), 0o755)
	r := &catalog.Recipe{Name: "zig", Install: map[string]string{"/usr/lib/zig": "zig"}, Links: map[string]string{"/usr/bin/zig": "/usr/lib/zig/zig"}}
	if err := Stage(r, src, stage); err != nil {
		t.Fatal(err)
	}
	if l, _ := os.Readlink(filepath.Join(stage, "usr/bin/zig")); l != "/usr/lib/zig/zig" {
		t.Errorf("link %q", l)
	}
}

func TestVersionLocal(t *testing.T) {
	r := &catalog.Recipe{Version: "1", Input: "20261120153000"}
	if v := Version(r, 13); v != "1+20261120153000-1~dovy13" {
		t.Errorf("got %s", v)
	}
}

// The setup steps' fingerprint is stamped, so an upgrade can tell they changed.
func TestControlSetup(t *testing.T) {
	r := &catalog.Recipe{Name: "fzf", Kind: catalog.UpstreamBinary, Version: "0.75.0", Maintainer: "m", Description: "d",
		UserNotes: "echo hi"}
	if got := Control(r, "0.75.0-1~dovy13", 1); !strings.Contains(got, "X-Dovy-Setup: "+r.SetupHash()+"\n") {
		t.Errorf("no X-Dovy-Setup:\n%s", got)
	}
	r.UserNotes = ""
	if got := Control(r, "0.75.0-1~dovy13", 1); strings.Contains(got, "X-Dovy-Setup") {
		t.Errorf("X-Dovy-Setup without setup steps:\n%s", got)
	}
}

// A recipe's [shell] parts are files of its package: bash and zsh under
// dovy's folder, fish where fish finds them itself.
func TestShellFiles(t *testing.T) {
	r := &catalog.Recipe{Name: "fzf", Kind: catalog.Setup, Version: "1", Maintainer: "m", Description: "d", Debian: []int{13},
		Shell: map[string]string{"bash": `eval "$(fzf --bash)"`, "fish": "fzf --fish | source"}}
	stage, out := t.TempDir(), t.TempDir()
	d, err := Build(r, "1-1~dovy13", stage, out)
	if err != nil {
		t.Fatal(err)
	}
	list, err := exec.Command("dpkg-deb", "-c", d).Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"./usr/share/dovy/shell/bash/fzf.bash", "./usr/share/fish/vendor_conf.d/dovy-fzf.fish"} {
		if !strings.Contains(string(list), p) {
			t.Errorf("package lacks %s:\n%s", p, list)
		}
	}
	if strings.Contains(string(list), "/zsh/") {
		t.Error("a zsh part without a zsh entry")
	}
	b, _ := os.ReadFile(filepath.Join(stage, "usr/share/dovy/shell/bash/fzf.bash"))
	if !strings.HasSuffix(string(b), "\neval \"$(fzf --bash)\"\n") {
		t.Errorf("bash part: %q", b)
	}
	if LoaderPath("zsh") != "/usr/share/dovy/shell/init.zsh" || LoaderPath("fish") != "" {
		t.Error("loader paths")
	}
}
