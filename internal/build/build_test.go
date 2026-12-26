package build

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/deb"
	"github.com/getdovy/dovy/internal/repo"
	"github.com/getdovy/dovy/internal/sandbox"
)

// pfetch matches dovy-catalog's recipes/pfetch/recipe.toml.
const pfetch = `name = "pfetch"
description = "Pretty system information tool, Rust rewrite of pfetch"
kind = "upstream-binary"
version = "3.1.1"
maintainer = "hmwassim"
debian = [13]

[[source]]
url = "https://github.com/Gobidev/pfetch-rs/releases/download/v3.1.1/pfetch-linux-musl-x86_64.tar.gz"
sha256 = "1816aa30f763856403b1a4d91f73ffd79e96d3a0a5cef6f305f025253f6a3a6c"

[install]
"/usr/bin/pfetch" = "pfetch"
`

// TestPfetch downloads, uses sudo and writes /var/lib/dovy/repo: run only in a
// disposable Debian 13 system.
func TestPfetch(t *testing.T) {
	if os.Getenv("DOVY_INTEGRATION") != "1" {
		t.Skip("set DOVY_INTEGRATION=1 in a disposable Debian 13 system")
	}
	r := &catalog.Recipe{}
	if _, err := toml.Decode(pfetch, r); err != nil {
		t.Fatal(err)
	}
	release, err := deb.Release("/etc/os-release")
	if err != nil {
		t.Fatal(err)
	}
	cache, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	p, err := Recipe(r, release, cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Publish(repo.Dir, []string{p}, repo.Sudo); err != nil {
		t.Fatal(err)
	}

	run := func(name string, args ...string) string {
		b, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, b)
		}
		t.Logf("$ %s %s\n%s", name, strings.Join(args, " "), b)
		return string(b)
	}
	want := func(out string, ws ...string) {
		t.Helper()
		for _, w := range ws {
			if !strings.Contains(out, w) {
				t.Errorf("lacks %q", w)
			}
		}
	}
	published := filepath.Join(repo.Dir, filepath.Base(p))
	want(run("dpkg-deb", "-f", published), "Package: pfetch", "Version: 3.1.1-1~dovy13", "X-Dovy-Recipe: pfetch")
	want(run("dpkg-deb", "-c", published), "-rwxr-xr-x root/root", "./usr/bin/pfetch")
	want(run("stat", "-c", "%U %a %n", repo.Dir, published, repo.Dir+"/Packages", repo.Dir+"/Release"),
		"root 755 "+repo.Dir+"\n", "root 644 "+published, "root 644 "+repo.Dir+"/Packages", "root 644 "+repo.Dir+"/Release")

	// apt, as the user, with a private configuration.
	apt := t.TempDir()
	list := filepath.Join(apt, "dovy.list")
	os.WriteFile(list, []byte("deb [trusted=yes] file:"+repo.Dir+" ./\n"), 0o644)
	os.MkdirAll(filepath.Join(apt, "lists", "partial"), 0o755)
	os.MkdirAll(filepath.Join(apt, "archives", "partial"), 0o755)
	opts := []string{
		"-o", "Dir::Etc::SourceList=" + list, "-o", "Dir::Etc::SourceParts=/nonexistent",
		"-o", "Dir::State::Lists=" + filepath.Join(apt, "lists"), "-o", "Dir::Cache=" + apt,
		"-o", "Dir::Cache::Archives=" + filepath.Join(apt, "archives"),
		"-o", "Debug::NoLocking=1",
	}
	run("apt-get", append(opts, "update")...)
	want(run("apt-cache", append(opts, "show", "pfetch")...), "Version: 3.1.1-1~dovy13", "X-Dovy-Recipe: pfetch")
	want(run("apt-cache", append(opts, "policy", "pfetch")...), "Candidate: 3.1.1-1~dovy13")
	want(run("apt-cache", append(opts, "policy")...), "o=dovy,a=dovy,n=dovy,l=dovy")
}

func TestRestamp(t *testing.T) {
	in := "Package: discord\nVersion: 1.0.168\nArchitecture: amd64\nDescription: Chat\n  for friends\n"
	out, err := Restamp(in, "discord", "1.0.168-1~dovy13", "discord")
	want := "Package: discord\nVersion: 1.0.168-1~dovy13\nArchitecture: amd64\nDescription: Chat\n  for friends\nX-Dovy-Recipe: discord\n"
	if err != nil || out != want {
		t.Errorf("got %v\n%s", err, out)
	}
	if _, err := Restamp(in, "slack", "1", "slack"); err == nil {
		t.Error("other package accepted")
	}
}

func TestVendor(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "v", "DEBIAN"), 0o755)
	os.MkdirAll(filepath.Join(dir, "v", "usr", "bin"), 0o755)
	os.WriteFile(filepath.Join(dir, "v", "DEBIAN", "control"), []byte("Package: discord\nVersion: 1.0.168\nArchitecture: amd64\nMaintainer: v\nDescription: d\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "v", "DEBIAN", "postinst"), []byte("#!/bin/sh\nrm -rf /home/*/.config/discord/Cache\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "v", "DEBIAN", "prerm"), []byte("#!/bin/sh\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "v", "usr", "bin", "discord"), []byte("x"), 0o755)
	src := filepath.Join(dir, "discord.deb")
	if b, err := exec.Command("dpkg-deb", "--root-owner-group", "-b", filepath.Join(dir, "v"), src).CombinedOutput(); err != nil {
		t.Fatalf("%s", b)
	}
	b, _ := os.ReadFile(src)
	h := sha256.Sum256(b)
	cache := t.TempDir()
	os.MkdirAll(filepath.Join(cache, "sources"), 0o755)
	os.WriteFile(filepath.Join(cache, "sources", hex.EncodeToString(h[:])), b, 0o644) // cached: no network
	r := &catalog.Recipe{Name: "discord", Kind: catalog.UpstreamBinary, Version: "1.0.168",
		Sources:  []catalog.Source{{URL: "https://example.org/discord.deb", SHA256: hex.EncodeToString(h[:])}},
		Scripts:  map[string]string{"postinst": "#!/bin/sh\nupdate-desktop-database -q || true\n", "prerm": ""},
		Packages: []string{"libasound2t64"}}
	d, err := Recipe(r, 13, cache)
	if err != nil {
		t.Fatal(err)
	}
	if dep, _ := exec.Command("dpkg-deb", "-f", d, "Depends").Output(); strings.TrimSpace(string(dep)) != "libasound2t64" {
		t.Errorf("Depends: %s", dep)
	}
	f, _ := exec.Command("dpkg-deb", "-f", d, "Version", "X-Dovy-Recipe").Output()
	if string(f) != "Version: 1.0.168-1~dovy13\nX-Dovy-Recipe: discord\n" {
		t.Errorf("fields:\n%s", f)
	}
	ctl, _ := exec.Command("dpkg-deb", "-I", d).Output()
	if strings.Contains(string(ctl), "prerm") || !strings.Contains(string(ctl), "postinst") {
		t.Errorf("scripts:\n%s", ctl)
	}
	post, _ := exec.Command("sh", "-c", "dpkg-deb --ctrl-tarfile "+d+" | tar -xO ./postinst").Output()
	if strings.Contains(string(post), "/home") {
		t.Error("vendor postinst kept")
	}
}

func TestInstalledSize(t *testing.T) {
	root := t.TempDir()
	for p, n := range map[string]int{"DEBIAN/control": 5000, "usr/bin/op": 3000, "usr/share/doc/op/copyright": 10} {
		os.MkdirAll(filepath.Join(root, filepath.Dir(p)), 0o755)
		os.WriteFile(filepath.Join(root, p), make([]byte, n), 0o644)
	}
	os.Symlink("op", filepath.Join(root, "usr/bin/1password"))
	// op 3 KiB + copyright 1 KiB + usr, usr/bin, usr/share, usr/share/doc, usr/share/doc/op + the link
	if n, err := installedSize(root); err != nil || n != 3+1+5+1 {
		t.Errorf("got %d, %v; want 10", n, err)
	}
}

func TestParseDsc(t *testing.T) {
	dsc := `-----BEGIN PGP SIGNED MESSAGE-----

Format: 3.0 (quilt)
Source: btop
Checksums-Sha256:
 23d182c4efd5836f1a3cdd20004e72d09ee06b26ff9edf762b586063f7a73dd3 1279763 btop_1.4.7.orig.tar.gz
 229fa7b992773d61e26deb5753513b4fd4b2a9446537e9c5bf2f2b2076f227ea 7316 btop_1.4.7-1.debian.tar.xz
Files:
 3130043ee82bcf04a48dac253fc2e6cb 1279763 btop_1.4.7.orig.tar.gz
`
	f, err := ParseDsc(dsc)
	if err != nil || len(f) != 2 || f["btop_1.4.7-1.debian.tar.xz"] != "229fa7b992773d61e26deb5753513b4fd4b2a9446537e9c5bf2f2b2076f227ea" {
		t.Fatalf("got %v, %v", f, err)
	}
	list, err := parseDsc(dsc)
	if err != nil || len(list) != 2 || list[0].Size != 1279763 || list[1].Size != 7316 || list[0].Name != "btop_1.4.7.orig.tar.gz" {
		t.Errorf("sizes: %+v, %v", list, err)
	}
	for _, bad := range []string{
		"Checksums-Sha256:\n 23d182c4efd5836f1a3cdd20004e72d09ee06b26ff9edf762b586063f7a73dd3 1 ../x\n",
		"Checksums-Sha256:\n zz 1 x\n",
		"Source: x\n",
	} {
		if _, err := ParseDsc(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestMerge(t *testing.T) {
	c := "Package: firefox\nConflicts: foo\nVersion: 1\n"
	if got := merge(c, "Conflicts", []string{"firefox-esr"}); !strings.Contains(got, "Conflicts: firefox-esr, foo\n") {
		t.Errorf("got %q", got)
	}
	if got := merge("Package: x\n", "Conflicts", []string{"y"}); got != "Package: x\nConflicts: y\n" {
		t.Errorf("got %q", got)
	}
	if got := merge("Depends: a,\n b\n", "Depends", []string{"x"}); got != "Depends: x, a,\n b\n" {
		t.Errorf("folded field: got %q", got)
	}
	if got := merge(c, "Conflicts", nil); got != c {
		t.Errorf("got %q", got)
	}
}

func TestReadDepends(t *testing.T) {
	p := filepath.Join(t.TempDir(), "depends")
	os.WriteFile(p, []byte("shlibs:Depends=libc6 (>= 2.34), libgtk-3-0t64 (>= 3.24)\n"), 0o644)
	d, err := readDepends(p)
	if err != nil || strings.Join(d, "|") != "libc6 (>= 2.34)|libgtk-3-0t64 (>= 3.24)" {
		t.Errorf("got %v, %v", d, err)
	}
	os.WriteFile(p, nil, 0o644)
	if d, err := readDepends(p); err != nil || d != nil {
		t.Errorf("empty: got %v, %v", d, err)
	}
}

func fakeDeb(t *testing.T, cache, pkg string) catalog.Source {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "DEBIAN"), 0o755)
	os.MkdirAll(filepath.Join(dir, "boot"), 0o755)
	os.WriteFile(filepath.Join(dir, "DEBIAN", "control"), []byte("Package: "+pkg+"\nVersion: 7.2.12-1~bpo13+1+dovy1\nArchitecture: amd64\nMaintainer: v\nDescription: d\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "boot", pkg), []byte(pkg), 0o644)
	src := filepath.Join(t.TempDir(), pkg+".deb")
	if b, err := exec.Command("dpkg-deb", "--root-owner-group", "-b", dir, src).CombinedOutput(); err != nil {
		t.Fatalf("%s", b)
	}
	b, _ := os.ReadFile(src)
	h := sha256.Sum256(b)
	os.MkdirAll(filepath.Join(cache, "sources"), 0o755)
	os.WriteFile(filepath.Join(cache, "sources", hex.EncodeToString(h[:])), b, 0o644)
	return catalog.Source{URL: "https://example.org/" + pkg + ".deb", SHA256: hex.EncodeToString(h[:])}
}

func TestParts(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	cache := t.TempDir()
	r := &catalog.Recipe{Name: "kernel-dovy", Kind: catalog.UpstreamBinary, Version: "7.2.12", Maintainer: "t", Description: "Kernel",
		Sources: []catalog.Source{fakeDeb(t, cache, "linux-image-7.2.12-dovy"), fakeDeb(t, cache, "linux-headers-7.2.12-dovy")}}
	parts, meta, err := Parts(r, 13, cache)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 2 || parts[0].Package != "linux-image-7.2.12-dovy" || parts[1].Version != "7.2.12-1~dovy13" {
		t.Fatalf("parts %+v", parts)
	}
	f, _ := exec.Command("dpkg-deb", "-f", parts[0].Path, "Package", "Version", "X-Dovy-Recipe").Output()
	if string(f) != "Package: linux-image-7.2.12-dovy\nVersion: 7.2.12-1~dovy13\nX-Dovy-Recipe: kernel-dovy\n" {
		t.Errorf("part:\n%s", f)
	}
	f, _ = exec.Command("dpkg-deb", "-f", meta, "Package", "Depends").Output()
	if string(f) != "Package: kernel-dovy\nDepends: linux-image-7.2.12-dovy (= 7.2.12-1~dovy13), linux-headers-7.2.12-dovy (= 7.2.12-1~dovy13)\n" {
		t.Errorf("meta:\n%s", f)
	}
	r.Sources[1] = r.Sources[0]
	if _, _, err := Parts(r, 13, cache); err == nil || !strings.Contains(err.Error(), "given twice") {
		t.Errorf("duplicate: %v", err)
	}
}

func TestVendorDefaults(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	cache := t.TempDir()
	src := fakeDeb(t, cache, "slack-desktop")
	r := &catalog.Recipe{Name: "slack-desktop", Kind: catalog.UpstreamBinary, Version: "4.53.283", Sources: []catalog.Source{src},
		Files: []catalog.File{{Path: "/etc/default/slack", Content: "\nrepo_add_once=\"false\"\n"}}}
	d, err := Recipe(r, 13, cache)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := exec.Command("sh", "-c", "dpkg-deb --fsys-tarfile "+d+" | tar -xO ./etc/default/slack").Output()
	cf, _ := exec.Command("sh", "-c", "dpkg-deb --ctrl-tarfile "+d+" | tar -xO ./conffiles").Output()
	if string(body) != "repo_add_once=\"false\"\n" || string(cf) != "/etc/default/slack\n" {
		t.Errorf("file %q conffiles %q", body, cf)
	}
}

func TestTidyConffiles(t *testing.T) {
	raw := t.TempDir()
	cf := filepath.Join(raw, "DEBIAN", "conffiles")
	if err := os.MkdirAll(filepath.Dir(cf), 0o755); err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{"\n": "", "/etc/a\n\n/etc/b": "/etc/a\n/etc/b\n"} {
		if err := os.WriteFile(cf, []byte(in), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := tidyConffiles(raw); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(cf)
		if want == "" && !errors.Is(err, os.ErrNotExist) || want != "" && string(got) != want {
			t.Errorf("%q: got %q, %v", in, got, err)
		}
	}
}

// A repacked repository's recipe: packages after its own go to Depends.
func TestRepackDepends(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	cache := t.TempDir()
	src := fakeDeb(t, cache, "mullvad-vpn")
	r := &catalog.Recipe{Name: "mullvad-vpn", Kind: catalog.VendorRepository, Version: "2026.5",
		Repo: &catalog.Repository{Name: "mullvad", Repack: true}, Packages: []string{"mullvad-vpn", "libnss3", "libgbm1"}}
	d, err := Repack(r, filepath.Join(cache, "sources", src.SHA256), "2026.5-1~dovy13", cache)
	if err != nil {
		t.Fatal(err)
	}
	if dep, _ := exec.Command("dpkg-deb", "-f", d, "Depends").Output(); strings.TrimSpace(string(dep)) != "libnss3, libgbm1" {
		t.Errorf("Depends: %s", dep)
	}
}

func TestLocalFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	r := &catalog.Recipe{Name: "fonts-windows", Kind: catalog.LocalBuild, Local: &catalog.Local{Path: "~/Downloads/fonts-ms", Match: []string{"*.ttf", "*.otf"}}}
	if root, files, stamp, err := LocalFiles(r); err != nil || len(files) != 0 || stamp != "" || root != filepath.Join(home, "Downloads/fonts-ms") {
		t.Fatalf("no folder: %q %v %q %v", root, files, stamp, err)
	}
	dir := filepath.Join(home, "Downloads", "fonts-ms")
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	t0 := time.Date(2026, 11, 20, 15, 30, 0, 0, time.UTC)
	for i, n := range []string{"arial.ttf", "SEGOEUI.TTF", "sub/aptos.otf", "readme.txt"} {
		p := filepath.Join(dir, n)
		os.WriteFile(p, []byte(n), 0o644)
		os.Chtimes(p, t0, t0.Add(time.Duration(i)*time.Minute))
	}
	os.Symlink(filepath.Join(dir, "arial.ttf"), filepath.Join(dir, "link.ttf")) // not taken
	for _, d := range []string{filepath.Join(dir, "sub"), dir} {
		os.Chtimes(d, t0, t0)
	}
	_, files, stamp, err := LocalFiles(r)
	if err != nil || strings.Join(files, " ") != "SEGOEUI.TTF arial.ttf sub/aptos.otf" {
		t.Fatalf("files %v %v", files, err)
	}
	if stamp != "20261120153200" { // aptos.otf, the newest taken; readme.txt does not count
		t.Errorf("stamp %q", stamp)
	}
	// Removing a file changes its folder: the stamp moves on.
	os.Remove(filepath.Join(dir, "sub", "aptos.otf"))
	os.Chtimes(filepath.Join(dir, "sub"), t0, t0.Add(time.Hour))
	if _, files, stamp, _ := LocalFiles(r); len(files) != 2 || stamp != "20261120163000" {
		t.Errorf("after removal: %v %q", files, stamp)
	}
}

func TestSuite(t *testing.T) {
	b := &sandbox.Box{Codename: "trixie"}
	if got := suite(&catalog.Recipe{Kind: catalog.UpstreamBuild}, b); got != "" {
		t.Errorf("stable: %q", got)
	}
	if got := suite(&catalog.Recipe{Kind: catalog.UpstreamBuild, Requires: []string{"components", "backports"}}, b); got != " -t trixie-backports" {
		t.Errorf("backports: %q", got)
	}
}
