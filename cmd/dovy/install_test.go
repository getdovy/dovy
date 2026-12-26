package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/capability"
	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/fetch"
	"github.com/getdovy/dovy/internal/ui"
)

func TestResolve(t *testing.T) {
	rs := map[string]*catalog.Recipe{
		"nvflux": {Name: "nvflux", Depends: []string{"nvidia"}},
		"nvidia": {Name: "nvidia"},
		"zram":   {Name: "zram"},
	}
	order, missing := resolve(rs, []string{"nvflux", "zram", "nvidia"})
	var names []string
	for _, r := range order {
		names = append(names, r.Name)
	}
	if missing != "" || strings.Join(names, " ") != "nvidia nvflux zram" {
		t.Errorf("got %v %q", names, missing)
	}
	if _, missing := resolve(rs, []string{"vlc"}); missing != "vlc" {
		t.Errorf("missing %q", missing)
	}
}

func simulated(t *testing.T, name string) []apt.Action {
	t.Helper()
	b, err := os.ReadFile("../../internal/apt/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return apt.Parse(string(b))
}

func TestOnHold(t *testing.T) {
	tx := &txn{actions: apt.Parse("Inst libgbm1 [25.0] (26.1 Debian Backports:x [amd64])\nRemv bc [1.07]\n" +
		"Inst same [1.0] (1.0 Debian:13/stable [amd64])\nInst new (2.0 Debian:13/stable [amd64])\nInst snapd (2.0 Debian:13/stable [amd64])\n")}
	held := map[string]bool{"libgbm1": true, "bc": true, "same": true, "snapd": true, "other": true}
	if got := strings.Join(tx.onHold(held), " "); got != "bc libgbm1 snapd" {
		t.Errorf("got %q", got)
	}
	if got := tx.onHold(nil); len(got) != 0 {
		t.Errorf("none on hold: %v", got)
	}
	for s, want := range map[string]bool{"ii ": true, "hi ": true, "rc ": false, "hn ": false, "iU ": false, "": false} {
		if isInstalled(s) != want {
			t.Errorf("%q: installed is %v", s, !want)
		}
	}
}

func TestRemovedToo(t *testing.T) {
	before := apt.Parse("Remv steam-libs [1]\nRemv libgl1 [1.7]\nInst libgbm1 [26] (25 Debian:13/stable [amd64])\n")
	plan := apt.Parse("Remv steam-libs [1]\nRemv libgl1 [1.7]\nRemv libc6:i386 [2.41]\nRemv crossover [25]\nRemv libgbm1 [26]\n")
	if got := strings.Join(removedToo(plan, before), " "); got != "crossover libgbm1" {
		t.Errorf("got %q", got)
	}
}

// A replaced package goes on every architecture; the recipe's own name is only
// the native one's.
func TestReplaceArchitectures(t *testing.T) {
	inst := map[string]pkgInfo{"va-driver:amd64": {Version: "1"}, "va-driver:i386": {Version: "1"}, "fzf": {Version: "1"}}
	tx := &txn{removing: map[string]string{}}
	r := &catalog.Recipe{Name: "codecs", Kind: catalog.Setup, Replaces: []string{"va-driver", "absent"}}
	tx.replace(r, nil, inst)
	if got := strings.Join(tx.request, " "); got != "va-driver- va-driver:i386-" || len(tx.removing) != 2 || tx.removing["va-driver:i386"] == "" {
		t.Errorf("request %q, removing %v", got, tx.removing)
	}
	if got := strings.Join(r.Replaced, ", "); got != "va-driver auto, va-driver:i386 auto" {
		t.Errorf("record %q", got)
	}
	// The other half of a pair inherits both.
	half := &catalog.Recipe{Name: "codecs-2", Replaces: []string{"va-driver"}}
	if got := strings.Join(inherit(half, "va-driver auto, va-driver:i386 auto, other manual"), ", "); got != "va-driver auto, va-driver:i386 auto" {
		t.Errorf("inherited %q", got)
	}
	same := &catalog.Recipe{Name: "fzf", Kind: catalog.UpstreamBinary, Replaces: []string{"fzf"}}
	tx = &txn{removing: map[string]string{}}
	if tx.replace(same, nil, inst); len(tx.request) != 0 || strings.Join(same.Replaced, ", ") != "fzf auto" {
		t.Errorf("same name: request %v, record %v", tx.request, same.Replaced)
	}
}

func TestMerged(t *testing.T) {
	provides := map[string][]string{"mesa-libgallium:amd64": {"mesa-va-drivers", "va-driver"}, "mesa-libgallium:i386": {"mesa-va-drivers", "mesa-vdpau-drivers"}}
	needs := map[string][]string{"vdpau-driver-all:i386": {"libvdpau-va-gl1", "mesa-vdpau-drivers"}, "va-driver-all:amd64": {"mesa-va-drivers"}, "x:amd64": {"mesa-vdpau-drivers"}}
	if got := strings.Join(merged(provides, needs, map[string]pkgInfo{"mesa-va-drivers:amd64": {}}), " "); got != "mesa-vdpau-drivers:i386" {
		t.Errorf("got %q", got)
	}
	if got := strings.Join(merged(provides, needs, nil), " "); got != "mesa-va-drivers mesa-vdpau-drivers:i386" {
		t.Errorf("nothing installed: got %q", got)
	}
}

func TestBackportsPackages(t *testing.T) {
	rs := map[string]*catalog.Recipe{
		"wayland-backports": {Name: "wayland-backports", Kind: catalog.Setup, Backports: true, Packages: []string{"libwayland-server0"}},
		"sway":              {Name: "sway", Kind: catalog.UpstreamBuild, Requires: []string{"backports"}, Packages: []string{"swaybg"}},
	}
	var build []*catalog.Recipe
	for _, n := range []string{"sway", "wayland-backports"} {
		build = append(build, capability.Expand(rs[n], rs, "trixie"))
	}
	build = append(build, &catalog.Recipe{Name: "backports", Packages: []string{"x"}}) // a capability: not in the catalog
	if got := strings.Join(backportsPackages(build, rs), " "); got != "libwayland-server0" {
		t.Errorf("got %q", got)
	}
}

func TestNewI386(t *testing.T) {
	plan := apt.Parse("Inst wine (10 Debian:13/stable [all])\nInst wine32:i386 (10 Debian:13/stable [i386])\n" +
		"Inst libgbm1:i386 [26] (25 Debian:13/stable [i386])\nRemv wine-stable-i386:i386 [11]\n")
	if got := strings.Join(newI386(plan), " "); got != "wine32:i386" {
		t.Errorf("got %q", got)
	}
}

func TestExpectBothArchitectures(t *testing.T) {
	inst := map[string]pkgInfo{"va-free:amd64": {}, "va-free:i386": {}, "mpv": {}}
	tx := &txn{removing: map[string]string{"mpv": "asked"}}
	tx.expectWith(&catalog.Recipe{Name: "codecs", Packages: []string{"va-free", "mpv", "absent"}}, inst)
	if fmt.Sprint(tx.removing) != "map[mpv:asked va-free:with codecs va-free:i386:with codecs]" {
		t.Errorf("got %v", tx.removing)
	}
}

// docker, then docker-ce: Debian's packages came with docker, so docker-ce's
// removal must not bring them back; the user's own do.
func TestNotWithTheOtherHalf(t *testing.T) {
	got := notWith([]string{"docker.io auto", "runc auto", "docker-cli manual"}, map[string]bool{"docker.io": true, "docker-cli": true})
	if strings.Join(got, ", ") != "runc auto, docker-cli manual" {
		t.Errorf("got %q", got)
	}
}

// Mesa from backports does not use libwayland-server0; stable's does.
func TestUsedAgain(t *testing.T) {
	out := "The following package was automatically installed and is no longer required:\n  libdisplay-info2\nUse 'apt autoremove' to remove it.\n" +
		"Remv mesa-va-drivers [26.1.6-1~bpo13+1]\nInst libegl-mesa0 [26.1.6-1~bpo13+1] (25.0.7-2 Debian:13/stable [amd64])\n"
	needed, still := usedAgain([]string{"libwayland-server0", "mesa-va-drivers", "libdisplay-info2"}, out)
	if strings.Join(needed, " ") != "libwayland-server0" || strings.Join(still, " ") != "mesa-va-drivers libdisplay-info2" {
		t.Errorf("needed %v, still unused %v", needed, still)
	}
}

func TestUnmetBy(t *testing.T) {
	reason := "apt-get -s: libegl-mesa0:i386: Depends: libwayland-server0:i386 (>= 1.15.0) but it is not installable"
	unused := []string{"libwayland-server0", "libdisplay-info3"}
	needed, still := unmetBy(unused, map[string]bool{"libegl-mesa0": true, "libegl-mesa0:i386": true}, reason)
	if strings.Join(needed, " ") != "libwayland-server0 libwayland-server0:i386" || strings.Join(still, " ") != "libdisplay-info3" {
		t.Errorf("needed %v, still unused %v", needed, still)
	}
	// Named a round later, with the other architecture planned; then no more.
	down := map[string]bool{"libwayland-server0": true}
	if needed, _ := unmetBy(unused[1:], down, reason); strings.Join(needed, " ") != "libwayland-server0:i386" {
		t.Errorf("needed %v", needed)
	}
	down["libwayland-server0:i386"] = true
	if needed, _ := unmetBy(unused[1:], down, reason); len(needed) > 0 {
		t.Errorf("again: %v", needed)
	}
}

// i386 packages come back only once it is known which others stay.
func TestRestoreLater(t *testing.T) {
	tx := &txn{removing: map[string]string{}, down: map[string]bool{}}
	tx.restore("dovy-codecs", pkgInfo{Replaced: "va-driver auto, va-driver:i386 auto"})
	if got := strings.Join(tx.request, " "); got != "dovy-codecs- va-driver" || strings.Join(tx.later, ",") != "va-driver:i386 auto" || tx.restored["va-driver:i386"] != "" {
		t.Errorf("request %q, later %v, restored %v", got, tx.later, tx.restored)
	}
	tx.inst = map[string]pkgInfo{} // no i386 package stays
	if tx.restoreI386(nil); strings.Contains(strings.Join(tx.request, " "), ":i386") {
		t.Errorf("restored without use: %v", tx.request)
	}
}

func TestCheck(t *testing.T) {
	tx := &txn{actions: simulated(t, "sim-install.txt"), removing: map[string]string{}, down: map[string]bool{}}
	if s, k := tx.check(); len(s) != 0 || k != "" {
		t.Errorf("install: %v %q", s, k)
	}
	tx.actions = simulated(t, "sim-surprise.txt")
	if s, _ := tx.check(); len(s) != 3 || s[0] != "removes exim4-daemon-light 4.98.2-1+deb13u5" {
		t.Errorf("surprise: %v", s)
	}
	// A pair partner's removal is planned, not a surprise.
	tx.removing = map[string]string{"exim4-daemon-light": "", "exim4-config": "", "exim4-base": ""}
	if s, _ := tx.check(); len(s) != 0 {
		t.Errorf("planned removal: %v", s)
	}
	tx = &txn{actions: simulated(t, "sim-downgrade.txt"), removing: map[string]string{}, down: map[string]bool{}}
	if s, _ := tx.check(); len(s) != 7 {
		t.Errorf("unplanned downgrades: %v", s)
	}
	for _, p := range []string{"libgl1-mesa-dri", "libegl-mesa0", "libglx-mesa0", "libgbm1", "mesa-libgallium", "mesa-va-drivers", "mesa-vulkan-drivers"} {
		tx.down[p] = true
	}
	if s, _ := tx.check(); len(s) != 0 {
		t.Errorf("planned downgrades: %v", s)
	}
}

func TestRunningKernel(t *testing.T) {
	kernelRelease = "7.2.12+bpo-amd64"
	defer func() { kernelRelease = "" }()
	tx := &txn{removing: map[string]string{"dovy-kernel-backports": "purged"}, unused: map[string]bool{"linux-image-7.2.12+bpo-amd64": true},
		actions: apt.Parse("Remv dovy-kernel-backports [1-1~dovy13]\nRemv linux-image-7.2.12+bpo-amd64 [7.2.12-1~bpo13+1]\n")}
	if _, k := tx.check(); k != "linux-image-7.2.12+bpo-amd64" {
		t.Errorf("running kernel removal not caught: %q", k)
	}
	kernelRelease = "6.12.107+deb13-amd64"
	if _, k := tx.check(); k != "" {
		t.Errorf("other kernel refused: %q", k)
	}
}

func TestDifferences(t *testing.T) {
	a := simulated(t, "sim-install.txt")
	b := append([]apt.Action{a[len(a)-1]}, a[:len(a)-1]...) // order differs
	if d := differences(a, b, nil); d != "" {
		t.Errorf("reordered plan differs: %s", d)
	}
	b[0].Version = "1-2~dovy13"
	if d := differences(a, b, nil); d != "dovy-cli-tools is now 1-2~dovy13" {
		t.Errorf("changed version: %q", d)
	}
	if d := differences(a, b, map[string]bool{"dovy-cli-tools": true}); d != "" {
		t.Errorf("skipped package compared: %s", d)
	}
	plan := apt.Parse("Inst a (1 Debian:13/stable [amd64])\nInst b (1 Debian:13/stable [amd64])\n")
	now := apt.Parse("Inst a (1 Debian:13/stable [amd64])\nRemv exim4 [4]\nInst c (2 Debian:13/stable [amd64])\nInst d (2 Debian:13/stable [amd64])\nInst e (2 Debian:13/stable [amd64])\n")
	if d := differences(plan, now, nil); d != "exim4 removed, c 2 added, d 2 added, 2 more" {
		t.Errorf("got %q", d)
	}
	if d := differences(plan, plan[:1], nil); d != "b no longer changed" {
		t.Errorf("got %q", d)
	}
}

func TestSections(t *testing.T) {
	tx := &txn{versions: map[string]string{"dovy-cli-tools": "1-1~dovy13"}, actions: simulated(t, "sim-install.txt")}
	secs, counts, totals := tx.sections(map[string]apt.Size{"ripgrep": {Download: 1433568, Installed: 5278 * 1024}}, nil, 0)
	if len(secs) != 2 || secs[0].Title != "Installing" || len(secs[0].Rows) != 1 || len(secs[1].Rows) != 16 {
		t.Fatalf("got %+v", secs)
	}
	if r := secs[0].Rows[0]; r.Source != "dovy" || r.Size != "-" {
		t.Errorf("dovy row %+v", r)
	}
	if counts[1] != (ui.Count{Verb: "Dependencies", N: 16, Unit: "packages"}) || totals[0].Reason != "1.4 MiB" {
		t.Errorf("summary %+v %+v", counts, totals)
	}
	var b bytes.Buffer
	u := &ui.UI{Out: &b, Width: 80}
	u.Plan(secs)
	if !strings.Contains(b.String(), "  dovy-cli-tools     1-1~dovy13") || !strings.Contains(b.String(), "ripgrep") {
		t.Errorf("plan:\n%s", b.String())
	}

	// A package dovy builds counts at its download size: a lower bound.
	_, _, totals = tx.sections(map[string]apt.Size{"ripgrep": {Download: 1433568, Installed: 5278 * 1024}}, map[string]int64{"dovy-cli-tools": 2 << 20}, 2<<20)
	if d := totals[len(totals)-1]; d.Item != "Disk needed" || !strings.HasPrefix(d.Reason, "at least ") {
		t.Errorf("built package disk %+v", totals)
	}

	// A vendor's package is known before it is downloaded; one whose control
	// file has no Installed-Size takes at least its own size.
	tx.ready = map[string]apt.Size{"dovy-cli-tools": {Download: 3 << 20, Installed: 9 << 20}}
	secs, _, totals = tx.sections(nil, nil, 3<<20)
	if secs[0].Rows[0].Size != "3.0 MiB" || totals[0] != (ui.Pair{Item: "Download", Reason: "3.0 MiB"}) || totals[1] != (ui.Pair{Item: "Disk needed", Reason: "9.0 MiB"}) {
		t.Errorf("vendor package %+v %+v", secs[0].Rows[0], totals)
	}
	tx.ready["dovy-cli-tools"], tx.inexact = apt.Size{Download: 3 << 20}, true
	if _, _, totals = tx.sections(nil, nil, 0); totals[0] != (ui.Pair{Item: "Download", Reason: "unknown until downloaded"}) {
		t.Errorf("no size known: %v", totals)
	}
	if _, _, totals = tx.sections(nil, nil, 3<<20); totals[0].Reason != "at least 3.0 MiB" || totals[1].Reason != "at least 3.0 MiB" {
		t.Errorf("unknown sizes %+v", totals)
	}

	tx = &txn{versions: map[string]string{}, actions: simulated(t, "sim-downgrade.txt"), down: map[string]bool{},
		inst: map[string]pkgInfo{"libgbm1": {Version: "26.1.6-1~bpo13+1", Size: 50 << 10}}}
	secs, _, totals = tx.sections(map[string]apt.Size{"libgbm1": {Download: 45 << 10, Installed: 44 << 10}}, nil, 0)
	if totals[1] != (ui.Pair{Item: "Disk freed", Reason: "6 KiB"}) {
		t.Errorf("downgrade disk %+v", totals)
	}
	if len(secs) != 2 || secs[0].Title != "Installing dependencies" || secs[1].Title != "Downgrading" || len(secs[1].Rows) != 7 ||
		secs[1].Rows[0].Note != "from 26.1.6-1~bpo13+1" {
		t.Errorf("downgrades %+v", secs)
	}
}

func TestCancel(t *testing.T) {
	var b bytes.Buffer
	u := &ui.UI{Out: &b, Width: 80}
	if u.Confirm(strings.NewReader("\n")) || !u.Confirm(strings.NewReader("y\n")) {
		t.Error("Enter must mean no, y yes")
	}
}

func TestUnused(t *testing.T) {
	got := unused([]string{"old-lib"}, []string{"bat", "old-lib", "ripgrep", "dovy-cli-tools"}, map[string]bool{"dovy-cli-tools": true})
	if strings.Join(got, " ") != "bat ripgrep" {
		t.Errorf("got %v", got)
	}
}

// A recipe's own packages are only expected to go; apt is still asked.
func TestAsked(t *testing.T) {
	tx := &txn{removing: map[string]string{"dovy-archivers": "purged", "7zip": "with archivers"},
		request: []string{"dovy-archivers-", "linux-base=4.12.1"}}
	got := unused(nil, []string{"7zip", "dovy-archivers", "linux-base", "zstd"}, tx.asked())
	if strings.Join(got, " ") != "7zip zstd" {
		t.Errorf("got %v", got)
	}
}

func TestPkgName(t *testing.T) {
	for in, want := range map[string]string{"mesa-libgallium/trixie-backports": "mesa-libgallium", "linux-base=4.12.1": "linux-base",
		"libgl1-mesa-dri:i386-": "libgl1-mesa-dri:i386", "dovy-mesa-": "dovy-mesa"} {
		if got := pkgName(in); got != want {
			t.Errorf("%s: got %s", in, got)
		}
	}
}

func TestReplaceMultiArch(t *testing.T) {
	// dpkg names a Multi-Arch: same package with its architecture.
	inst := map[string]pkgInfo{"intel-media-va-driver:amd64": {Version: "25.2.3+dfsg1-1"}}
	r := &catalog.Recipe{Name: "codecs", Kind: catalog.Setup, Replaces: []string{"intel-media-va-driver"}}
	tx := &txn{removing: map[string]string{}}
	tx.replace(r, map[string]string{}, inst)
	if tx.removing["intel-media-va-driver"] != "replaced by codecs" || len(r.Replaced) != 1 ||
		!strings.HasPrefix(r.Replaced[0], "intel-media-va-driver ") || strings.Join(tx.request, " ") != "intel-media-va-driver-" {
		t.Errorf("removing %v, replaced %v, request %v", tx.removing, r.Replaced, tx.request)
	}
}

func TestInherit(t *testing.T) {
	// multimedia-codecs takes over from codecs, which had replaced Debian's
	// free Intel driver: removing multimedia-codecs must bring it back.
	x := &catalog.Recipe{Name: "multimedia-codecs", Replaces: []string{"intel-media-va-driver"}}
	if got := strings.Join(inherit(x, "intel-media-va-driver manual, mpv auto"), ", "); got != "intel-media-va-driver manual" {
		t.Errorf("got %q", got)
	}
	// Its own record stays first and is not doubled.
	x.Replaced = []string{"intel-media-va-driver auto"}
	if got := strings.Join(inherit(x, "intel-media-va-driver manual"), ", "); got != "intel-media-va-driver auto" {
		t.Errorf("own record: %q", got)
	}
	if got := inherit(&catalog.Recipe{}, ""); len(got) != 0 {
		t.Errorf("nothing: %v", got)
	}
}

// What apt and packages print, as dovy shows it.
// Only what apt has not downloaded yet counts as a download.
func TestAbsent(t *testing.T) {
	old := aptArchives
	aptArchives = t.TempDir()
	defer func() { aptArchives = old }()
	for _, n := range []string{"liba_1%3a2.0-1_amd64.deb", "docs_1.0_all.deb", "libi_1.0_i386.deb", "libb_1.0_amd64.deb"} {
		os.WriteFile(filepath.Join(aptArchives, n), nil, 0o644)
	}
	inst := func(name, version string) apt.Action { return apt.Action{Op: "Inst", Name: name, Version: version} }
	tx := &txn{versions: map[string]string{"chat": "1.0"}, actions: []apt.Action{inst("liba", "1:2.0-1"), inst("docs", "1.0"), inst("libi:i386", "1.0"),
		inst("libb", "2.0"), inst("libi", "1.0"), inst("chat", "1.0"), {Op: "Remv", Name: "old", Old: "1.0"}}}
	if a := tx.absent(); fmt.Sprint(a) != "[libb libi]" {
		t.Errorf("got %v", a)
	}
	if n := tx.toFetch(map[string]apt.Size{"liba": {Download: 1}, "libb": {Download: 10}, "libi": {Download: 100}}); n != 110 {
		t.Errorf("to fetch: %d", n)
	}
}

func TestTight(t *testing.T) {
	d := t.TempDir()
	if p := tight(map[string]int64{d: 1}); p != nil {
		t.Errorf("got %v", p)
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(d, &fs); err != nil {
		t.Skip(err)
	}
	most := int64(fs.Bavail) * fs.Bsize / 10 * 8 // neither alone, but both together
	if p := tight(map[string]int64{d: most}); p != nil {
		t.Errorf("got %v", p)
	}
	if p := tight(map[string]int64{d: most, filepath.Join(d, "not", "made", "yet"): most}); len(p) != 1 || p[0].Item != "Free space" {
		t.Errorf("got %v", p)
	}
}

// What is installed is named in the order the plan was made in.
func TestNamed(t *testing.T) {
	x := &txn{
		build:    []*catalog.Recipe{{Name: "video", Kind: catalog.Setup}, {Name: "audio", Kind: catalog.Setup}},
		versions: map[string]string{"dovy-audio": "2", "dovy-video": "1", "dovy-i386": "1", "part": "3"},
		caps:     map[string]bool{"dovy-i386": true},
		parts:    map[string]string{"part": ""},
		final:    map[string]bool{"lib:i386": true},
		request:  []string{"linux-image-amd64/trixie-backports", "old-", "lib:i386-"},
	}
	if got := strings.Join(x.named(), " "); got != "linux-image-amd64/trixie-backports old- dovy-video=1 dovy-audio=2" {
		t.Errorf("got %s", got)
	}
}

func TestSameI386(t *testing.T) {
	plan := []apt.Action{{Op: "Inst", Name: "libgbm1"}, {Op: "Inst", Name: "libgbm1:i386"}, {Op: "Remv", Name: "libegl-mesa0:i386"},
		{Op: "Inst", Name: "libc6:i386"}, {Op: "Inst", Name: "libglx-mesa0:i386"}}
	got := sameI386([]string{"libgbm1", "libegl-mesa0", "libglx-mesa0"}, map[string]bool{"libglx-mesa0:i386": true}, plan)
	if strings.Join(got, " ") != "libgbm1:i386" {
		t.Errorf("got %v", got)
	}
}

func TestVerified(t *testing.T) {
	altered, edited, closed := verified("??5??????   /usr/bin/a\n??5?????? c /etc/b.conf\n?????????   /usr/bin/nvflux\nmissing     /usr/bin/d\n?????????   c /etc/e.key\n")
	if fmt.Sprint(altered, edited, closed) != "[/usr/bin/a /usr/bin/d] [/etc/b.conf /etc/e.key] [/usr/bin/nvflux]" {
		t.Errorf("got %v %v %v", altered, edited, closed)
	}
}

func TestRetryAfter(t *testing.T) {
	url, _ := server(t, nil)
	_, _, gone := fetch.Start(url+"chat.deb", 10)
	if got := retryAfter(gone, "dovy install chat"); got != "dovy update, then: dovy install chat" {
		t.Errorf("%v: %s", gone, got)
	}
	for _, failed := range []string{"write a.part: no space left on device", "tar: Cannot write: No space left on device",
		"apt-get install: You don't have enough free space in /var/cache/apt/archives/."} {
		if got := retryAfter(errors.New(failed), "dovy install chat"); got != "free disk space, then: dovy install chat" {
			t.Errorf("%s: %s", failed, got)
		}
	}
	if got := retryAfter(errors.New("no route to host"), "dovy install chat"); got != "check the network, then: dovy install chat" {
		t.Errorf("got %s", got)
	}
}

func TestAptLine(t *testing.T) {
	var b bytes.Buffer
	a := &app{out: &ui.UI{Out: &b, Width: 60, Wrap: true}}
	var warnings []string
	line := a.aptLine(map[string]string{"liba": "1.0"}, &warnings)
	for _, l := range []string{
		"Waiting for cache lock: Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 1160 (packagekitd)...",
		"Waiting for cache lock: Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 1160 (packagekitd)...",
		"17 upgraded, 0 newly installed, 0 to remove and 0 not upgraded.",
		"apt-listchanges: Reading changelogs...",
		"pmstatus:liba:20.0:Unpacking liba (amd64)",
		"\033[1mdkms\033[0m: building the nvidia module for kernel 6.12.107+deb13-amd64",
		"debconf: falling back to frontend: Noninteractive",
		"W: Download is performed unsandboxed as root",
		"Ctrl-C: finishing the current apt transaction, then stopping",
	} {
		line(l)
	}
	want := `  Waiting:     apt is in use by packagekitd (process 1160)
  Unpacking:   liba (1.0)
    dkms: building the nvidia module for kernel
    6.12.107+deb13-amd64
    debconf: falling back to frontend: Noninteractive
  Warning:     Download is performed unsandboxed as root
  Ctrl-C:      finishing the current apt transaction, then
               stopping
`
	if b.String() != want || len(warnings) != 1 {
		t.Errorf("%d warnings, got:\n%s", len(warnings), b.String())
	}
}

// Kept in the journal too: a recovery applies them.
func TestMarks(t *testing.T) {
	tx := &txn{request: []string{"libgbm1=26.1-1~bpo13+1", "docker.io-", "vim=9", "runc"}, reinstall: map[string]bool{"dovy-zram": true, "kitty": true},
		restored: map[string]string{"runc": "manual", "tini": "auto"}}
	got := tx.marks(map[string]bool{"vim": true, "kitty": true})
	if fmt.Sprint(got) != "map[auto:[libgbm1 dovy-zram tini] manual:[runc]]" {
		t.Errorf("got %v", got)
	}
}
