package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// escape is the classic way out of a chroot for root: chroot deeper while
// the working directory stays outside, then walk up.
const escape = `perl -e 'mkdir "/tmp/x"; chroot("/tmp/x") or die; chdir("..") for 1..64; chroot(".") or die;
print((-e $ARGV[0]) ? "visible\n" : "hidden\n")' "$SECRET" >/build/result`

// Needs the network, mmdebstrap and uidmap.
func TestHostHidden(t *testing.T) {
	if os.Getenv("DOVY_TEST_SANDBOX") == "" {
		t.Skip("set DOVY_TEST_SANDBOX=1")
	}
	if err := Check(); err != nil {
		t.Skip(err)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	b := &Box{Dir: filepath.Join(cache, "dovy-test", "sandbox"), Codename: "trixie", Log: os.Stderr}
	if err := b.Base(); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(t.TempDir(), "host-file")
	os.WriteFile(secret, nil, 0o644)
	work := filepath.Join(cache, "dovy-test", "work")
	os.MkdirAll(work, 0o755)
	defer Remove(work)
	if err := b.Run("", work, "SECRET="+secret+"\n"+escape, false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(work, "result"))
	if strings.TrimSpace(string(got)) != "hidden" {
		t.Errorf("host file from inside the sandbox: %q", got)
	}
}

// The newest version of each package and architecture stays; files that are
// not apt's name_version_arch.deb are left alone.
func TestPruneArchives(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{
		"gcc-14_14.2.0-19_amd64.deb", "gcc-14_14.2.0-20_amd64.deb",
		"libc6_2.41-12_amd64.deb", "libc6_2.41-12_i386.deb",
		"tzdata_2025b-4+deb13u1_all.deb", "tzdata_2025b-4_all.deb",
		"bash_1%3a5.2-1_amd64.deb", "bash_5.3-1_amd64.deb", // the epoch wins
		"lock", "odd.deb",
	} {
		os.WriteFile(filepath.Join(dir, f), nil, 0o644)
	}
	pruneArchives(dir)
	es, _ := os.ReadDir(dir)
	var got []string
	for _, e := range es {
		got = append(got, e.Name())
	}
	want := "bash_1%3a5.2-1_amd64.deb gcc-14_14.2.0-20_amd64.deb libc6_2.41-12_amd64.deb libc6_2.41-12_i386.deb lock odd.deb tzdata_2025b-4+deb13u1_all.deb"
	if strings.Join(got, " ") != want {
		t.Errorf("kept %v\nwant %s", got, want)
	}
}

// After a run only the base and its own packages stay.
func TestTrim(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("base.id", "x")
	write("base/var/lib/dpkg/status", "Package: bash\nStatus: install ok installed\nArchitecture: amd64\nVersion: 5.2-1\nDescription: shell\n Version: 9 in a text\n\nPackage: login\nArchitecture: amd64\nVersion: 1:4.16-2\n")
	for _, f := range []string{"bash_5.2-1_amd64.deb", "login_1%3a4.16-2_amd64.deb", "llvm_19_amd64.deb", "bash_5.1-1_amd64.deb", "lock"} {
		write("archives/"+f, "")
	}
	write("layers/ghostty/up/usr/bin/zig", "")
	write("run-123/up/x", "")
	write("base.tar", "")
	Trim(dir)
	var got []string
	filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
		if !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			got = append(got, rel)
		}
		return nil
	})
	want := "archives/bash_5.2-1_amd64.deb archives/lock archives/login_1%3a4.16-2_amd64.deb base/var/lib/dpkg/status base.id"
	if strings.Join(got, " ") != want {
		t.Errorf("got  %s\nwant %s", strings.Join(got, " "), want)
	}
	if _, err := os.Stat(filepath.Join(dir, "layers")); err == nil {
		t.Error("layers kept")
	}
	Trim(filepath.Join(dir, "none")) // nothing built from source yet
}
