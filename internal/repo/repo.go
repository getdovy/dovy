// Package repo keeps dovy's local flat apt repository, writable only by root.
package repo

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Dir is the repository: deb [trusted=yes] file:/var/lib/dovy/repo ./
const Dir = "/var/lib/dovy/repo"

type Root func(args ...string) error

// Sudo runs a command as root. Its stderr is in the error; dpkg's is shown.
func Sudo(args ...string) error {
	var said bytes.Buffer
	cmd := exec.Command("sudo", append([]string{"--"}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, &said
	if args[0] == "dpkg" {
		cmd.Stderr = os.Stderr
	}
	if err := cmd.Run(); err != nil {
		if s := strings.TrimSpace(said.String()); s != "" {
			return fmt.Errorf("sudo %s", s)
		}
		return fmt.Errorf("sudo %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

// Direct is for tests.
func Direct(args ...string) error {
	if b, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %s", strings.Join(args, " "), strings.TrimSpace(string(b)))
	}
	return nil
}

// The index lists what dovy installed even without its .deb: apt then knows the
// installed version as dovy's, which keeps a replacement of a Debian package in
// place (ADR 0016).

// entry is a package of the index: its stanza and its file's name.
type entry struct{ stanza, file string }

func (e entry) field(name string) string { return stanzaField(e.stanza, name) }

// Publish adds debs to the index before they are installed, replacing earlier
// versions.
func Publish(dir string, debs []string, root Root) error {
	index, old := entries(dir), []string{}
	var add []string
	for _, p := range debs {
		st, err := stanza(p)
		if err != nil {
			return err
		}
		e := entry{st, filepath.Base(p)}
		if prev, ok := index[e.field("Package")]; ok && prev.file != e.file {
			old = append(old, prev.file)
		}
		index[e.field("Package")] = e
		if filepath.Dir(p) != filepath.Clean(dir) { // else already here: a reinstall's copy
			add = append(add, p)
		}
	}
	return write(dir, index, add, old, root)
}

// Settle runs after a successful run. The index keeps the installed packages; a
// file goes with its entry, or alone when again says it can be downloaded. changed
// reports a removed entry, for apt to be told.
func Settle(dir string, installed map[string]string, again func(recipe string) bool, root Root) (changed bool, err error) {
	index, files := entries(dir), map[string]bool{}
	for name, e := range index {
		v, ok := installed[name]
		if !ok {
			delete(index, name)
			changed = true
			continue
		}
		// Another version: published by an interrupted run, possibly still needed.
		files[e.file] = v != e.field("Version") || !again(e.field("X-Dovy-Recipe"))
	}
	var old []string
	present, _ := filepath.Glob(filepath.Join(dir, "*.deb"))
	for _, p := range present {
		if f := filepath.Base(p); !files[f] {
			old = append(old, f)
		}
	}
	if !changed {
		return false, remove(dir, old, root)
	}
	return true, write(dir, index, nil, old, root)
}

// write puts the index in place after the files it names and before old ones go.
func write(dir string, index map[string]entry, add, old []string, root Root) error {
	tmp, err := os.MkdirTemp("", "dovy-repo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	var packages strings.Builder
	for _, name := range sortedKeys(index) {
		packages.WriteString(index[name].stanza + "\n")
	}
	for name, text := range map[string]string{"Packages": packages.String(), "Release": release(packages.String(), time.Now())} {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(text), 0o644); err != nil {
			return err
		}
	}
	if err := root("install", "-d", "-m", "755", dir); err != nil {
		return err
	}
	if len(add) > 0 {
		if err := root(append([]string{"install", "-m", "644", "-t", dir, "--"}, add...)...); err != nil {
			var cut []string // what a full disk left of them
			for _, p := range add {
				cut = append(cut, filepath.Base(p))
			}
			remove(dir, cut, root)
			return err
		}
	}
	const swap = `for f in Packages Release; do install -m 644 "$1/$f" "$2/.$f.new"; done
for f in Packages Release; do mv -f "$2/.$f.new" "$2/$f"; done`
	if err := root("sh", "-ec", swap, "sh", tmp, dir); err != nil {
		return err
	}
	return remove(dir, old, root)
}

func remove(dir string, files []string, root Root) error {
	if len(files) == 0 {
		return nil
	}
	args := []string{"rm", "-f", "--"}
	for _, f := range files {
		args = append(args, filepath.Join(dir, f))
	}
	return root(args...)
}

// entries is the index by package. A .deb not listed, or with another size, is
// read again; an unreadable one is left out.
func entries(dir string) map[string]entry {
	index, listed := map[string]entry{}, map[string]bool{}
	b, _ := os.ReadFile(filepath.Join(dir, "Packages"))
	for _, st := range strings.Split(string(b), "\n\n") {
		e := entry{strings.TrimSpace(st) + "\n", strings.TrimPrefix(stanzaField(st, "Filename"), "./")}
		name := e.field("Package")
		if name == "" || e.file == "" || e.file != filepath.Base(e.file) {
			continue
		}
		if fi, err := os.Stat(filepath.Join(dir, e.file)); err == nil && fmt.Sprint(fi.Size()) != e.field("Size") {
			continue
		}
		index[name], listed[e.file] = e, true
	}
	present, _ := filepath.Glob(filepath.Join(dir, "*.deb"))
	for _, p := range present {
		if listed[filepath.Base(p)] {
			continue
		}
		st, err := stanza(p)
		if err != nil {
			continue
		}
		e := entry{st, filepath.Base(p)}
		if _, ok := index[e.field("Package")]; !ok {
			index[e.field("Package")] = e
		}
	}
	return index
}

func stanza(deb string) (string, error) {
	b, err := exec.Command("dpkg-deb", "-f", deb).Output()
	if err != nil {
		return "", fmt.Errorf("dpkg-deb -f %s: %w", deb, err)
	}
	sum, size, err := hashFile(deb)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%sFilename: ./%s\nSize: %d\nSHA256: %s\n", b, filepath.Base(deb), size, sum), nil
}

func release(packages string, now time.Time) string {
	h := sha256.Sum256([]byte(packages))
	return fmt.Sprintf(`Origin: dovy
Label: dovy
Suite: dovy
Codename: dovy
Date: %s
Architectures: amd64 all
Description: packages built by dovy
SHA256:
 %s %d Packages
`, now.UTC().Format(time.RFC1123), hex.EncodeToString(h[:]), len(packages))
}

func hashFile(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

// Find returns the .deb only when it is still here and its SHA256 matches the
// index, so a reinstall can skip the build.
func Find(dir, pkg, version string) (string, bool) {
	e, ok := entries(dir)[pkg]
	if !ok || e.field("Version") != version {
		return "", false
	}
	p := filepath.Join(dir, e.file)
	sum, _, err := hashFile(p)
	return p, err == nil && sum == e.field("SHA256")
}

func stanzaField(st, name string) string {
	for _, l := range strings.Split(st, "\n") {
		if v, ok := strings.CutPrefix(l, name+":"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func sortedKeys(m map[string]entry) []string {
	k := make([]string, 0, len(m))
	for n := range m {
		k = append(k, n)
	}
	sort.Strings(k)
	return k
}
