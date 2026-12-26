package build

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/fetch"
)

// apt plans with vendors' control files, before any download: from the signed
// index of a repacked repository, or the first bytes of a pinned .deb.

// maxControl bounds the search for a control file. The largest in the catalog, a
// kernel's, is 180 KB.
const maxControl = 16 << 20

// Peek reads a pinned .deb's control file and size, from the cache or the file's
// first bytes. No sha256 covers those: only the plan uses them, and the whole
// file is checked before the build. tmp is a scratch folder.
func Peek(s catalog.Source, cache, tmp string) (control string, size int64, err error) {
	p := filepath.Join(cache, "sources", s.SHA256)
	if fi, err := os.Stat(p); err == nil {
		if control, err := Control(p); err == nil {
			return control, fi.Size(), nil
		}
	}
	var b []byte
	for n := int64(64 << 10); ; {
		if b, size, err = fetch.Start(s.URL, n); err != nil {
			return "", 0, err
		}
		end, have := controlEnd(b), int64(len(b))
		if end >= 0 && end <= have {
			break
		}
		if end < 0 || end > maxControl || have < n { // have < n: the file ends before its control member does
			return "", 0, fmt.Errorf("%s: not a .deb", s.URL)
		}
		n = end
	}
	f, err := os.CreateTemp(tmp, "control-")
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		control, err = Control(f.Name())
	}
	if err != nil {
		return "", 0, fmt.Errorf("%s: %w", s.URL, err)
	}
	return control, size, nil
}

// Control is a .deb's control file.
func Control(path string) (string, error) {
	var errb bytes.Buffer
	cmd := exec.Command("dpkg-deb", "-f", path)
	cmd.Stderr = &errb
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("dpkg-deb -f: %s", strings.TrimSpace(errb.String()))
	}
	return string(out), nil
}

// controlEnd is the offset where a .deb's control member ends; -1 when b is no ar
// archive.
func controlEnd(b []byte) int64 {
	if !bytes.HasPrefix(b, []byte("!<arch>\n")) {
		return -1
	}
	const header = 60
	for at := int64(8); ; {
		if at+header > int64(len(b)) {
			return at + header
		}
		h := b[at : at+header]
		size, err := strconv.ParseInt(strings.TrimSpace(string(h[48:58])), 10, 64)
		if err != nil || size < 0 {
			return -1
		}
		at += header + size
		if bytes.HasPrefix(h, []byte("control.tar")) {
			return at
		}
		at += size % 2 // members start at even offsets
	}
}

// Stubs packs a recipe's packages as Parts and Repack will, from the control
// files alone, into out.
func Stubs(r *catalog.Recipe, controls []string, version, out string) ([]Part, string, error) {
	work := filepath.Join(out, "work", r.Name)
	one := func(i int, want string) (string, error) {
		_, fields, err := stamp(r, controls[i], want, version)
		if err != nil {
			return "", err
		}
		dir := filepath.Join(work, fmt.Sprint(i))
		if err := os.MkdirAll(filepath.Join(dir, "DEBIAN"), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(dir, "DEBIAN", "control"), []byte(fields), 0o644); err != nil {
			return "", err
		}
		// No vendor field in the path: none is checked yet, and dpkg-deb only warns
		// of an architecture such as "/../../x".
		d := filepath.Join(out, fmt.Sprintf("%s_%d.deb", r.Name, i))
		if b, err := exec.Command("dpkg-deb", "--root-owner-group", "-Znone", "-b", dir, d).CombinedOutput(); err != nil {
			return "", fmt.Errorf("%s: dpkg-deb -b: %s", r.Name, strings.TrimSpace(string(b)))
		}
		return d, nil
	}
	if IsDeb(r) && len(r.Sources) > 1 {
		return several(r, version, work, out, func(i int) (string, error) { return one(i, "") })
	}
	d, err := one(0, r.Package())
	return nil, d, err
}

// SizeOf is a package's installed size in bytes, from its control file; 0 when
// missing.
func SizeOf(control string) int64 {
	kib, _ := strconv.ParseInt(field(control, "Installed-Size"), 10, 64)
	return kib * 1024
}
