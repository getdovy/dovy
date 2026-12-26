package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getdovy/dovy/internal/build"
	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/fetch"
	"github.com/getdovy/dovy/internal/ui"
)

// file is one dovy downloads: a recipe's source, or a vendor's .deb.
type file struct {
	url, sum string
	size     int64 // 0 when the server does not say
	signed   bool  // the size is from a signed index
	have     int64 // what of it the cache has
}

// sources is what a plan needs to know of recipes' files: sizes, and vendors'
// control files. Servers are asked in parallel; nothing is downloaded.
type sources struct {
	cache, tmp string
	slots      chan struct{}
	planned    sync.WaitGroup // what a plan cannot be made without
	sized      sync.WaitGroup // sizes

	mu       sync.Mutex
	files    map[string][]file   // by recipe
	controls map[string][]string // by recipe, one for each vendor package
	errs     map[string]error    // by recipe: why it cannot be planned
}

func newSources(cache, tmp string) *sources {
	return &sources{cache: cache, tmp: tmp, slots: make(chan struct{}, 8),
		files: map[string][]file{}, controls: map[string][]string{}, errs: map[string]error{}}
}

func (s *sources) dir() string { return filepath.Join(s.cache, "sources") }

// cached is how much of a file the cache has: all, or a partial download.
func (s *sources) cached(sum string) (have int64, whole bool) {
	if fi, err := os.Stat(filepath.Join(s.dir(), sum)); err == nil {
		return fi.Size(), true
	}
	if fi, err := os.Stat(filepath.Join(s.dir(), sum+".part")); err == nil {
		return fi.Size(), false
	}
	return 0, false
}

func (s *sources) later(wg *sync.WaitGroup, f func()) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.slots <- struct{}{}
		defer func() { <-s.slots }()
		f()
	}()
}

// look begins to read about r's sources.
func (s *sources) look(r *catalog.Recipe) {
	deb := build.IsDeb(r)
	s.mu.Lock()
	for _, src := range r.Sources {
		s.files[r.Name] = append(s.files[r.Name], file{url: src.URL, sum: src.SHA256})
	}
	if deb {
		s.controls[r.Name] = make([]string, len(r.Sources))
	}
	s.mu.Unlock()
	set := func(i int, size, have int64) {
		s.files[r.Name][i].size, s.files[r.Name][i].have = max(size, 0), have
	}
	if r.Kind == catalog.TestingRebuild { // its .dsc, a few KB, lists the other files with their sizes
		s.later(&s.planned, func() {
			list, err := build.DscFiles(r, s.cache)
			s.mu.Lock()
			defer s.mu.Unlock()
			if err != nil {
				s.errs[r.Name] = err
				return
			}
			have, _ := s.cached(r.Sources[0].SHA256)
			set(0, have, have)
			for _, f := range list {
				have, _ := s.cached(f.SHA256)
				s.files[r.Name] = append(s.files[r.Name], file{url: f.URL, sum: f.SHA256, size: f.Size, signed: true, have: have})
			}
		})
		return
	}
	for i, src := range r.Sources {
		if deb {
			s.later(&s.planned, func() {
				control, size, err := build.Peek(src, s.cache, s.tmp)
				have, _ := s.cached(src.SHA256)
				s.mu.Lock()
				defer s.mu.Unlock()
				if err != nil {
					s.errs[r.Name] = err
				}
				s.controls[r.Name][i] = control
				set(i, size, have)
			})
			continue
		}
		s.later(&s.sized, func() {
			have, whole := s.cached(src.SHA256)
			size := have
			if !whole {
				size = fetch.Size(src.URL)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			set(i, size, have)
		})
	}
}

// offered is look for a repacked repository's package, from its signed index
// (ADR 0014).
func (s *sources) offered(name string, o offer) {
	have, _ := s.cached(o.SHA256)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[name] = []file{{url: o.URL, sum: o.SHA256, size: o.Size, signed: true, have: have}}
	s.controls[name] = []string{o.Control}
}

// err is why one of rs cannot be planned.
func (s *sources) err(rs ...*catalog.Recipe) error {
	s.planned.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rs {
		if err := s.errs[r.Name]; err != nil {
			return err
		}
	}
	return nil
}

// packages are name's vendor packages, in the recipe's order: control files, and
// the files that hold them.
func (s *sources) packages(name string) (controls []string, files []file) {
	s.planned.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	return append(controls, s.controls[name]...), append(files, s.files[name]...)
}

// sizes is each package's source size and what is left to download; exact is
// false when a server did not say.
func (s *sources) sizes(rs []*catalog.Recipe) (each map[string]int64, download int64, exact bool) {
	s.sized.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	each, exact = map[string]int64{}, true
	for _, r := range rs {
		for _, f := range s.files[r.Name] {
			each[r.Package()] += f.size
			download += max(f.size-f.have, 0)
			exact = exact && f.size > 0
		}
	}
	return each, download, exact
}

// of lists the files rs are built from, each once.
func (s *sources) of(rs []*catalog.Recipe) []file {
	s.mu.Lock()
	defer s.mu.Unlock()
	var files []file
	seen := map[string]bool{}
	for _, r := range rs {
		for _, f := range s.files[r.Name] {
			if !seen[f.sum] {
				seen[f.sum] = true
				files = append(files, f)
			}
		}
	}
	return files
}

// transfer is what is being downloaded: one line is drawn over all of it.
type transfer struct {
	mu    sync.Mutex
	total int64            // 0 when a size is not known
	got   map[string]int64 // url -> bytes so far
	on    map[string]bool  // urls not finished yet
}

func (t *transfer) begin(files []file) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.total, t.got, t.on = 0, map[string]int64{}, map[string]bool{}
	exact := true
	for _, f := range files {
		t.total += f.size
		t.got[f.url] = f.have
		exact = exact && f.size > 0
	}
	if !exact {
		t.total = 0
	}
}

// at is called by fetch as a file grows.
func (t *transfer) at(url string, got, _ int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.on != nil {
		t.got[url], t.on[url] = got, true
	}
}

func (t *transfer) end(url string, size int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.got[url] = size
	delete(t.on, url)
}

func (t *transfer) line(m *ui.Meter, now time.Time) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var got int64
	for _, n := range t.got {
		got += n
	}
	var names []string
	for url := range t.on {
		names = append(names, filepath.Base(url))
	}
	sort.Strings(names)
	return ui.Download(m, strings.Join(names, ", "), got, t.total, now)
}

// parallel is how many files are downloaded, and packages repacked, at once.
const parallel = 4

// download gets files into the cache and names each when done. It returns at the
// first failure; what the others got stays for the next run.
func (a *app) download(files []file, dir string) error {
	if len(files) == 0 {
		return nil
	}
	a.moving.begin(files)
	var m ui.Meter
	l := a.out.Live(ui.Green, "Fetching", func(*ui.Live) (string, string) { return a.moving.line(&m, time.Now()), "" })
	defer l.Stop()
	type result struct {
		f      file
		size   int64
		cached bool
		err    error
	}
	results := make(chan result, len(files))
	get := func(f file) result {
		before, _ := os.Stat(filepath.Join(dir, f.sum))
		size := int64(-1)
		if f.signed {
			size = f.size
		}
		path, err := fetch.GetSized(f.url, f.sum, size, dir)
		if err != nil {
			return result{err: err}
		}
		after, err := os.Stat(path)
		if err != nil {
			return result{err: err}
		}
		a.moving.end(f.url, after.Size())
		return result{f, after.Size(), before != nil && os.SameFile(before, after), nil}
	}
	var next atomic.Int32 // the next file to get; past the last, none is
	for range min(parallel, len(files)) {
		go func() {
			for i := int(next.Add(1)) - 1; i < len(files); i = int(next.Add(1)) - 1 {
				results <- get(files[i])
			}
		}()
	}
	for range files {
		r := <-results
		if r.err != nil {
			next.Store(int32(len(files)))
			return r.err
		}
		verb, color := "Fetched:", ui.Green
		if r.cached {
			verb, color = "Cached:", ui.Dim
		}
		a.out.Say(color, verb, fmt.Sprintf("%s [%s] sha256 ok", filepath.Base(r.f.url), ui.Bytes(r.size)))
	}
	return nil
}

// made is a recipe's finished package, with its parts when it has several
// (ADR 0018).
type made struct {
	from  string // what of the plan went into it
	deb   string
	parts []build.Part
	err   error
}

func (t *txn) from(r *catalog.Recipe) string {
	return t.versions[r.Package()] + "\n" + strings.Join(r.Replaced, ", ")
}

// maker returns the function that makes r's package. The plan is read here, not
// in the goroutine that runs it.
func (t *txn) maker(r *catalog.Recipe, cache string) func() made {
	m, version, release := made{from: t.from(r)}, t.versions[r.Package()], t.release
	o, repacked := t.vendor[r.Name]
	return func() made {
		switch {
		case repacked: // the file is in the cache by now; it is checked again
			var p string
			if p, m.err = fetch.GetSized(o.URL, o.SHA256, o.Size, filepath.Join(cache, "sources")); m.err == nil {
				m.deb, m.err = build.Repack(r, p, version, cache)
			}
		case build.IsDeb(r) && len(r.Sources) > 1:
			m.parts, m.deb, m.err = build.Parts(r, release, cache)
		default:
			m.deb, m.err = build.Recipe(r, release, cache)
		}
		return m
	}
}

// quick makes the packages that need no sandbox, in parallel. stop waits for
// those begun and begins no more.
func (t *txn) quick(rs []*catalog.Recipe, cache string) (ready map[string]chan made, stop func()) {
	ready = map[string]chan made{}
	slots := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	var stopped atomic.Bool
	for _, r := range rs {
		if build.Sourced(r) {
			continue
		}
		c, run := make(chan made, 1), t.maker(r, cache)
		ready[r.Name] = c
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			if !stopped.Load() {
				c <- run()
			}
		}()
	}
	return ready, func() { stopped.Store(true); wg.Wait() }
}
