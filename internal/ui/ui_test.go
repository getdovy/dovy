package ui

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
)

// The golden files are the agreed layouts (dovy-design/mockups), printed with NO_COLOR.
func golden(t *testing.T, name string, got string) {
	t.Helper()
	if os.Getenv("DOVY_UPDATE_GOLDEN") != "" { // after an agreed change of layout
		os.WriteFile("testdata/"+name, []byte(got), 0o644)
	}
	want, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s differs\n--- got\n%s--- want\n%s", name, got, want)
	}
}

func newUI(w int) (*UI, *bytes.Buffer) {
	var b bytes.Buffer
	return &UI{Out: &b, Width: w}, &b
}

var deps = []Row{
	{"libasound2t64:i386", "1.2.14-1", "Debian", "412 KiB", ""},
	{"libc6:i386", "2.41-12", "Debian", "2.7 MiB", ""},
	{"libdrm2:i386", "2.4.124-2", "Debian", "39 KiB", ""},
	{"libgcc-s1:i386", "14.2.0-19", "Debian", "72 KiB", ""},
	{"libgl1:i386", "1.7.0-1+b2", "Debian", "111 KiB", ""},
	{"libllvm19:i386", "1:19.1.7-3+b1", "Debian", "29.4 MiB", ""},
	{"libstdc++6:i386", "14.2.0-19", "Debian", "732 KiB", ""},
	{"libvulkan1:i386", "1.4.309.0-1", "Debian", "151 KiB", ""},
	{"libx11-6:i386", "2:1.8.12-1", "Debian", "845 KiB", ""},
	{"mesa-vulkan-drivers:i386", "25.0.7-2", "Debian", "11.6 MiB", ""},
	{"nvidia-driver-libs:i386", "590.48.01-1", "NVIDIA", "98.3 MiB", ""},
	{"nvidia-kernel-open-dkms", "590.48.01-1", "NVIDIA", "12.0 MiB", ""},
}

func TestPlanWide(t *testing.T) {
	u, b := newUI(80)
	u.Plan([]Section{
		{Yellow, "Replacing", []Row{{"nvidia-open", "590.48.01-1", "NVIDIA", "1.2 MiB", "replaces nvidia-driver 550.163-1 (Debian)"}}},
		{Green, "Installing", []Row{{"steam", "1.0.0.85-1~dovy1", "dovy", "4.2 MiB", ""}}},
		{Green, "Installing dependencies", deps},
	})
	u.Pairs(Cyan, "System changes", []Pair{
		{"i386 architecture", "steam, nvidia"}, {"contrib, non-free", "steam"}, {"NVIDIA repository", "nvidia"},
	})
	u.Summary(
		[]Count{{"Replace", 1, "package"}, {"Install", 1, "package"}, {"Dependencies", 12, "packages"}, {"System", 3, "changes"}},
		[]Pair{{"Download", "157 MiB"}, {"Disk needed", "512 MiB"}},
	)
	golden(t, "plan_wide.golden", b.String())
}

func TestPlanNarrow(t *testing.T) {
	u, b := newUI(60)
	u.Wrap = true
	unused := []Row{deps[0], deps[2], deps[4], deps[5], deps[7], deps[8], deps[9]}
	u.Plan([]Section{
		{Red, "Removing", []Row{{"steam", "1.0.0.85-1~dovy1", "dovy", "4.2 MiB", "purged"}}},
		{Red, "Removing unused dependencies", unused},
	})
	u.Pairs(Cyan, "Kept", []Pair{
		{"i386 architecture", "needed by nvidia"}, {"vlc", "installed by user"},
		{"config of 7 packages", "in /etc; apt purge removes it"},
	})
	u.Summary(
		[]Count{{"Remove", 1, "package"}, {"Dependencies", 7, "packages"}},
		[]Pair{{"Disk freed", "42 MiB"}},
	)
	golden(t, "plan_narrow.golden", b.String())
}

func TestList(t *testing.T) {
	u, b := newUI(80)
	u.Grid("Catalog (7 of 48)", [4]string{"Recipe", "Version", "Status", "Note"}, [][4]string{
		{"config-amdgpu", "1.0", "not available", "needs an AMD GPU"},
		{"discord", "0.0.112", "available", ""},
		{"firefox", "145.0", "available", "Mozilla repository"},
		{"mesa", "25.0.7-2", "available", "pair: mesa-backports"},
		{"mesa-backports", "25.2.4-1~bpo13+1", "installed", ""},
		{"steam", "1.0.0.85-1~dovy1", "update 1.0.0.86", ""},
		{"yad", "14.2-1~dovy1", "orphaned", "dropped from the catalog"},
	})
	golden(t, "list.golden", b.String())
}

func TestError(t *testing.T) {
	u, b := newUI(80)
	u.Fail("build of steam (tar exit 2)", "unchanged; nothing was installed",
		"free disk space, then: dovy install steam", "/var/log/dovy/2026-11-05T18:02:11.log")
	golden(t, "error.golden", b.String())
}

func TestColorOff(t *testing.T) {
	u, b := newUI(80)
	u.Say(Green, "Unpacking:", "steam (1.0)")
	if strings.Contains(b.String(), "\033") {
		t.Error("escape codes with color off")
	}
	if b.String() != "  Unpacking:   steam (1.0)\n" {
		t.Errorf("got %q", b.String())
	}
}

func TestConfirm(t *testing.T) {
	for in, want := range map[string]bool{"y\n": true, "yes\n": true, "\n": false, "n\n": false, "": false, "nope\n": false} {
		u, _ := newUI(80)
		if got := u.Confirm(strings.NewReader(in)); got != want {
			t.Errorf("Confirm(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 421888: "412 KiB", 4404019: "4.2 MiB", 3 << 30: "3.0 GiB"} {
		if got := Bytes(n); got != want {
			t.Errorf("%d: got %s, want %s", n, got, want)
		}
	}
}

// On a terminal, long text continues under its column; elsewhere lines stay whole.
func TestWrap(t *testing.T) {
	var b bytes.Buffer
	u := &UI{Out: &b, Width: 40, Wrap: true}
	u.Say(Dim, "Kept:", "edited config files: /etc/default/scx, /etc/modprobe.d/x.conf (8.5)")
	u.Pairs("", "Notices", []Pair{{"gh", "vendor check failed, kept as is: no route to host"}})
	u.Grid("Results", [4]string{"Recipe", "Version", "Status", "Description"}, [][4]string{{"gh", "2.1", "installed", "GitHub CLI, from GitHub's own repository"}})
	want := `  Kept:        edited config files:
               /etc/default/scx,
               /etc/modprobe.d/x.conf
               (8.5)
`
	if !strings.HasPrefix(b.String(), want) {
		t.Errorf("Say:\n%s", b.String())
	}
	if !strings.Contains(b.String(), "  gh  vendor check failed, kept as is:\n      no route to host\n") {
		t.Errorf("Pairs:\n%s", b.String())
	}
	if !strings.Contains(b.String(), "  gh      2.1      installed  GitHub ...\n") {
		t.Errorf("Grid:\n%s", b.String())
	}
	for _, l := range strings.Split(b.String(), "\n") {
		if width(l) > 40 {
			t.Errorf("%d columns: %q", width(l), l)
		}
	}
	b.Reset()
	(&UI{Out: &b, Width: 40}).Say(Dim, "Kept:", "edited config files: /etc/default/scx, /etc/modprobe.d/x.conf (8.5)")
	if strings.Count(b.String(), "\n") != 1 {
		t.Errorf("wrapped without a terminal: %q", b.String())
	}
}

// A table taller than the terminal shows its header again under the last row.
func TestGridTallHeader(t *testing.T) {
	rows := [][4]string{{"a", "1", "installed", ""}, {"b", "1", "installed", ""}, {"c", "1", "installed", ""}}
	for height, want := range map[int]int{0: 1, 4: 2, 10: 1} {
		var b bytes.Buffer
		(&UI{Out: &b, Width: 60, Wrap: height > 0, Height: height}).Grid("Installed (3)", [4]string{"Recipe", "Version", "Status", "Note"}, rows)
		if got := strings.Count(b.String(), "Recipe  Version"); got != want {
			t.Errorf("height %d: %d headers, want %d:\n%s", height, got, want, b.String())
		}
	}
}

// A recipe keeps its line: the text after it is cut, and goes under it in a
// terminal with no room left for it.
func TestGridNarrow(t *testing.T) {
	rows := [][4]string{{"git-credential-manager", "2.8.0-1~dovy13", "installed", ""}, {"firefox", "1-1~dovy13", "installed", "packages.mozilla.org repository"}}
	for w, want := range map[int]string{
		70: "  Recipe                  Version         Status     Note\n" +
			"  git-credential-manager  2.8.0-1~dovy13  installed\n" +
			"  firefox                 1-1~dovy13      installed  packages.mozil...\n",
		60: "  Recipe                  Version         Status\n" +
			"  git-credential-manager  2.8.0-1~dovy13  installed\n" +
			"  firefox                 1-1~dovy13      installed\n" +
			"    packages.mozilla.org repository\n",
	} {
		u, b := newUI(w)
		u.Wrap = true
		u.Grid("Installed (2)", [4]string{"Recipe", "Version", "Status", "Note"}, rows)
		if _, got, _ := strings.Cut(b.String(), "\n"); got != want {
			t.Errorf("%d columns, got:\n%s\nwant:\n%s", w, got, want)
		}
	}
}

// Commands are never wrapped: a line break inside one breaks it when pasted.
func TestCommandsNotWrapped(t *testing.T) {
	var b bytes.Buffer
	cmd := `grep -qxF 'command -v fzf >/dev/null && eval "$(fzf --bash)"' ~/.bashrc || echo 'x' >> ~/.bashrc`
	(&UI{Out: &b, Width: 40, Wrap: true}).Commands("", "Setup", []Pair{{"fzf", cmd}, {"", "second line"}})
	if !strings.Contains(b.String(), "  fzf  "+cmd+"\n") || !strings.Contains(b.String(), "       second line\n") {
		t.Errorf("got:\n%s", b.String())
	}
}

// Real packages of Debian 13: one long version or name no longer changes how
// every other package is shown.
var long = []Row{
	{"mpv", "0.40.0-3+deb13u1", "Debian", "1.4 MiB", ""},
	{"libasound2t64", "1.2.14-1", "Debian", "400 KiB", ""},
	{"libldb2", "2:2.11.0+samba4.22.11+dfsg-0+deb13u2", "Debian", "142 KiB", "upgrades 2:2.11.0+samba4.22.6+dfsg-0+deb13u1"},
	{"libwbclient0", "2:4.22.11+dfsg-0+deb13u2", "Debian", "60 KiB", ""},
	{"network-manager-config-connectivity-debian", "1.52.1-1", "Debian", "20 KiB", ""},
	{"libvulkan1", "1.4.309.0-1", "Debian", "151 KiB", ""},
}

// Once something has changed, no message says that nothing did.
func TestChanged(t *testing.T) {
	defer Changed.Store(nil)
	u, b := newUI(80)
	u.Cancelled()
	u.Fail("x", "unchanged; the build is kept", "y", "")
	now := "dovy-i386 installed; nothing else changed"
	Changed.Store(&now)
	u.Cancelled()
	u.Fail("x", "unchanged; the build is kept", "y", "")
	for _, want := range []string{"Cancelled. Nothing changed.\n", "System       unchanged; the build is kept\n",
		"Cancelled. dovy-i386 installed; nothing else changed.\n", "System       dovy-i386 installed; nothing else changed; the build is kept\n"} {
		if strings.Count(b.String(), want) != 1 {
			t.Errorf("no %q in:\n%s", want, b.String())
		}
	}
}

func TestPlanLong(t *testing.T) {
	for _, w := range []int{100, 80, 50} {
		u, b := newUI(w)
		u.Wrap = true
		u.Plan([]Section{{Green, "Installing dependencies", long}})
		golden(t, fmt.Sprintf("plan_long_%d.golden", w), b.String())
		for _, l := range strings.Split(b.String(), "\n") {
			if width(l) > w {
				t.Errorf("%d columns: %q", width(l), l)
			}
		}
		if strings.Count(b.String(), "Package") != 1 {
			t.Errorf("%d columns: no header:\n%s", w, b.String())
		}
	}
	// A log or a pipe has whole lines: a row for each package.
	u, b := newUI(80)
	u.Plan([]Section{{Green, "Installing dependencies", long}})
	if n := strings.Count(b.String(), "\n"); n != 1+1+len(long)+1+1 {
		t.Errorf("%d lines:\n%s", n, b.String())
	}
}

// A repository can call itself anything: its name goes under its own row, and
// the other rows keep their columns.
func TestPlanSource(t *testing.T) {
	name := "namespaces/moz-fx-productdelivery-pr-38b5/repositories/mozilla"
	rows := append([]Row{{"firefox", "162.0.2~build1", name, "91.3 MiB", "upgrades 162.0.1~build1"}}, long...)
	for _, w := range []int{100, 80} {
		u, b := newUI(w)
		u.Wrap = true
		u.Plan([]Section{{Green, "Installing dependencies", rows}})
		golden(t, fmt.Sprintf("plan_source_%d.golden", w), b.String())
		for _, l := range strings.Split(b.String(), "\n") {
			if width(l) > w {
				t.Errorf("%d columns: %q", width(l), l)
			}
		}
	}
}

func TestShare(t *testing.T) {
	head := [3]int{7, 7, 6}
	for _, c := range []struct {
		rows [][3]int
		room int
		want [3]int
	}{
		{[][3]int{head, {20, 30, 9}}, 59, [3]int{20, 30, 9}},                              // fits
		{[][3]int{head, {40, 10, 6}, {20, 25, 6}, {18, 24, 6}}, 56, [3]int{20, 25, 6}},    // one long name
		{[][3]int{head, {20, 40, 6}, {21, 25, 6}, {18, 24, 6}}, 56, [3]int{21, 25, 6}},    // one long version
		{[][3]int{head, {7, 14, 62}, {20, 25, 6}, {18, 24, 15}}, 60, [3]int{20, 25, 15}},  // one long source
		{[][3]int{head, {7, 14, 62}, {20, 25, 6}, {18, 24, 15}}, 107, [3]int{20, 25, 62}}, // with room for it
		{[][3]int{head, {60, 60, 60}}, 50, head},                                          // none fits
		{[][3]int{head, {60, 60, 60}}, 5, head},                                           // no room at all
	} {
		if w := share(c.rows, c.room); w != c.want {
			t.Errorf("%v in %d: %v, want %v", c.rows, c.room, w, c.want)
		}
	}
}

func TestPairsLong(t *testing.T) {
	rows := []Pair{
		{"download.docker.com repository, not pinned", "docker"},
		{"config restored: /etc/sysctl.d/99-dovy.conf, /etc/default/scx, /etc/modprobe.d/nvidia.conf", "dovy-defaults; edited copies kept as <file>.dpkg-old"},
		{"i386 architecture", "steam, heroic, lutris, faugus-launcher, python3-umu-launcher, gamemode, mangohud"},
	}
	for _, w := range []int{100, 60, 40} {
		u, b := newUI(w)
		u.Wrap = true
		u.Pairs(Cyan, "System changes", rows)
		golden(t, fmt.Sprintf("pairs_long_%d.golden", w), b.String())
		for _, l := range strings.Split(b.String(), "\n") {
			if width(l) > w {
				t.Errorf("%d columns: %q", width(l), l)
			}
		}
	}
}

// What packages' scripts print stays under the rows and leaves the terminal alone.
func TestTool(t *testing.T) {
	var b bytes.Buffer
	u := &UI{Out: &b, Width: 50, Wrap: true}
	u.Tool("update-alternatives: using /usr/bin/vim.basic to provide /usr/bin/editor (editor) in auto mode")
	u.Tool("\033]0;title\007\033[1;31mred\033[0m\033[2J\ttext\a")
	u.Tool(" 10%\r 55%\r100% done\r")
	u.Tool("Traitement\u00a0: d\u00e9j\u00e0 vu")
	u.Tool("\033[0m\r")
	want := `    update-alternatives: using /usr/bin/vim.basic
    to provide /usr/bin/editor (editor) in auto
    mode
    red text
    100% done
    Traitement\u00a0: d\u00e9j\u00e0 vu
`
	if got := b.String(); got != strings.NewReplacer(`\u00a0`, "\u00a0", `\u00e9`, "\u00e9", `\u00e0`, "\u00e0").Replace(want) {
		t.Errorf("got:\n%s", got)
	}
}

// A tool's error of several lines stays under its column.
func TestErrorLines(t *testing.T) {
	u, b := newUI(80)
	u.Fail("dpkg-deb: error\ndpkg-deb: no space left\n", "unchanged", "free disk space", "")
	if !strings.Contains(b.String(), "  Failed       dpkg-deb: error\n               dpkg-deb: no space left\n  System       unchanged\n") {
		t.Errorf("got:\n%s", b.String())
	}
}

// Questions read one line each, so piped answers reach the second one.
func TestConfirmTwice(t *testing.T) {
	u, _ := newUI(80)
	in := strings.NewReader("y\nyes\n")
	if !u.Confirm(in) || !u.Confirm(in) || u.Confirm(in) {
		t.Error("y, yes, end of input")
	}
}
