package main

import (
	"testing"

	"github.com/getdovy/dovy/internal/catalog"
)

func TestLocalUnavailable(t *testing.T) {
	r := &catalog.Recipe{Name: "fonts-windows", Kind: catalog.LocalBuild, Local: &catalog.Local{Path: "~/Downloads/fonts-ms", Match: []string{"*.ttf", "*.otf"}}}
	if why := machine(r); why != "no *.ttf, *.otf files in ~/Downloads/fonts-ms" {
		t.Errorf("no files: %q", why)
	}
	r.Input = "20261120153000"
	if why := machine(r); why != "" {
		t.Errorf("with files: %q", why)
	}
	if s := source(r); s != "local files: *.ttf, *.otf in ~/Downloads/fonts-ms" {
		t.Errorf("source %q", s)
	}
}

func TestLocalGone(t *testing.T) {
	r := &catalog.Recipe{Name: "fonts-windows", Kind: catalog.LocalBuild, Version: "1", Local: &catalog.Local{Path: "~/Downloads/fonts-ms", Match: []string{"*.ttf"}}}
	// Folder gone: nothing to offer, so an installed 1+... is not "update 1".
	if !gone(r) || offered(r) != "" {
		t.Errorf("folder gone: gone=%v offered=%q", gone(r), offered(r))
	}
	// Folder back, changed since install: its new version is offered.
	r.Input = "20261121090000"
	if gone(r) || offered(r) != "1+20261121090000" {
		t.Errorf("folder back: gone=%v offered=%q", gone(r), offered(r))
	}
	// Other kinds always offer their version.
	if o := offered(&catalog.Recipe{Kind: catalog.Setup, Version: "1"}); o != "1" {
		t.Errorf("setup: %q", o)
	}
}
