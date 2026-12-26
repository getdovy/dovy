package apt

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Fixtures are real apt-get output from Debian 13.
func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestParse(t *testing.T) {
	as := Parse(fixture(t, "sim-install.txt"))
	if len(as) != 17 {
		t.Fatalf("got %d actions", len(as))
	}
	want := Action{Op: "Inst", Name: "dovy-cli-tools", Version: "1-1~dovy13", Origin: "dovy"}
	if as[16] != want {
		t.Errorf("got %+v", as[16])
	}
	if as[0].Origin != "Debian" || as[0].Version != "1.21.3-5+deb13u1" {
		t.Errorf("got %+v", as[0])
	}

	var remv []string
	for _, a := range Parse(fixture(t, "sim-surprise.txt")) {
		if a.Op == "Remv" {
			remv = append(remv, a.Name+" "+a.Old)
		}
	}
	if !reflect.DeepEqual(remv, []string{"exim4-daemon-light 4.98.2-1+deb13u5", "exim4-config 4.98.2-1+deb13u5", "exim4-base 4.98.2-1+deb13u5"}) {
		t.Errorf("got %v", remv)
	}

	if a := Parse("Inst libc6 [2.41-11] (2.41-12 Debian:13.7/stable [amd64])"); a[0].Old != "2.41-11" || a[0].Version != "2.41-12" {
		t.Errorf("upgrade: %+v", a)
	}
	if a := Parse(fixture(t, "sim-purge.txt")); len(a) != 1 || a[0].Op != "Purg" || a[0].Old != "1-1~dovy13" {
		t.Errorf("purge: %+v", a)
	}
}

func TestNoLongerRequired(t *testing.T) {
	one := "The following package was automatically installed and is no longer required:\n  dovy-backports\nUse 'apt autoremove' to remove it.\n"
	if got := NoLongerRequired(one); len(got) != 1 || got[0] != "dovy-backports" {
		t.Errorf("one package: %v", got)
	}
	got := NoLongerRequired(fixture(t, "sim-purge.txt"))
	if len(got) != 9 || got[0] != "bat" || got[8] != "ripgrep" {
		t.Errorf("got %v", got)
	}
}

func TestStatus(t *testing.T) {
	var tidy []string
	for _, l := range strings.Split(fixture(t, "install.txt"), "\n") {
		s, ok := ParseStatus(l)
		if ok && s.Verb != "" {
			tidy = append(tidy, s.Verb+" "+s.Package)
		}
		if !ok && !Chatter(l) && !strings.HasPrefix(l, "debconf: ") {
			t.Errorf("not chatter: %q", l)
		}
	}
	if len(tidy) != 20 || tidy[0] != "Unpacking: libhttp-parser2.9" || tidy[19] != "Setting up: dovy-cli-tools" {
		t.Errorf("got %d: %v", len(tidy), tidy)
	}
	cases := map[string]Status{
		"pmstatus:man-db:90.0:Running post-installation trigger man-db": {Verb: "Processing:", Package: "man-db"},
		"pmstatus:bat:10.0:Removing bat (amd64)":                        {Verb: "Removing:", Package: "bat"},
		"pmerror:bat:10.0:subprocess failed":                            {Verb: "Error:", Package: "bat: subprocess failed"},
		"pmstatus:libzstd1:50.0:Removing libzstd1 (i386)":               {Verb: "Removing:", Package: "libzstd1:i386"},
		"pmstatus:libzstd1:i386:50.0:Removing libzstd1:i386 (i386)":     {Verb: "Removing:", Package: "libzstd1:i386"},
		"pmstatus:libzstd1:50.0:Completely removing libzstd1 (i386)":    {Verb: "Purging:", Package: "libzstd1:i386"},
	}
	for l, want := range cases {
		if s, _ := ParseStatus(l); s.Verb != want.Verb || s.Package != want.Package {
			t.Errorf("%s: got %+v", l, s)
		}
	}
	if s, ok := ParseStatus("dlstatus:3:42.5000:Retrieving file 3 of 12"); !ok || !s.Download || s.Percent != 42.5 || s.Verb != "" {
		t.Errorf("dlstatus: %+v", s)
	}
	if s, _ := ParseStatus("pmstatus:libzstd1:i386:50.0:Removing libzstd1:i386 (i386)"); s.Percent != 50 {
		t.Errorf("percent: %+v", s)
	}
	if s, _ := ParseStatus("pmstatus:dpkg-exec:12.5:Running dpkg"); s.Percent != 12.5 || s.Verb != "" {
		t.Errorf("no verb: %+v", s)
	}
	if _, ok := ParseStatus("Setting up bat (0.25.0-2+b2) ..."); ok {
		t.Error("dpkg text read as status")
	}
	if !Forced("    dpkg: warning: this is a protected package; it should not be removed") || Forced("dpkg: warning: other") {
		t.Error("forced lines")
	}
	if Chatter("Created symlink /etc/systemd/system/x.service.") {
		t.Error("maintainer script output hidden")
	}
}

func TestParseFetch(t *testing.T) {
	cases := map[string]Fetch{
		"Get:1 http://deb.debian.org/debian trixie/main amd64 ripgrep amd64 14.1.1-1+b4 [1434 kB]": {"Get", "ripgrep 14.1.1-1+b4", "1434 kB", true, false},
		"Hit:1 http://deb.debian.org/debian trixie InRelease":                                      {"Hit", "http://deb.debian.org/debian trixie InRelease", "", false, false},
		"Get:2 file:/var/lib/dovy/repo ./ Release [236 B]":                                         {"Get", "file:/var/lib/dovy/repo ./ Release", "236 B", false, true},
		"Get:4 http://deb.debian.org/debian trixie/main amd64 Packages [9670 kB]":                  {"Get", "http://deb.debian.org/debian trixie/main amd64 Packages", "9670 kB", false, false},
		"Get:1 /tmp/dovy-cli-tools_1-1~dovy13_all.deb dovy-cli-tools all 1-1~dovy13 [684 B]":       {"Get", "dovy-cli-tools 1-1~dovy13", "684 B", true, true},
		"Get:9 file:/var/lib/dovy/repo ./ pfetch 3.1.1-1~dovy13 [1212 kB]":                         {"Get", "pfetch 3.1.1-1~dovy13", "1212 kB", true, true},
	}
	for l, want := range cases {
		if f, ok := ParseFetch(l); !ok || f != want {
			t.Errorf("%s: got %+v", l, f)
		}
	}
}

func TestBytes(t *testing.T) {
	for in, want := range map[string]int64{"1434 kB": 1434000, "236 B": 236, "9.6 MB": 9600000, "1,234 kB": 1234000, "x": -1} {
		if got := Bytes(in); got != want {
			t.Errorf("%s: got %d", in, got)
		}
	}
}

// Lines apt prints around its work, which the plan or the live line already say.
func TestChatter(t *testing.T) {
	for l, want := range map[string]bool{
		"17 upgraded, 0 newly installed, 0 to remove and 0 not upgraded.": true,
		"0 upgraded, 3 newly installed, 0 to remove and 1 not upgraded.":  true,
		"Preconfiguring packages ...":                                     true,
		"apt-listchanges: Reading changelogs...":                          true,
		"apt-listchanges: News":                                           false,
		"17 files upgraded":                                               false,
		"update-initramfs: Generating /boot/initrd.img-6.12.107":          false,
	} {
		if Chatter(l) != want {
			t.Errorf("%q: hidden %v, want %v", l, !want, want)
		}
	}
}

func TestErrors(t *testing.T) {
	err := errors.New("exit status 100")
	for out, want := range map[string]string{
		"Reading...\nE: Unable to locate package x\nE: other\n":                                                                                      "Unable to locate package x (and 1 more)",
		"W: Failed to fetch https://a/InRelease  refused\nW: Failed to fetch https://a/InRelease  refused\nW: old ones used":                         "Failed to fetch https://a/InRelease  refused (and 1 more)",
		"W: Failed to fetch https://a/InRelease  refused\nE: Some index files failed to download. They have been ignored, or old ones used instead.": "Failed to fetch https://a/InRelease  refused",
		"": "exit status 100",
	} {
		if got := Errors(out, err); got != want {
			t.Errorf("%q: got %q", out, got)
		}
	}
	got := unmet("Some packages could not be installed.\nThe following packages have unmet dependencies:\n bad : Depends: nosuchlib (>= 2) but it is not installable\n       Recommends: y\nE: x\n z : no\n")
	if strings.Join(got, "|") != "bad: Depends: nosuchlib (>= 2) but it is not installable|Recommends: y" {
		t.Errorf("unmet: %q", got)
	}
}

func TestHolder(t *testing.T) {
	for l, want := range map[string]string{
		"E: Could not get lock /var/lib/apt/lists/lock. It is held by process 1375 (packagekitd)":                                 "packagekitd (process 1375)",
		"Waiting for cache lock: Could not get lock /var/lib/dpkg/lock-frontend. It is held by process 1160 (unattended-upgr)...": "unattended-upgr (process 1160)",
		"E: Could not get lock /var/cache/apt/archives/lock. It is held by process 9":                                             "process 9",
		"E: Could not get lock /var/lib/apt/lists/lock - open (11: Resource temporarily unavailable)":                             "another program",
		"E: Could not open lock file /var/lib/apt/lists/lock - open (13: Permission denied)":                                      "",
		"E: Unable to lock directory /var/lib/apt/lists/":                                                                         "",
	} {
		if got, ok := Holder(l); got != want || ok != (want != "") {
			t.Errorf("%s: got %q %v", l, got, ok)
		}
	}
}

// fakeSudo stands in for sudo and apt-get: script sees apt-get's arguments.
func fakeSudo(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	// sudo -- env X=Y sh -c '...' apt-get ARGS
	if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte("#!/bin/sh\nshift 7\ncd "+dir+"\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// apt-get gives up at once on the lists' lock (PackageKit refreshing): dovy
// waits for it, and what apt says of it is one line.
func TestRunWaitsForLock(t *testing.T) {
	defer func(d time.Duration) { Poll = d }(Poll)
	Poll = time.Millisecond
	fakeSudo(t, `echo x >>calls
if [ "$(wc -l <calls)" -lt 3 ]; then
	echo "Reading package lists..."
	echo "E: Could not get lock /var/lib/apt/lists/lock. It is held by process 1375 (packagekitd)"
	echo "N: Be aware that removing the lock file is not a solution and may break your system."
	echo "E: Unable to lock directory /var/lib/apt/lists/"
	exit 100
fi
echo "done $*"
`)
	var log strings.Builder
	var got []string
	if err := Run(&log, func(l string) { got = append(got, l) }, "update", "-q"); err != nil {
		t.Fatal(err)
	}
	lock := "E: Could not get lock /var/lib/apt/lists/lock. It is held by process 1375 (packagekitd)"
	if want := []string{"Reading package lists...", lock, "Reading package lists...", lock, "done update -q"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q", got)
	}
	if !strings.Contains(log.String(), "E: Unable to lock directory") {
		t.Error("the log must have every line")
	}
}

// The reason apt gives is the error, said once and in one line.
func TestRunFails(t *testing.T) {
	for script, want := range map[string]Failure{
		"echo 'E: The repository does not have a Release file.'": {Reason: "apt-get install: The repository does not have a Release file."},
		"echo 'E: Failed to fetch http://m/a_1.deb  404  Not Found [IP: ::1 80]'; echo 'E: Failed to fetch http://m/b_1.deb  Connection refused'; echo 'E: Some files failed to download'": {
			Reason: "apt-get install: Failed to fetch http://m/a_1.deb  404  Not Found [IP: ::1 80] (and 1 more)", Gone: true},
		"echo 'E: Failed to fetch http://m/b_1.deb  Connection refused'": {Reason: "apt-get install: Failed to fetch http://m/b_1.deb  Connection refused"},
		"true": {Reason: "apt-get install: exit status 100"},
	} {
		fakeSudo(t, "echo 'dpkg: error processing package a'; "+script+"; exit 100\n")
		var got []string
		err := Run(io.Discard, func(l string) { got = append(got, l) }, "install", "a")
		if err != want || len(got) != 1 {
			t.Errorf("%s:\n got %#v, printed %q", script, err, got)
		}
	}
	fakeSudo(t, "echo 'E: said, yet done'\n")
	var got []string
	if err := Run(io.Discard, func(l string) { got = append(got, l) }, "install", "a"); err != nil || len(got) != 1 {
		t.Errorf("%v %q", err, got)
	}
}

func TestWarning(t *testing.T) {
	for l, want := range map[string]string{
		"W: Failed to fetch https://a/InRelease  refused":      "Failed to fetch https://a/InRelease  refused",
		"W: Some index files failed to download. They have...": "",
		"Reading package lists...":                             "",
	} {
		if w, ok := Warning(l); ok != (want != "") || ok && w != want {
			t.Errorf("%s: %q %v", l, w, ok)
		}
	}
}

// Ctrl-C while waiting ends the wait.
func TestRunInterrupted(t *testing.T) {
	defer interrupted.Store(false)
	defer func(d time.Duration) { Poll = d }(Poll)
	Poll = 50 * time.Millisecond
	fakeSudo(t, "echo 'E: Could not get lock /x/lock. It is held by process 1 (y)'; exit 100\n")
	time.AfterFunc(100*time.Millisecond, func() { syscall.Kill(os.Getpid(), syscall.SIGINT) })
	var said string
	if err := Run(io.Discard, func(l string) { said += l }, "update"); err == nil || !Interrupted() {
		t.Errorf("err %v, interrupted %v", err, Interrupted())
	}
	if strings.Contains(said, "finishing") {
		t.Errorf("a download has nothing to finish: %q", said)
	}
}
