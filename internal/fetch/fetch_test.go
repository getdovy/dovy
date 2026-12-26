package fetch

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	Pause = time.Millisecond
	os.Exit(m.Run())
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// flaky serves body, whole or in the part asked for; the first answers go to
// fail, one after the other.
func flaky(t *testing.T, body string, ranges bool, fail ...func(http.ResponseWriter, *http.Request)) (url string, asked *[]string) {
	t.Helper()
	asked = &[]string{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := len(*asked)
		*asked = append(*asked, r.Header.Get("Range"))
		if n < len(fail) {
			fail[n](w, r)
			return
		}
		if !ranges {
			r.Header.Del("Range")
		}
		http.ServeContent(w, r, "f", time.Time{}, strings.NewReader(body))
	}))
	t.Cleanup(srv.Close)
	Client = srv.Client()
	return srv.URL + "/f", asked
}

// cut sends n bytes of what was asked for, then drops the connection.
func cut(body string, n int) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		from := 0
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &from); err == nil {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, len(body)-1, len(body)))
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(body)-from))
		if from > 0 {
			w.WriteHeader(http.StatusPartialContent)
		}
		w.Write([]byte(body[from : from+n]))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
}

func status(code int) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func TestGet(t *testing.T) {
	body := "pfetch"
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(body))
	}))
	defer srv.Close()
	Client = srv.Client()
	h := sha256.Sum256([]byte(body))
	sum := hex.EncodeToString(h[:])
	dir := t.TempDir()

	p, err := Get(srv.URL+"/f", sum, dir)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != body {
		t.Errorf("content %q", b)
	}
	// Cached: served without the network.
	srv.Close()
	if _, err := Get(srv.URL+"/f", sum, dir); err != nil {
		t.Errorf("cache: %v", err)
	}

	srv2 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("other")) }))
	defer srv2.Close()
	Client = srv2.Client()
	bad := strings.Repeat("0", 64)
	if _, err := Get(srv2.URL+"/f", bad, dir); err == nil || !strings.Contains(err.Error(), "recipe has") {
		t.Errorf("mismatch: %v", err)
	}
	if _, err := os.Stat(dir + "/" + bad); err == nil {
		t.Error("mismatched file kept")
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("leftovers: %v", left)
	}
	if _, err := Get("http://example.org/f", sum, dir); err == nil {
		t.Error("http accepted")
	}
}

// A server that sends no Content-Length: the size from the index stands in.
func TestGetSizedProgress(t *testing.T) {
	body := strings.Repeat("x", 4096)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body[:2048]))
		w.(http.Flusher).Flush() // chunked: no Content-Length
		w.Write([]byte(body[2048:]))
	}))
	defer srv.Close()
	Client = srv.Client()
	h := sha256.Sum256([]byte(body))
	var totals []int64
	Progress = func(_ string, _, total int64) { totals = append(totals, total) }
	defer func() { Progress = nil }()
	if _, err := GetSized(srv.URL+"/f", hex.EncodeToString(h[:]), 4096, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if len(totals) == 0 || totals[len(totals)-1] != 4096 {
		t.Errorf("totals %v, want 4096", totals)
	}
}

func TestStall(t *testing.T) {
	stop := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("start"))
		w.(http.Flusher).Flush()
		<-stop
	}))
	defer srv.Close()
	defer close(stop)
	Client = srv.Client()
	defer func(d time.Duration, n int) { Stall, Tries = d, n }(Stall, Tries)
	Stall, Tries = 100*time.Millisecond, 1
	if _, err := Get(srv.URL+"/f", strings.Repeat("0", 64), t.TempDir()); err == nil || !strings.Contains(err.Error(), "no data") {
		t.Errorf("got %v", err)
	}
}

// A dropped connection or a busy server does not end the run, and a download
// goes on where it was cut.
func TestRetry(t *testing.T) {
	body := strings.Repeat("0123456789", 1000)
	url, asked := flaky(t, body, true, status(503), cut(body, 4000), status(429), cut(body, 100))
	dir := t.TempDir()
	p, err := Get(url, sha(body), dir)
	if err == nil {
		t.Fatal("5 answers used, 4 tries allowed")
	}
	if fi, err := os.Stat(filepath.Join(dir, sha(body)+".part")); err != nil || fi.Size() != 4100 {
		t.Fatalf("what a failed run got is kept for the next: %v %v", fi, err)
	}
	if p, err = Get(url, sha(body), dir); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != body {
		t.Errorf("%d bytes", len(b))
	}
	if got := strings.Join(*asked, " "); got != "  bytes=4000- bytes=4000- bytes=4100-" {
		t.Errorf("asked for %q", got)
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("leftovers: %v", left)
	}
}

// Trying again gives the same answer: the error is told at once.
func TestNoRetry(t *testing.T) {
	url, asked := flaky(t, "x", true, status(404), status(403))
	for _, want := range []string{"404", "403"} {
		if _, err := Get(url, sha("x"), t.TempDir()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v", err)
		}
	}
	dir := t.TempDir()
	if _, err := Get(url, sha("y"), dir); err == nil || !strings.Contains(err.Error(), "recipe has") {
		t.Errorf("wrong sha256: %v", err)
	}
	if left, _ := os.ReadDir(dir); len(*asked) != 3 || len(left) != 0 {
		t.Errorf("asked %d times, left %v", len(*asked), left)
	}
}

func TestResume(t *testing.T) {
	body := strings.Repeat("0123456789", 1000)
	for _, c := range []struct {
		name, part string
		ranges     bool
		asked      string
	}{
		{"part fits", body[:6000], true, "bytes=6000-"},
		{"server without ranges", body[:6000], false, "bytes=6000-"},
		{"part of another file", strings.Repeat("x", 6000), true, "bytes=6000- "},
		{"part longer than the file", body + "x", true, "bytes=10001- "},
		{"complete, only not named", body, true, ""},
	} {
		url, asked := flaky(t, body, c.ranges)
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, sha(body)+".part"), []byte(c.part), 0o644)
		p, err := Get(url, sha(body), dir)
		if b, _ := os.ReadFile(p); err != nil || string(b) != body {
			t.Errorf("%s: %v, %d bytes", c.name, err, len(b))
		}
		if got := strings.Join(*asked, " "); got != c.asked {
			t.Errorf("%s: asked for %q, want %q", c.name, got, c.asked)
		}
	}
}

// Two dovys at once do not write into the same part.
func TestPartInUse(t *testing.T) {
	url, _ := flaky(t, "body", true)
	dir := t.TempDir()
	f, _ := os.Create(filepath.Join(dir, sha("body")+".part"))
	defer f.Close()
	f.WriteString("oth")
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if p, err := Get(url, sha("body"), dir); err != nil || hashOf(p) != sha("body") {
		t.Errorf("%q %v", p, err)
	}
	if b, _ := os.ReadFile(f.Name()); string(b) != "oth" {
		t.Errorf("the other's part became %q", b)
	}
}

// The size from a signed index bounds what is written.
func TestSizeBound(t *testing.T) {
	endless := func(w http.ResponseWriter, _ *http.Request) {
		for range 1000 {
			if _, err := w.Write(make([]byte, 1<<16)); err != nil {
				return
			}
		}
	}
	url, _ := flaky(t, "", false, endless)
	var most atomic.Int64
	Progress = func(_ string, got, _ int64) { most.Store(got) }
	defer func() { Progress = nil }()
	dir := t.TempDir()
	if _, err := GetSized(url, sha("x"), 100, dir); err == nil || !strings.Contains(err.Error(), "larger than the 100 bytes") {
		t.Errorf("got %v", err)
	}
	if left, _ := os.ReadDir(dir); most.Load() > 101 || len(left) != 0 {
		t.Errorf("wrote %d bytes, left %v", most.Load(), left)
	}
}

// A plan reads the start of a file only, whatever the server can do.
func TestStart(t *testing.T) {
	body := strings.Repeat("0123456789", 1000)
	for _, ranges := range []bool{true, false} {
		url, asked := flaky(t, body, ranges, status(502))
		b, size, err := Start(url, 25)
		if err != nil || string(b) != body[:25] || size != int64(len(body)) {
			t.Errorf("ranges %v: %q %d %v", ranges, b, size, err)
		}
		if (*asked)[1] != "bytes=0-24" {
			t.Errorf("asked for %q", *asked)
		}
		if b, _, err := Start(url, 1<<20); err != nil || string(b) != body {
			t.Errorf("ranges %v: a shorter file: %d bytes, %v", ranges, len(b), err)
		}
	}
}

func TestRedirect(t *testing.T) {
	plain, _ := http.NewRequest("GET", "http://example.org/f", nil)
	tls, _ := http.NewRequest("GET", "https://example.org/f", nil)
	if httpsOnly(plain, nil) == nil || httpsOnly(tls, nil) != nil || httpsOnly(tls, make([]*http.Request, 10)) == nil {
		t.Error("redirect policy")
	}
}

// Where a redirect led is signed, and hundreds of characters long.
func TestErrorNamesTheFile(t *testing.T) {
	url, _ := flaky(t, "", false, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://127.0.0.1:1/f?sig=abc", http.StatusFound)
	})
	defer func(n int) { Tries = n }(Tries)
	Tries = 1
	_, err := Get(url, sha("x"), t.TempDir())
	if err == nil || !strings.HasPrefix(err.Error(), url+": ") || strings.Contains(err.Error(), "sig=") {
		t.Errorf("got %v", err)
	}
}
