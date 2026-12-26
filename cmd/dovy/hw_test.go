package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/catalog"
)

func fakeGPU(t *testing.T, vendor string) {
	t.Helper()
	root := t.TempDir()
	d := filepath.Join(root, "sys/bus/pci/devices/0000:01:00.0")
	os.MkdirAll(d, 0o755)
	for f, v := range map[string]string{"vendor": "0x" + vendor, "device": "0x1e04", "class": "0x030000"} {
		os.WriteFile(filepath.Join(d, f), []byte(v), 0o644)
	}
	old := sysRoot
	sysRoot = root
	t.Cleanup(func() { sysRoot = old })
}

func TestUnavailable(t *testing.T) {
	rs := map[string]*catalog.Recipe{
		"nvidia": {Name: "nvidia", Hardware: "nvidia-turing"},
		"nvflux": {Name: "nvflux", Depends: []string{"nvidia"}},
		"zram":   {Name: "zram"},
	}
	fakeGPU(t, "8086")
	if got := unavailable(rs["nvflux"], rs); got != "nvidia: no NVIDIA GPU" {
		t.Errorf("nvflux: %q", got)
	}
	if got := unavailable(rs["zram"], rs); got != "" {
		t.Errorf("zram: %q", got)
	}
	fakeGPU(t, "10de")
	if got := unavailable(rs["nvflux"], rs); got != "" {
		t.Errorf("with NVIDIA: %q", got)
	}
}

func TestOriginOf(t *testing.T) {
	d := t.TempDir()
	os.WriteFile(filepath.Join(d, "developer.download.nvidia.com_compute_cuda_repos_debian13_x86%5f64_InRelease"),
		[]byte("-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA256\n\nOrigin: NVIDIA\nLabel: NVIDIA CUDA\n"), 0o644)
	if o := originOf(d, "developer.download.nvidia.com"); o != "NVIDIA CUDA" {
		t.Errorf("got %q", o)
	}
	if o := originOf(d, "example.org"); o != "" {
		t.Errorf("got %q", o)
	}
}

// Vendors' packages are shown with their repository's name in the catalog.
func TestVendors(t *testing.T) {
	d := t.TempDir()
	for name, release := range map[string]string{
		"packages.mozilla.org_apt_dists_mozilla_InRelease":        "Origin: namespaces/x/repositories/mozilla\nLabel: namespaces/x/repositories/mozilla\n",
		"packages.mozilla.org_other_dists_mozilla_InRelease":      "Label: another of the host's\n",
		"dl.vendor.test_debian_x86%5f64_InRelease":                "Origin: Vendor, Inc.\nLabel: Vendor, Inc.\n",
		"fake.test_dists_stable_InRelease":                        "Label: Debian\n",
		"deb.debian.org_debian_dists_trixie_InRelease":            "Label: Debian\n",
		"download.docker.com_linux_debian_dists_trixie_InRelease": "Label: Docker CE\n",
	} {
		os.WriteFile(filepath.Join(d, name), []byte(release), 0o644)
	}
	vendor := func(name, uri string, packages ...string) *catalog.Recipe {
		return &catalog.Recipe{Name: name, Kind: catalog.VendorRepository, Packages: packages, Repo: &catalog.Repository{Name: name + "-repo", URI: uri}}
	}
	repacked := vendor("gh", "https://download.docker.com/linux/debian", "gh")
	repacked.Repo.Repack = true
	tx := &txn{opts: []string{"-o", "Dir::State::Lists=" + d}, versions: map[string]string{}, inst: map[string]pkgInfo{"dovy-firefox": {Recipe: "firefox"}, "firefox": {}, "tool": {}},
		recipes: map[string]*catalog.Recipe{"firefox": vendor("firefox", "https://packages.mozilla.org/apt", "firefox"), "tool": vendor("tool", "https://dl.vendor.test/debian/x86_64/", "tool"),
			"fake": vendor("fake", "https://fake.test"), "gh": repacked, "zram": {Name: "zram"}}}
	origins, packages := tx.vendors()
	if fmt.Sprint(origins) != "map[Vendor:tool-repo namespaces/x/repositories/mozilla:firefox-repo]" || fmt.Sprint(packages) != "map[firefox:firefox-repo]" {
		t.Errorf("got %v, %v", origins, packages)
	}
	tx.actions = apt.Parse("Inst firefox [1.0] (2.0 namespaces/x/repositories/mozilla:mozilla [all])\nInst mpv (0.40 Debian:13.6/stable [amd64])\nInst docker-ce (29 Docker CE:trixie [amd64])\n")
	secs, _, _ := tx.sections(nil, nil, 0)
	var got []string
	for _, r := range secs[0].Rows {
		got = append(got, r.Name+"="+r.Source)
	}
	if strings.Join(got, ", ") != "firefox=firefox-repo, mpv=Debian, docker-ce=Docker CE" {
		t.Errorf("got %v", got)
	}
	tx.actions = apt.Parse("Remv firefox [2.0]\nRemv tool [1.0]\n")
	if secs, _, _ = tx.sections(nil, nil, 0); secs[0].Rows[0].Source != "firefox-repo" || secs[0].Rows[1].Source != "Debian" {
		t.Errorf("got %v", secs[0].Rows)
	}
}

func TestSecureBootNotes(t *testing.T) {
	root := t.TempDir()
	d := filepath.Join(root, "sys/firmware/efi/efivars")
	os.MkdirAll(d, 0o755)
	os.WriteFile(filepath.Join(d, "SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c"), []byte{6, 0, 0, 0, 1}, 0o644)
	old := sysRoot
	sysRoot = root
	defer func() { sysRoot = old }()
	rs := []*catalog.Recipe{{Name: "nvidia", SecureBoot: "dkms"}, {Name: "zram"}}
	if p := secureBoot(rs); len(p) != 1 || p[0].Item != "nvidia" {
		t.Errorf("got %v", p)
	}
}

func TestDriverMissing(t *testing.T) {
	setup := &catalog.Recipe{Name: "config-nvidia", Hardware: "nvidia-turing"}
	tx := &txn{build: []*catalog.Recipe{setup}, recipes: map[string]*catalog.Recipe{
		"config-nvidia": setup, "nvidia": {Name: "nvidia", Depends: []string{"config-nvidia"}}, "zram": {Name: "zram"}}}
	why, err := tx.turing()
	if err != nil || why != "needs NVIDIA's open driver, neither installed nor in the plan|comes with: dovy install nvidia" {
		t.Errorf("got %q, %v", why, err)
	}
	tx.build = []*catalog.Recipe{tx.recipes["zram"]}
	if why, err := tx.turing(); why != "" || err != nil {
		t.Errorf("no NVIDIA recipe: %q, %v", why, err)
	}
}
