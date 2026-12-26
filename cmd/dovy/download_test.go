package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/fetch"
	"github.com/getdovy/dovy/internal/ui"
)

// server answers with files by name, and notes each request.
func server(t *testing.T, files map[string][]byte) (url string, asked func() string) {
	t.Helper()
	var mu sync.Mutex
	var log []string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Path)
		mu.Lock()
		log = append(log, r.Method+" "+name)
		mu.Unlock()
		b, ok := files[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(b))
	}))
	old, progress := fetch.Client, fetch.Progress
	fetch.Client = srv.Client()
	t.Cleanup(func() { srv.Close(); fetch.Client, fetch.Progress = old, progress })
	return srv.URL + "/", func() string {
		mu.Lock()
		defer mu.Unlock()
		s := strings.Join(log, ", ")
		log = nil
		return s
	}
}

func hash(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func recipe(name, url string, files ...[]byte) *catalog.Recipe {
	r := &catalog.Recipe{Name: name, Kind: catalog.UpstreamBinary, Version: "1"}
	for i, b := range files {
		r.Sources = append(r.Sources, catalog.Source{URL: fmt.Sprintf("%s%s-%d.tar.gz", url, name, i), SHA256: hash(b)})
	}
	return r
}

// The plan knows sizes, and what of them is left to download, without
// downloading; then each file is downloaded once.
func TestSources(t *testing.T) {
	a, b := bytes.Repeat([]byte("a"), 3000), bytes.Repeat([]byte("b"), 5000)
	files := map[string][]byte{"x-0.tar.gz": a, "x-1.tar.gz": b, "y-0.tar.gz": a, "z-0.tar.gz": b}
	url, asked := server(t, files)
	cache := t.TempDir()
	s := newSources(cache, t.TempDir())
	os.MkdirAll(s.dir(), 0o755)
	os.WriteFile(filepath.Join(s.dir(), hash(b)+".part"), b[:1000], 0o644) // of a run that was cut off
	x, y, z := recipe("x", url, a, b), recipe("y", url, a), recipe("z", url, []byte("gone"))
	z.Sources[0].URL = url + "gone.tar.gz"
	s.look(x)
	s.look(y)
	s.look(z)
	each, download, exact := s.sizes([]*catalog.Recipe{x, y})
	if each[x.Package()] != 8000 || each[y.Package()] != 3000 || download != 3000+4000+3000 || !exact {
		t.Errorf("sizes %v, download %d, exact %v", each, download, exact)
	}
	if _, _, exact := s.sizes([]*catalog.Recipe{x, z}); exact {
		t.Error("a size the server did not give counts as known")
	}
	if got := asked(); strings.Contains(got, "GET") {
		t.Errorf("before the plan: %s", got)
	}

	var out bytes.Buffer
	app := &app{out: &ui.UI{Out: &out, Width: 80}}
	fetch.Progress = app.moving.at
	todo := s.of([]*catalog.Recipe{x, y}) // y's file is x's first
	if len(todo) != 2 {
		t.Fatalf("to download: %+v", todo)
	}
	if err := app.download(todo, s.dir()); err != nil {
		t.Fatal(err)
	}
	if got := asked(); strings.Count(got, "GET") != 2 {
		t.Errorf("asked: %s", got)
	}
	for _, w := range []string{"  Fetched:     x-0.tar.gz [3 KiB] sha256 ok\n", "  Fetched:     x-1.tar.gz [5 KiB] sha256 ok\n"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("lacks %q:\n%s", w, out.String())
		}
	}
	out.Reset()
	if err := app.download(todo, s.dir()); err != nil || strings.Count(out.String(), "Cached:") != 2 {
		t.Errorf("again: %v\n%s", err, out.String())
	}
}

// The first failure ends the step, and nothing more is begun or printed.
func TestDownloadFails(t *testing.T) {
	files := map[string][]byte{}
	var todo []file
	for i := range 200 {
		b := []byte(fmt.Sprint("file ", i))
		files[fmt.Sprintf("f%d", i)] = b
		todo = append(todo, file{sum: hash(b)})
	}
	url, asked := server(t, files)
	for i := range todo {
		todo[i].url = fmt.Sprintf("%sf%d", url, i)
	}
	todo[0].url = url + "missing"
	var out bytes.Buffer
	app := &app{out: &ui.UI{Out: &out, Width: 80}}
	err := app.download(todo, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "missing: 404") {
		t.Fatalf("got %v", err)
	}
	said := out.String()
	asked()
	time.Sleep(50 * time.Millisecond)
	if n := strings.Count(asked(), "GET"); n > parallel { // those on their way
		t.Errorf("%d files asked for after a failure", n)
	}
	if out.String() != said {
		t.Errorf("printed after the failure: %s", out.String())
	}
}

// One line stands for all files on their way.
func TestTransfer(t *testing.T) {
	var tr transfer
	var m ui.Meter
	tr.at("https://x/early", 5, 10) // no download step yet
	tr.begin([]file{{url: "https://x/a.deb", size: 1 << 20}, {url: "https://x/b.deb", size: 3 << 20, have: 1 << 20}})
	now := time.Now()
	if got := tr.line(&m, now); got != "[####------------]  25%  1.0 of 4.0 MiB" {
		t.Errorf("begun: %q", got)
	}
	tr.at("https://x/a.deb", 512<<10, 0)
	tr.at("https://x/b.deb", 1536<<10, 0)
	if got := tr.line(&m, now); got != "[########--------]  50%  2.0 of 4.0 MiB  a.deb, b.deb" {
		t.Errorf("both: %q", got)
	}
	tr.end("https://x/a.deb", 1<<20)
	if got := tr.line(&m, now); got != "[##########------]  62%  2.5 of 4.0 MiB  b.deb" {
		t.Errorf("one left: %q", got)
	}
	tr.begin([]file{{url: "https://x/a.deb", size: 1 << 20}, {url: "https://x/c"}})
	tr.at("https://x/c", 1<<20, 0)
	if got := tr.line(&m, now); got != "1.0 MiB  c" {
		t.Errorf("a size not known: %q", got)
	}
}

// A vendor's package is planned from its control file: the stub apt gets has
// the dependencies, and the sizes are the real ones.
func TestStubs(t *testing.T) {
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb")
	}
	vendor := controlDeb(t, "chat", "2.0", "")
	b, _ := os.ReadFile(vendor)
	url, asked := server(t, map[string][]byte{"chat.deb": b})
	tmp, cache := t.TempDir(), t.TempDir()
	r := &catalog.Recipe{Name: "chat", Kind: catalog.UpstreamBinary, Version: "2.0", Packages: []string{"libnss3"},
		Sources: []catalog.Source{{URL: url + "chat.deb", SHA256: hash(b)}}}
	setup := &catalog.Recipe{Name: "zram", Kind: catalog.Setup, Version: "1", Maintainer: "t", Description: "z"}
	tx := &txn{tmp: tmp, release: 13, src: newSources(cache, tmp), build: []*catalog.Recipe{setup, r}, versions: map[string]string{"chat": "2.0-1~dovy13", "dovy-zram": "1-1~dovy13"}}
	tx.src.look(r)
	if err := tx.src.err(r); err != nil {
		t.Fatal(err)
	}
	debs, err := tx.stubs()
	if err != nil || len(debs) != 2 || filepath.Base(debs[0]) != "dovy-zram_1-1~dovy13_all.deb" {
		t.Fatalf("%v %v", debs, err)
	}
	control, _ := exec.Command("dpkg-deb", "-f", debs[1]).Output()
	for _, w := range []string{"Version: 2.0-1~dovy13\n", "Depends: libnss3\n", "X-Dovy-Recipe: chat\n"} {
		if !strings.Contains(string(control), w) {
			t.Errorf("stub lacks %q:\n%s", w, control)
		}
	}
	if tx.ready["chat"].Download != int64(len(b)) {
		t.Errorf("size %+v", tx.ready)
	}
	if left, _ := os.ReadDir(filepath.Join(cache, "sources")); len(left) != 0 {
		t.Errorf("downloaded for a plan: %v", left)
	}
	asked()

	// A server that is down is an error before the plan.
	r2 := *r
	r2.Name, r2.Sources = "gone", []catalog.Source{{URL: url + "gone.deb", SHA256: hash(b)}}
	tx.src.look(&r2)
	if tx.src.err(r) != nil || tx.src.err(r, &r2) == nil {
		t.Error("an error belongs to its recipe")
	}
}
