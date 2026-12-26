package build

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/fetch"
)

// vendorDeb packs a vendor's .deb: control text, compression, and more bytes
// for the control member and the contents.
func vendorDeb(t *testing.T, control, compress string, more, data int) []byte {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "DEBIAN"), 0o755)
	os.MkdirAll(filepath.Join(dir, "usr/share/x"), 0o755)
	os.WriteFile(filepath.Join(dir, "DEBIAN", "control"), []byte(control), 0o644)
	random := func(name string, n int) {
		b := make([]byte, n)
		rand.Read(b)
		os.WriteFile(filepath.Join(dir, name), b, 0o644)
	}
	random("DEBIAN/md5sums", more)
	random("usr/share/x/data", data)
	out := filepath.Join(t.TempDir(), "x.deb")
	if b, err := exec.Command("dpkg-deb", "--root-owner-group", "-Z"+compress, "-b", dir, out).CombinedOutput(); err != nil {
		t.Fatalf("%s", b)
	}
	b, _ := os.ReadFile(out)
	return b
}

const vendorControl = "Package: chat\nVersion: 2.0\nArchitecture: amd64\nMaintainer: v\nInstalled-Size: 4096\nDepends: libc6, libextra (>= 2)\nConflicts: chat-beta\nDescription: Chat\n"

func TestPeek(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	files := map[string][]byte{}
	var sent atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/whole/") {
			r.Header.Del("Range")
		}
		n := &counted{ResponseWriter: w}
		http.ServeContent(n, r, "x", time.Time{}, bytes.NewReader(files[filepath.Base(r.URL.Path)]))
		sent.Add(n.n)
	}))
	defer srv.Close()
	fetch.Client = srv.Client()

	for _, z := range []string{"gzip", "xz", "zstd"} {
		files[z] = vendorDeb(t, vendorControl, z, 100, 1<<20)
	}
	files["kernel"] = vendorDeb(t, vendorControl, "xz", 200<<10, 1<<20) // its list of files does not fit the first read
	files["text"] = []byte("<html>not found</html>")
	files["cut"] = files["kernel"][:100<<10]
	for name, b := range files {
		sent.Store(0)
		control, size, err := Peek(catalog.Source{URL: srv.URL + "/" + name, SHA256: "none"}, t.TempDir(), t.TempDir())
		if name == "text" || name == "cut" {
			if err == nil || !strings.Contains(err.Error(), "not a .deb") {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err != nil || control != vendorControl || size != int64(len(b)) || SizeOf(control) != 4<<20 {
			t.Errorf("%s: size %d of %d, %v\n%s", name, size, len(b), err, control)
		}
		if n := sent.Load(); n > 400<<10 {
			t.Errorf("%s: %d bytes sent for a control file", name, n)
		}
		if control, size, err := Peek(catalog.Source{URL: srv.URL + "/whole/" + name, SHA256: "none"}, t.TempDir(), t.TempDir()); err != nil || control != vendorControl || size != int64(len(b)) {
			t.Errorf("%s, a server without ranges: size %d, %v", name, size, err)
		}
	}

	// A file already in the cache answers for itself.
	srv.Close()
	cache, h := t.TempDir(), sha256.Sum256(files["xz"])
	os.MkdirAll(filepath.Join(cache, "sources"), 0o755)
	os.WriteFile(filepath.Join(cache, "sources", hex.EncodeToString(h[:])), files["xz"], 0o644)
	if control, size, err := Peek(catalog.Source{URL: srv.URL + "/xz", SHA256: hex.EncodeToString(h[:])}, cache, t.TempDir()); err != nil || control != vendorControl || size != int64(len(files["xz"])) {
		t.Errorf("cached: %d %v", size, err)
	}
}

type counted struct {
	http.ResponseWriter
	n int64
}

func (c *counted) Write(b []byte) (int, error) {
	n, err := c.ResponseWriter.Write(b)
	c.n += int64(n)
	return n, err
}

func TestControlEnd(t *testing.T) {
	member := func(name string, size int, body string) string {
		return fmt.Sprintf("%-16s%-12s%-6s%-6s%-8s%-10d`\n%s", name, "0", "0", "0", "100644", size, body)
	}
	head := "!<arch>\n" + member("debian-binary", 4, "2.0\n")
	for _, c := range []struct {
		name, b string
		want    int64
	}{
		{"control next", head + member("control.tar.xz", 100, ""), 8 + 64 + 60 + 100},
		{"odd member first", head + member("_mark", 3, "abc\n") + member("control.tar.xz/", 10, ""), 8 + 64 + 64 + 60 + 10},
		{"header cut", head + "control.tar", 8 + 64 + 60},
		{"no archive", "PK\x03\x04", -1},
		{"empty", "", -1},
		{"bad size", "!<arch>\n" + strings.Repeat("x", 60), -1},
		{"negative size", "!<arch>\n" + member("x", -60, ""), -1},
	} {
		if got := controlEnd([]byte(c.b)); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

// What apt is asked to plan is what dovy then builds: the same control file.
func TestStubsMatchBuilds(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	cache := t.TempDir()
	os.MkdirAll(filepath.Join(cache, "sources"), 0o755)
	source := func(control string) (catalog.Source, string) {
		b := vendorDeb(t, control, "xz", 10, 1000)
		h := sha256.Sum256(b)
		sum := hex.EncodeToString(h[:])
		p := filepath.Join(cache, "sources", sum)
		os.WriteFile(p, b, 0o644)
		return catalog.Source{URL: "https://example.org/" + sum + ".deb", SHA256: sum}, p
	}
	control := func(deb string) string {
		c, err := Control(deb)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	s, path := source(vendorControl)
	vendor := &catalog.Recipe{Name: "chat", Kind: catalog.UpstreamBinary, Version: "2.0", Release: "catalog-2026.12.25.1", UserNotes: "log in",
		Sources: []catalog.Source{s}, Packages: []string{"libnss3"}, Conflicts: []string{"chat-dev"}, Replaces: []string{"oldchat"}, Replaced: []string{"oldchat manual"}}
	repacked := &catalog.Recipe{Name: "chat", Kind: catalog.VendorRepository, Version: "2.0", Packages: []string{"chat", "libgbm1"},
		Repo: &catalog.Repository{Name: "v", Repack: true}, Scripts: map[string]string{"postinst": "#!/bin/sh\n"}}

	real, err := Recipe(vendor, 13, cache)
	if err != nil {
		t.Fatal(err)
	}
	if _, d, err := Stubs(vendor, []string{vendorControl}, "2.0-1~dovy13", t.TempDir()); err != nil || control(d) != control(real) {
		t.Errorf("vendor .deb: %v\n--- planned\n%s--- built\n%s", err, control(d), control(real))
	}
	if real, err = Repack(repacked, path, "2.0-1~dovy13", cache); err != nil {
		t.Fatal(err)
	}
	if _, d, err := Stubs(repacked, []string{vendorControl}, "2.0-1~dovy13", t.TempDir()); err != nil || control(d) != control(real) {
		t.Errorf("repacked: %v\n--- planned\n%s--- built\n%s", err, control(d), control(real))
	}

	image, headers := strings.Replace(vendorControl, "chat\n", "linux-image-x\n", 1), strings.Replace(vendorControl, "chat\n", "linux-headers-x\n", 1)
	s1, _ := source(image)
	s2, _ := source(headers)
	kernel := &catalog.Recipe{Name: "kernel", Kind: catalog.UpstreamBinary, Version: "7", Maintainer: "t", Description: "K", Sources: []catalog.Source{s1, s2}}
	parts, meta, err := Parts(kernel, 13, cache)
	if err != nil {
		t.Fatal(err)
	}
	stubs, stub, err := Stubs(kernel, []string{image, headers}, "7-1~dovy13", t.TempDir())
	if err != nil || len(stubs) != 2 || control(stub) != control(meta) {
		t.Fatalf("several packages: %v %v", stubs, err)
	}
	for i := range parts {
		if stubs[i].Package != parts[i].Package || control(stubs[i].Path) != control(parts[i].Path) {
			t.Errorf("part %d: planned %+v, built %+v", i, stubs[i], parts[i])
		}
	}
	if _, _, err := Stubs(vendor, []string{headers}, "2.0-1~dovy13", t.TempDir()); err == nil || !strings.Contains(err.Error(), "recipe expects") {
		t.Errorf("another package: %v", err)
	}
}

// The vendor's fields are checked by no sha256 yet: they name no path.
func TestStubsStayInFolder(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	r := &catalog.Recipe{Name: "chat", Kind: catalog.UpstreamBinary, Version: "2.0", Sources: []catalog.Source{{}}}
	top := t.TempDir()
	out := filepath.Join(top, "a", "stubs")
	os.MkdirAll(out, 0o755)
	hostile := strings.Replace(vendorControl, "amd64", "/../../outside", 1)
	_, d, err := Stubs(r, []string{hostile}, "2.0-1~dovy13", out)
	if err == nil && filepath.Dir(d) != out {
		t.Errorf("made %s, outside %s", d, out)
	}
	if left, _ := filepath.Glob(filepath.Join(top, "*.deb")); len(left) > 0 {
		t.Errorf("written outside: %v", left)
	}
	if left, _ := filepath.Glob(filepath.Join(top, "a", "*.deb")); len(left) > 0 {
		t.Errorf("written outside: %v", left)
	}
}
