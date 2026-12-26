package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/getdovy/dovy/internal/catalog"
)

const ghShow = `Package: gh
Version: 2.106.0
Architecture: amd64
Depends: libc6 (>= 2.17),
 git
Filename: pool/main/g/gh/gh_2.106.0_amd64.deb
Size: 15175598
SHA256: d76d387b8fe7619b9b7bfdf40883fa2b38f6e80cf773a3f4b1fcd5e8070ab346
Description: GitHub's CLI
 Size: is not a field here
Description-md5: 0123

Package: gh
Version: 2.105.0
`

// Its control file: what apt plans with, before the .deb is downloaded.
const ghControl = `Package: gh
Version: 2.106.0
Architecture: amd64
Depends: libc6 (>= 2.17),
 git
Description: GitHub's CLI
 Size: is not a field here
`

const ghURIs = `'https://cli.github.com/packages/pool/main/g/gh/gh_2.106.0_amd64.deb' gh_2.106.0_amd64.deb 15175598 SHA256:d76d387b8fe7619b9b7bfdf40883fa2b38f6e80cf773a3f4b1fcd5e8070ab346
`

func TestParseOffer(t *testing.T) {
	o, err := parseOffer(ghShow, ghURIs)
	if err != nil {
		t.Fatal(err)
	}
	want := offer{Version: "2.106.0", URL: "https://cli.github.com/packages/pool/main/g/gh/gh_2.106.0_amd64.deb",
		SHA256: "d76d387b8fe7619b9b7bfdf40883fa2b38f6e80cf773a3f4b1fcd5e8070ab346", Size: 15175598, Control: ghControl}
	if o != want {
		t.Errorf("got %+v", o)
	}
}

// 1Password's index has every hash; apt prints the strongest (SHA512), and
// the SHA256 comes from the index entry.
func TestParseOfferStrongerHashPrinted(t *testing.T) {
	show := `Package: 1password-cli
Version: 2.42.0-1
Size: 11395262
MD5sum: bf1b09ff1f3a589265f42999509e9580
SHA256: a43397d73bdeb45178093edc015ab5ea24027e04be9a7258ff80ceb9602f5318
SHA512: c4208bd1a707a3809cb7610f500546c94bf23c1e6b600aaea8be076a30834624167ec743a444159390cf8d771947d8d1598ac1f05b62eafd9703a5fa0cd0b5fd
`
	uris := "'https://downloads.1password.com/linux/debian/amd64/pool/main/1/1password-cli/1password-cli-2.42.0-1.amd64.deb' 1password-cli_2.42.0-1_amd64.deb 11395262 SHA512:c4208bd1a707a3809cb7610f500546c94bf23c1e6b600aaea8be076a30834624167ec743a444159390cf8d771947d8d1598ac1f05b62eafd9703a5fa0cd0b5fd\n"
	o, err := parseOffer(show, uris)
	if err != nil || o.SHA256 != "a43397d73bdeb45178093edc015ab5ea24027e04be9a7258ff80ceb9602f5318" || o.Size != 11395262 || o.Version != "2.42.0-1" {
		t.Errorf("got %+v, %v", o, err)
	}
}

// Only https, and a SHA256: what fetch.Get can check.
func TestParseOfferRefuses(t *testing.T) {
	if _, err := parseOffer(ghShow, strings.Replace(ghURIs, "'https://", "'http://", 1)); err == nil {
		t.Error("http: accepted")
	}
	if _, err := parseOffer(ghShow, ""); err == nil {
		t.Error("no URL: accepted")
	}
	if _, err := parseOffer(strings.Replace(ghShow, "SHA256:", "SHA1:", 1), ghURIs); err == nil {
		t.Error("no SHA256: accepted")
	}
	if _, err := parseOffer("", ghURIs); err == nil {
		t.Error("no version: accepted")
	}
}

func TestDovyVersion(t *testing.T) {
	tx := &txn{release: 13, versions: map[string]string{}, src: newSources(t.TempDir(), t.TempDir())}
	r, o := &catalog.Recipe{Name: "gh", Kind: catalog.VendorRepository, Repo: &catalog.Repository{Repack: true}}, offer{Version: "2.106.0", SHA256: "x", Size: 5}
	if v := tx.dovyVersion(r, o); v != "2.106.0-1~dovy13" {
		t.Errorf("got %s", v)
	}
	tx.accept(r, o)
	if f := tx.src.of([]*catalog.Recipe{r}); tx.versions["gh"] != "2.106.0-1~dovy13" || len(f) != 1 || !f[0].signed || f[0].size != 5 {
		t.Errorf("accepted: %v %+v", tx.versions, f)
	}
}

// A run reads every repository once, in the same order each time.
func TestRepositories(t *testing.T) {
	a, b, gh := &catalog.Repository{Name: "a"}, &catalog.Repository{Name: "b"}, &catalog.Repository{Name: "gh", Repack: true}
	rs := map[string]*catalog.Recipe{"docker": {Name: "docker", Repo: b}, "compose": {Name: "compose", Repo: b}, "chrome": {Name: "chrome", Repo: a}, "gh": {Name: "gh", Repo: gh}, "zram": {Name: "zram"}}
	qs, users := repositories(rs, []string{"zram", "docker", "gh", "chrome", "compose", "docker", "gone"})
	if len(qs) != 2 || qs[0] != a || qs[1] != b || strings.Join(users[b], " ") != "docker compose" {
		t.Errorf("got %v %v", qs, users[b])
	}
}

// A repacked recipe's version is a minimum: a newer vendor version installed
// is current, not an update to offer (it would be a downgrade).
func TestNewerRepacked(t *testing.T) {
	repack := &catalog.Recipe{Version: "2.105.0", Kind: catalog.VendorRepository, Repo: &catalog.Repository{Repack: true}}
	plain := &catalog.Recipe{Version: "2.105.0", Kind: catalog.UpstreamBinary}
	for _, c := range []struct {
		r         *catalog.Recipe
		installed string
		want      string
	}{
		{repack, "2.106.0-1~dovy13", ""},
		{repack, "2.105.0-1~dovy13", ""},
		{repack, "2.104.0-1~dovy13", "2.105.0"},
		{plain, "2.106.0-1~dovy13", "2.105.0"},
		{plain, "2.105.0-1~dovy13", ""},
	} {
		if got := newer(c.r, c.installed); got != c.want {
			t.Errorf("%s repack=%v: got %q, want %q", c.installed, c.r.Repo != nil, got, c.want)
		}
	}
}

func TestSearchRank(t *testing.T) {
	for _, c := range []struct {
		name, desc string
		want       int
	}{
		{"fonts", "", 0}, {"fonts-noto", "", 1}, {"nerd-fonts", "", 2},
		{"dovy-defaults", "System baseline: codecs, fonts, tools", 3}, {"btop", "monitor", -1},
	} {
		if got := searchRank(row{name: c.name, description: c.desc}, "fonts"); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

// A vendor that does not answer holds up its recipe and those that need it.
func TestLeaveOut(t *testing.T) {
	rs := []*catalog.Recipe{
		{Name: "suite", Members: []string{"old", "new"}},
		{Name: "chat"},
		{Name: "new"},
		{Name: "lib"},
		{Name: "shared"},
	}
	rs[2].Depends = []string{"lib", "shared"}
	by := map[string][]string{"new": {"suite"}, "lib": {"new"}, "shared": {"new", "chat"}}
	left := map[string]string{"new": "no route to host"}
	leaveOut(left, rs, by)
	if want := map[string]string{"new": "no route to host", "suite": "needs new: no route to host", "lib": ""}; !reflect.DeepEqual(left, want) {
		t.Errorf("got %v", left)
	}
	left = map[string]string{"lib": "404"}
	leaveOut(left, rs, by)
	if left["new"] != "needs lib: 404" || left["suite"] != "needs new: needs lib: 404" || len(left) != 3 {
		t.Errorf("got %v", left)
	}
	left = map[string]string{"old": "404"} // installed: what is there satisfies
	leaveOut(left, rs, by)
	if len(left) != 1 {
		t.Errorf("got %v", left)
	}
}
