// Package sandbox runs source builds unprivileged in a minimal Debian stable (ADR 0006).
package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/getdovy/dovy/internal/apt"
)

type Box struct {
	Dir      string // cache/sandbox
	Codename string // Debian release, e.g. trixie
	Log      io.Writer
	Phase    func(name string) // told when a step really runs: a cached one is never named
}

// A build's phases, timed separately: a cached step does not skew the countdown.
const (
	PhaseBase  = "preparing the sandbox"
	PhaseLayer = "installing build tools"
	PhaseBuild = "building"
)

func (b *Box) phase(name string) {
	if b.Phase != nil {
		b.Phase(name)
	}
}

// userns maps the user to root and the subuid range to the rest, so dpkg works inside.
var userns = []string{"unshare", "--map-auto", "--map-root-user", "--mount", "--pid", "--fork", "--kill-child"}

// mapped runs a short command as userns's root. Without user namespaces unshare
// fails but its helper keeps the output open: the group is killed.
func mapped(args ...string) ([]byte, error) {
	cmd := exec.Command(userns[0], append(userns[1:], args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second // counted from its end
	out, err := cmd.CombinedOutput()
	if err != nil && cmd.Process != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return out, err
}

func Check() error {
	var missing []string // all at once: one command for the user
	for _, t := range []struct{ cmd, pkg string }{{"mmdebstrap", "mmdebstrap"}, {"newuidmap", "uidmap"}} {
		if _, err := exec.LookPath(t.cmd); err != nil {
			missing = append(missing, t.pkg)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("source builds need %s: sudo apt install %s", strings.Join(missing, " and "), strings.Join(missing, " "))
	}
	if out, err := mapped("true"); err != nil {
		return fmt.Errorf("source builds need user namespaces and a subuid range (/etc/subuid): %s", strings.TrimSpace(string(out)))
	}
	return nil
}

func (b *Box) base() string     { return filepath.Join(b.Dir, "base") }
func (b *Box) archives() string { return filepath.Join(b.Dir, "archives") }

func (b *Box) baseID() string {
	id, _ := os.ReadFile(filepath.Join(b.Dir, "base.id"))
	return string(id)
}

// Base unpacks mmdebstrap's tarball inside the namespace so file owners match later steps.
func (b *Box) Base() error {
	// A base without umount predates the detached host root: made again.
	if _, err := os.Stat(filepath.Join(b.base(), "usr/bin/umount")); b.baseID() != "" && err == nil {
		return nil
	}
	b.phase(PhaseBase)
	os.Remove(filepath.Join(b.Dir, "base.id"))
	if err := os.MkdirAll(b.Dir, 0o755); err != nil {
		return err
	}
	if err := Remove(b.base()); err != nil {
		return err
	}
	tar := filepath.Join(b.Dir, "base.tar")
	defer os.Remove(tar)
	// The last base's packages are given to mmdebstrap and the new ones kept: a new
	// base takes 30 s, not 2 min. apt checks each against the index. mmdebstrap
	// copies them itself, as the user: its shell hooks run as a sandbox user that
	// cannot enter a private home, and the layers' apt leaves an unreadable
	// partial/ folder.
	arch := b.archives()
	in, out := filepath.Join(b.Dir, "base-in"), filepath.Join(b.Dir, "base-out")
	for _, d := range []string{in, out} {
		if err := Remove(d); err != nil {
			return err
		}
	}
	defer Remove(in)
	defer Remove(out)
	for _, d := range []string{arch, in, out} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	debs, _ := filepath.Glob(filepath.Join(arch, "*.deb"))
	for _, d := range debs {
		if os.Link(d, filepath.Join(in, filepath.Base(d))) != nil {
			copyFile(d, filepath.Join(in, filepath.Base(d)))
		}
	}
	mirror := "https://deb.debian.org/debian"
	c := b.Codename
	args := []string{"--mode=unshare", "--variant=buildd", "--format=tar", "--components=main",
		"--include=ca-certificates,mount",
		`--aptopt=APT::Install-Recommends "false"`, `--aptopt=Acquire::Languages "none"`,
		"--skip=download/empty", "--skip=essential/unlink",
		`--setup-hook=mkdir -p "$1"/var/cache/apt/archives`,
		"--setup-hook=sync-in " + in + " /var/cache/apt/archives",
		"--customize-hook=sync-out /var/cache/apt/archives " + out,
		`--customize-hook=rm -f "$1"/var/cache/apt/archives/*.deb`,
		c, tar,
		"deb " + mirror + " " + c + " main",
		"deb " + mirror + " " + c + "-updates main",
		"deb " + mirror + "-security " + c + "-security main",
		"deb " + mirror + " " + c + "-backports main",
	}
	if err := b.cmd("mmdebstrap", args...); err != nil {
		return fmt.Errorf("mmdebstrap: %w", err)
	}
	if err := os.MkdirAll(b.base(), 0o755); err != nil {
		return err
	}
	if err := b.cmd(userns[0], append(userns[1:], "tar", "-xpf", tar, "-C", b.base(), "--exclude=./dev/*")...); err != nil {
		return fmt.Errorf("unpacking the base: %w", err)
	}
	if err := os.WriteFile(filepath.Join(b.Dir, "base.id"), []byte(time.Now().UTC().Format(time.RFC3339Nano)), 0o644); err != nil {
		return err
	}
	got, _ := filepath.Glob(filepath.Join(out, "*.deb"))
	for _, d := range got {
		if err := os.Rename(d, filepath.Join(arch, filepath.Base(d))); err != nil {
			copyFile(d, filepath.Join(arch, filepath.Base(d)))
		}
	}
	pruneArchives(arch)
	return nil
}

// copyFile is the fallback when a link or rename cannot be made.
func copyFile(from, to string) error {
	b, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, b, 0o644)
}

// pruneArchives keeps the newest .deb of each package and architecture, as
// apt would use: the folder stays the size of one set of packages.
func pruneArchives(dir string) {
	debs, _ := filepath.Glob(filepath.Join(dir, "*.deb"))
	newest := map[string]string{} // name_arch -> file
	for _, d := range debs {
		f := strings.Split(strings.TrimSuffix(filepath.Base(d), ".deb"), "_")
		if len(f) != 3 {
			continue
		}
		key := f[0] + "_" + f[2]
		if old, ok := newest[key]; !ok || apt.Compare(debVersion(d), debVersion(old)) > 0 {
			newest[key] = d
		}
	}
	keep := map[string]bool{}
	for _, d := range newest {
		keep[d] = true
	}
	for _, d := range debs {
		f := strings.Split(strings.TrimSuffix(filepath.Base(d), ".deb"), "_")
		if len(f) == 3 && !keep[d] {
			os.Remove(d)
		}
	}
}

// Trim deletes what grows with each build: layers, build tools' packages, and
// leftovers of interrupted builds. The base and its packages stay.
func Trim(dir string) {
	left, _ := filepath.Glob(filepath.Join(dir, "run-*"))
	for _, n := range []string{"layers", "base-in", "base-out", "base.tar"} {
		left = append(left, filepath.Join(dir, n))
	}
	for _, p := range left {
		Remove(p)
	}
	status, err := os.ReadFile(filepath.Join(dir, "base", "var/lib/dpkg/status"))
	if err != nil {
		return
	}
	own := map[string]bool{}
	for _, st := range strings.Split(string(status), "\n\n") {
		f := map[string]string{}
		for _, l := range strings.Split(st, "\n") {
			if k, v, ok := strings.Cut(l, ": "); ok {
				f[k] = v
			}
		}
		own[f["Package"]+"_"+strings.ReplaceAll(f["Version"], ":", "%3a")+"_"+f["Architecture"]+".deb"] = true
	}
	debs, _ := filepath.Glob(filepath.Join(dir, "archives", "*.deb"))
	for _, d := range debs {
		if !own[filepath.Base(d)] {
			os.Remove(d)
		}
	}
}

// debVersion reads the version from apt's file name (an epoch's : is %3a).
func debVersion(path string) string {
	f := strings.Split(strings.TrimSuffix(filepath.Base(path), ".deb"), "_")
	if len(f) != 3 {
		return ""
	}
	return strings.ReplaceAll(f[1], "%3a", ":")
}

func (b *Box) Reset() error {
	os.Remove(filepath.Join(b.Dir, "base.id"))
	if err := Remove(filepath.Join(b.Dir, "layers")); err != nil {
		return err
	}
	return Remove(b.base())
}

// Layer runs with the network; it is kept while key and the base are unchanged.
func (b *Box) Layer(name, key, work, script string) (string, error) {
	dir := filepath.Join(b.Dir, "layers", name)
	h := sha256.Sum256([]byte(b.baseID() + "\n" + key))
	id := hex.EncodeToString(h[:])
	if got, _ := os.ReadFile(filepath.Join(dir, "key")); string(got) == id {
		return dir, nil
	}
	if err := Remove(dir); err != nil {
		return "", err
	}
	b.phase(PhaseLayer)
	if err := b.run(b.base(), dir, work, script, true); err != nil {
		Remove(dir)
		return "", err
	}
	return dir, os.WriteFile(filepath.Join(dir, "key"), []byte(id), 0o644)
}

func (b *Box) Run(layer, work, script string, network bool) error {
	b.phase(PhaseBuild)
	lower := b.base()
	if layer != "" {
		lower = filepath.Join(layer, "up") + ":" + lower
	}
	tmp, err := os.MkdirTemp(b.Dir, "run-")
	if err != nil {
		return err
	}
	defer Remove(tmp)
	return b.run(lower, tmp, work, script, network)
}

// run uses pivot_root, not chroot, which root can leave. Tools are named by path:
// a user's PATH has no sbin.
func (b *Box) run(lower, dir, work, script string, network bool) error {
	for _, d := range []string{filepath.Join(dir, "up"), filepath.Join(dir, "wk"), filepath.Join(dir, "root"), b.archives()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	args := append([]string{}, userns[1:]...)
	if !network {
		args = append(args, "--net")
	}
	args = append(args, "sh", "-c", setup, "sh", lower, dir, work, b.archives(), script)
	err := b.cmd(userns[0], args...)
	if err != nil && strings.Contains(err.Error(), "not supported as upperdir") {
		return fmt.Errorf("source builds need the cache on a filesystem with overlay support (ext4, btrfs, xfs): %s", b.Dir)
	}
	return err
}

const setup = `set -e
lower=$1 dir=$2 work=$3 archives=$4 script=$5
root=$dir/root
mount -t overlay overlay -o "lowerdir=$lower,upperdir=$dir/up,workdir=$dir/wk,userxattr" "$root"
mount -t proc proc "$root/proc"
mount -t tmpfs -o mode=755 tmpfs "$root/dev"
for d in null zero full random urandom tty; do
	touch "$root/dev/$d"
	mount --bind "/dev/$d" "$root/dev/$d"
done
ln -s /proc/self/fd "$root/dev/fd"
mkdir "$root/dev/pts" "$root/dev/shm"
mount -t tmpfs tmpfs "$root/dev/shm"
mount -t tmpfs tmpfs "$root/tmp"
mount --bind "$archives" "$root/var/cache/apt/archives"
mkdir -p "$root/build"
mount --bind "$work" "$root/build"
cp -L /etc/resolv.conf "$root/etc/resolv.conf" 2>/dev/null || true
cd "$root"
mkdir -p .host
/usr/sbin/pivot_root . .host
exec /usr/sbin/chroot . /usr/bin/env -i PATH=/usr/sbin:/usr/bin:/sbin:/bin HOME=/build/home LANG=C.UTF-8 \
	DEBIAN_FRONTEND=noninteractive sh -ec "umount -l /.host; rmdir /.host; mkdir -p /build/home; $script"
`

func (b *Box) cmd(name string, args ...string) error {
	c := exec.Command(name, args...)
	var tail tailBuffer
	w := io.Writer(&tail)
	if b.Log != nil {
		w = io.MultiWriter(b.Log, &tail)
	}
	c.Stdout, c.Stderr = w, w
	if err := c.Run(); err != nil {
		if s := tail.String(); s != "" {
			return errors.New(s)
		}
		return err
	}
	return nil
}

// Remove runs inside the namespace: files may be owned by subuids.
func Remove(path string) error {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := os.RemoveAll(path); err == nil {
		return nil
	}
	out, err := mapped("rm", "-rf", path)
	if err != nil {
		return fmt.Errorf("removing %s: %s", path, strings.TrimSpace(string(out)))
	}
	return nil
}

type tailBuffer struct{ lines []string }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.lines = append(t.lines, strings.Split(strings.TrimRight(string(p), "\n"), "\n")...)
	if n := len(t.lines); n > 8 {
		t.lines = t.lines[n-8:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return strings.TrimSpace(strings.Join(t.lines, "\n")) }
