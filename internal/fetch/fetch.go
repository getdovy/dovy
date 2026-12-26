// Package fetch downloads recipe sources and checks their sha256.
package fetch

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Stall is how long a connection may send nothing.
var Stall = 30 * time.Second

// A dropped connection or a busy server is tried Tries times, after Pause,
// doubled each time.
var (
	Tries = 4
	Pause = time.Second
)

// Client has no overall timeout: a slow large file is fine, a stalled one is not (see Stall).
var Client = &http.Client{
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: time.Minute,
		ForceAttemptHTTP2:     true,
		IdleConnTimeout:       90 * time.Second,
		// A dead connection is found and closed; another try would wait on it again.
		HTTP2: &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 15 * time.Second},
	},
	CheckRedirect: httpsOnly,
}

var errRedirect = errors.New("https only")

func httpsOnly(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("redirect to %s: %w", req.URL.Redacted(), errRedirect)
	}
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	return nil
}

// Progress: total is -1 when the server does not say. Files are fetched at the
// same time, so it is called from several goroutines.
var Progress func(url string, got, total int64)

// passing is a temporary failure: the connection, or a busy server.
type passing struct{ error }

func (p passing) Unwrap() error { return p.error }

// outdated is a failure of the recipe: its file is gone or replaced.
type outdated struct{ error }

func (o outdated) Unwrap() error { return o.error }

// Outdated reports whether err needs a newer recipe, not another try.
func Outdated(err error) bool { return errors.As(err, &outdated{}) }

// lasting: trying again gives the same answer.
func lasting(err error) bool {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	return errors.As(err, &dns) && dns.IsNotFound || errors.As(err, &cert) || errors.Is(err, errRedirect)
}

func retry(f func() error) error {
	for try := 1; ; try++ {
		err := f()
		if p := (passing{}); !errors.As(err, &p) || try >= Tries {
			return err
		}
		time.Sleep(Pause << (try - 1))
	}
}

// get asks for the bytes a Range header names, or for the whole file.
func get(url, span string) (*http.Response, io.Reader, func(), error) {
	if !strings.HasPrefix(url, "https://") {
		return nil, nil, nil, fmt.Errorf("%s: https only", url)
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		return nil, nil, nil, err
	}
	if span != "" {
		req.Header.Set("Range", "bytes="+span)
	}
	resp, err := Client.Do(req)
	if err != nil {
		cancel()
		last := lasting(err)
		if u := (*neturl.Error)(nil); errors.As(err, &u) { // it names where a redirect led, signed: hundreds of characters
			err = fmt.Errorf("%s: %w", url, u.Err)
		}
		if !last {
			err = passing{err}
		}
		return nil, nil, nil, err
	}
	switch c := resp.StatusCode; {
	case c == http.StatusOK, c == http.StatusPartialContent && span != "":
	default:
		cancel()
		resp.Body.Close()
		err := fmt.Errorf("%s: %s", url, resp.Status)
		if c >= 500 || c == http.StatusTooManyRequests || c == http.StatusRequestTimeout || c == http.StatusRequestedRangeNotSatisfiable {
			err = passing{err}
		} else if c == http.StatusNotFound || c == http.StatusGone {
			err = outdated{err}
		}
		return resp, nil, nil, err
	}
	t := time.AfterFunc(Stall, cancel)
	body := readerFunc(func(p []byte) (int, error) {
		n, err := resp.Body.Read(p)
		if n > 0 {
			t.Reset(Stall)
		}
		if err != nil && ctx.Err() != nil {
			err = fmt.Errorf("no data for %s", Stall)
		}
		if err != nil && err != io.EOF {
			err = passing{fmt.Errorf("%s: %w", url, err)}
		}
		return n, err
	})
	return resp, body, func() { t.Stop(); cancel(); resp.Body.Close() }, nil
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// whole is the size of the file resp is about, or a part of; -1 when unknown.
func whole(resp *http.Response) int64 {
	if resp.StatusCode != http.StatusPartialContent {
		return resp.ContentLength
	}
	_, total, _ := strings.Cut(resp.Header.Get("Content-Range"), "/")
	if n, err := strconv.ParseInt(total, 10, 64); err == nil {
		return n
	}
	return -1
}

// Get names files by sha256; a cached file with a wrong hash is replaced.
func Get(url, sum, dir string) (string, error) { return GetSized(url, sum, -1, dir) }

// GetSized is Get with the size from a signed index: nothing larger is written.
//
// A partial download stays as <sum>.part and is resumed by the next try or run.
// The sha256 covers the whole file, so a wrong part is noticed and fetched again.
func GetSized(url, sum string, size int64, dir string) (string, error) {
	if !strings.HasPrefix(url, "https://") {
		return "", fmt.Errorf("%s: https only", url)
	}
	path := filepath.Join(dir, sum)
	if hashOf(path) == sum {
		return path, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p, err := openPart(path)
	if err != nil {
		return "", err
	}
	defer p.f.Close()
	for {
		begun := p.have > 0
		if p.hash() != sum { // else complete: only its name was missing
			err = retry(func() error { return p.fetch(url, size) })
		}
		if err != nil {
			if q := (passing{}); !errors.As(err, &q) || p.have == 0 || p.f.Name() != path+".part" {
				os.Remove(p.f.Name()) // nothing a later run could go on from
			}
			return "", err
		}
		got := p.hash()
		if got == sum {
			return path, os.Rename(p.f.Name(), path)
		}
		if !begun {
			os.Remove(p.f.Name())
			return "", outdated{fmt.Errorf("%s: sha256 %s, recipe has %s", url, got, sum)}
		}
		if err := p.restart(); err != nil {
			return "", err
		}
	}
}

// part is a file being downloaded, hashed as it grows.
type part struct {
	f    *os.File
	sum  hash.Hash
	have int64
}

func openPart(path string) (*part, error) {
	f, err := os.OpenFile(path+".part", os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil { // another dovy is on it
		f.Close()
		if f, err = os.CreateTemp(filepath.Dir(path), ".part-"); err != nil {
			return nil, err
		}
	}
	p := &part{f: f, sum: sha256.New()}
	if p.have, err = io.Copy(p.sum, f); err != nil {
		f.Close()
		return nil, err
	}
	return p, nil
}

func (p *part) hash() string { return hex.EncodeToString(p.sum.Sum(nil)) }

func (p *part) restart() error {
	p.sum.Reset()
	p.have = 0
	if _, err := p.f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return p.f.Truncate(0)
}

// fetch gets the rest of the file, or all of it when the server has no ranges.
func (p *part) fetch(url string, size int64) error {
	span := ""
	if p.have > 0 {
		span = fmt.Sprintf("%d-", p.have)
	}
	resp, body, done, err := get(url, span)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable { // the part is not of this file
			return errors.Join(err, p.restart())
		}
		return err
	}
	defer done()
	if p.have > 0 && !(resp.StatusCode == http.StatusPartialContent && strings.HasPrefix(resp.Header.Get("Content-Range"), "bytes "+span)) {
		if err := p.restart(); err != nil {
			return err
		}
		if resp.StatusCode == http.StatusPartialContent {
			return passing{fmt.Errorf("%s: wrong range from the server", url)}
		}
	}
	total := whole(resp)
	if total <= 0 {
		total = size
	}
	if size > 0 {
		body = io.LimitReader(body, size-p.have+1)
	}
	_, err = io.Copy(&counter{p, url, total}, body)
	switch {
	case err != nil || size <= 0 || p.have == size:
		return err
	case p.have > size:
		return fmt.Errorf("%s: larger than the %d bytes in its index", url, size)
	}
	return passing{fmt.Errorf("%s: ended after %d of %d bytes", url, p.have, size)}
}

type counter struct {
	*part
	url   string
	total int64
}

func (c *counter) Write(b []byte) (int, error) {
	n, err := c.f.Write(b)
	c.sum.Write(b[:n])
	c.have += int64(n)
	if Progress != nil {
		Progress(c.url, c.have, c.total)
	}
	return n, err
}

func hashOf(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Start reads a file's first n bytes and its size (-1 when unknown). No sha256
// covers them: only a plan may use them.
func Start(url string, n int64) (b []byte, size int64, err error) {
	err = retry(func() error {
		resp, body, done, err := get(url, fmt.Sprintf("0-%d", n-1))
		if err != nil {
			return err
		}
		defer done()
		size = whole(resp)
		b, err = io.ReadAll(io.LimitReader(body, n))
		return err
	})
	return b, size, err
}

// Size is -1 when the server does not say in time.
func Size(url string) int64 {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return -1
	}
	resp, err := Client.Do(req)
	if err != nil {
		return -1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return -1
	}
	return resp.ContentLength
}

// Bytes is for keys, which are checked by fingerprint rather than sha256.
func Bytes(url string, limit int64) (b []byte, err error) {
	err = retry(func() error {
		_, body, done, err := get(url, "")
		if err != nil {
			return err
		}
		defer done()
		b, err = io.ReadAll(io.LimitReader(body, limit+1))
		if err == nil && int64(len(b)) > limit {
			err = fmt.Errorf("%s: larger than %d bytes", url, limit)
		}
		return err
	})
	return b, err
}
