// Command dovy installs software Debian stable lacks or ships older.
package main

import (
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/getdovy/dovy/internal/apt"
	"github.com/getdovy/dovy/internal/catalog"
	"github.com/getdovy/dovy/internal/ui"
)

// Set at build time: -ldflags "-X main.version=1.0.0".
var version = "0.0.0-dev"

const (
	exitOK        = 0
	exitFailed    = 1
	exitUsage     = 2
	exitRefused   = 3
	exitCancelled = 4
	exitRestart   = 5 // dovy upgraded itself: the new one carries on (never shown)
	exitReplan    = 6 // apt's packages changed since the plan: it is made again (never shown)
)

// Restarted marks the run started after dovy upgraded itself.
const (
	Self      = "/usr/bin/dovy"
	Restarted = "DOVY_RESTARTED"
)

const usage = `usage: dovy <command> [arguments]

Commands:
  install <recipe>...  plan, confirm, install; --reinstall installs again,
                       --restore-config also restores config files
  remove <recipe>...   plan, confirm, remove
  update               fetch and verify the catalog; changes nothing
  upgrade              one plan for everything
  list [filter]        installed recipes; --all the whole catalog, --updates,
                       --orphaned
  search <word>        search names and descriptions
  show <recipe>        details; --recipe prints the recipe, --diff the changes
  check                report problems; changes nothing
  clean                delete dovy's cache and, once confirmed, apt's

Options:
  --help     this help
  --version  dovy's version
`

type command struct {
	usage string
	valid func(args []string) string // "" or a usage error
}

var commands = map[string]command{
	"install": {"install [--reinstall [--restore-config]] <recipe>...", installArgs},
	"remove":  {"remove <recipe>...", recipes},
	"update":  {"update", none},
	"upgrade": {"upgrade", none},
	"list":    {"list [--all | --updates | --orphaned]", list},
	"search":  {"search <word>", search},
	"show":    {"show <recipe> [--recipe | --diff]", show},
	"check":   {"check", none},
	"clean":   {"clean", none},
}

func none(args []string) string {
	if len(args) > 0 {
		return "takes no arguments"
	}
	return ""
}

func recipes(args []string) string {
	if len(args) == 0 {
		return "needs at least one recipe"
	}
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			return "unknown option " + a
		}
	}
	return ""
}

// Recipes and reinstall options may come in any order.
func installArgs(args []string) string {
	var names []string
	opts := map[string]bool{}
	for _, a := range args {
		switch {
		case a == "--reinstall" || a == "--restore-config":
			opts[a] = true
		case strings.HasPrefix(a, "-"):
			return "unknown option " + a
		default:
			names = append(names, a)
		}
	}
	switch {
	case len(names) == 0:
		return "needs at least one recipe"
	case opts["--restore-config"] && !opts["--reinstall"]:
		return "--restore-config needs --reinstall"
	}
	return ""
}

func list(args []string) string {
	switch {
	case len(args) == 0:
		return ""
	case len(args) > 1:
		return "takes one filter at most"
	case args[0] == "--all" || args[0] == "--installed" || args[0] == "--updates" || args[0] == "--orphaned":
		return ""
	}
	return "unknown filter " + args[0]
}

func search(args []string) string {
	switch {
	case len(args) == 0:
		return "needs a word; whole catalog: dovy list --all"
	case len(args) > 1:
		return "takes one word"
	case strings.HasPrefix(args[0], "-"):
		return "takes no options"
	}
	return ""
}

func show(args []string) string {
	var name, opt []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			opt = append(opt, a)
		} else {
			name = append(name, a)
		}
	}
	switch {
	case len(name) != 1:
		return "needs one recipe"
	case len(opt) > 1:
		return "takes one option at most"
	case len(opt) == 1 && opt[0] != "--recipe" && opt[0] != "--diff":
		return "unknown option " + opt[0]
	}
	return ""
}

// Ctrl-C outside apt cancels; during apt, apt.Run answers; while holding, the
// current step finishes and stopping is set.
var (
	tempMu   sync.Mutex
	temps    []string
	holding  atomic.Bool
	stopping atomic.Bool
)

func track(dir string) {
	tempMu.Lock()
	temps = append(temps, dir)
	tempMu.Unlock()
}

// workdir is a run's temporary folder; its caller removes it, or Ctrl-C does.
func workdir() (string, error) {
	tmp, err := os.MkdirTemp("", "dovy-")
	if err == nil {
		track(tmp)
	}
	return tmp, err
}

func cancelOnInterrupt(out *ui.UI) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		for range sig {
			if apt.Running() || holding.Load() {
				stopping.Store(true)
				continue
			}
			tempMu.Lock()
			for _, d := range temps {
				os.RemoveAll(d)
			}
			out.Blank() // after the ^C
			out.Cancelled()
			os.Exit(exitCancelled)
		}
	}()
}

func main() {
	out, errs := ui.New(os.Stdout), ui.New(os.Stderr)
	cancelOnInterrupt(out)
	ui.Grace = 150 * time.Millisecond
	catalog.Running = version
	a, err := newApp(out, errs)
	if err != nil {
		errs.Fail(err.Error(), "unchanged", "set HOME or XDG_DATA_HOME", "")
		os.Exit(exitFailed)
	}
	code := run(os.Args[1:], a, os.Geteuid())
	if code == exitRestart { // every deferred cleanup has run
		err := syscall.Exec(Self, []string{"dovy", "upgrade"}, append(os.Environ(), Restarted+"=1"))
		errs.Fail("restart: "+err.Error(), "dovy is upgraded; nothing else changed", "dovy upgrade", "")
		code = exitFailed
	}
	os.Exit(code)
}

// planned runs a command that makes a plan, again when packages changed after it
// was confirmed. Calls nest: an unfinished operation runs first.
func (a *app) planned(command func() int) int {
	round := a.round
	a.agreed = ""
	defer func() { a.round, a.agreed = round, "" }()
	for a.round = 1; ; a.round++ {
		if code := command(); code != exitReplan {
			return code
		}
	}
}

func run(args []string, a *app, euid int) int {
	out, errs := a.out.Out, a.errs
	if len(args) == 0 {
		fmt.Fprint(errs.Out, usage)
		return exitUsage
	}
	switch args[0] {
	case "--help", "-h":
		fmt.Fprint(out, usage)
		return exitOK
	case "--version":
		fmt.Fprintln(out, "dovy "+version)
		return exitOK
	}
	c, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(errs.Out, "dovy: unknown command %s\n\n%s", args[0], usage)
		return exitUsage
	}
	rest := args[1:]
	if len(rest) == 1 && (rest[0] == "--help" || rest[0] == "-h") {
		fmt.Fprintln(out, "usage: dovy "+c.usage)
		return exitOK
	}
	if msg := c.valid(rest); msg != "" {
		fmt.Fprintf(errs.Out, "dovy %s: %s\nusage: dovy %s\n", args[0], msg, c.usage)
		return exitUsage
	}
	// dovy runs as the user and asks for sudo itself.
	if euid == 0 {
		errs.Fail("dovy runs as root", "unchanged",
			"run as a regular user; sudo is used when needed", "")
		return exitRefused
	}
	switch args[0] {
	case "install":
		return a.planned(func() int { return a.install(rest) })
	case "remove":
		return a.planned(func() int { return a.remove(rest) })
	case "update":
		return a.update()
	case "list":
		return a.list(rest)
	case "search":
		return a.search(rest[0])
	case "show":
		return a.show(rest)
	case "upgrade":
		return a.planned(a.upgrade)
	case "check":
		return a.check()
	case "clean":
		return a.clean()
	}
	panic("dovy: command " + args[0] + " has no handler") // every entry of commands has one
}
