package cli

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jmmshn/bees/internal/bsname"
	"github.com/jmmshn/bees/internal/checks"
	"github.com/jmmshn/bees/internal/config"
	"github.com/jmmshn/bees/internal/core"
	"github.com/jmmshn/bees/internal/harness/agy"
	"github.com/jmmshn/bees/internal/herdr"
	"github.com/jmmshn/bees/internal/port"
	"github.com/jmmshn/bees/internal/proc"
	"github.com/jmmshn/bees/internal/review/github"
)

// doctor checks what bs needs, one line each: ok, WARN (bs works, with a caveat) or
// FAIL (a bs command would refuse or misbehave), a FAIL or WARN saying what to do. Any
// FAIL exits 1. r.s.Broken, the error that stopped bs reading the config, is a FAIL of its
// own, and the checks that need no config still run on the defaults.
func (r *run) doctor(fs *flag.FlagSet, args []string) error {
	if err := parse(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("%w: %s doctor takes no arguments", errUsage, bsname.Cmd)
	}
	d := &doctor{r: r, path: core.Getenv(r.env.Vars, "PATH")}
	s := r.s
	switch {
	case s.Broken != nil && s.GlobalBroken:
		d.line("FAIL", "config", "%s; the checks below run on the defaults", strings.ReplaceAll(s.Broken.Error(), "\n", "\n     "))
	case s.Broken != nil:
		d.line("FAIL", "project", "%s; the checks below run on the global file alone", strings.ReplaceAll(s.Broken.Error(), "\n", "\n     "))
	case s.Missing:
		d.line("FAIL", "config dir", "%s is missing for herdr session %s: %s config init writes it", s.Dir, s.Session, bsname.Cmd)
	default:
		var files []string
		for _, f := range s.Files {
			state := ""
			if !f.Exists {
				state = " (missing: defaults)"
			}
			files = append(files, f.Scope+" "+f.Path+state)
		}
		d.line("ok", "config", "herdr session %s: %s", s.Session, strings.Join(files, ", "))
	}
	if s.Broken == nil {
		d.project()
	} else {
		d.line("skip", "project", "project, workspace and logbook dir: %s can't work out the project (above)", bsname.Cmd)
	}
	d.harness()
	d.herdr()
	d.bd()
	if s.Broken == nil {
		d.review()
		d.commands()
		d.unread()
	} else {
		d.line("skip", "review and commands", "gh and the GitHub remote, the config's argv, keys %s doesn't read yet: they need the project (above)", bsname.Cmd)
	}
	stray := 0
	for _, kv := range r.env.Vars {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "BS_") {
			stray++
		}
		switch {
		case !strings.HasPrefix(k, "BS_"):
		case s.Caller.Recorded():
			d.line("WARN", "env", "%s is set under %s, a recorded session, where %s ignores it: %s sets no BS_* in a session's env, so it leaked from the shell that started herdr", k, s.Caller.Name, bsname.Cmd, bsname.Cmd)
		case !slices.Contains(envKeys, k):
			d.line("WARN", "env", "%s is set; %s doesn't read it (an older bs did): it does nothing here", k, bsname.Cmd)
		default:
			d.line("WARN", "env", "%s is set and overrides the config here (from the keeper's shell), for every %s command run from this shell: unset it unless you meant it", k, bsname.Cmd)
		}
	}
	if stray == 0 {
		d.line("ok", "env", "no BS_* variables set")
	}
	if d.failed > 0 {
		return &core.Exit{Code: core.ExitFail, Msg: fmt.Sprintf("%d check(s) failed", d.failed)}
	}
	return nil
}

// doctor is one bs doctor run: the caller's PATH, and how many checks failed.
type doctor struct {
	r      *run
	path   string
	failed int
}

func (d *doctor) line(level, name, format string, a ...any) {
	if level == "FAIL" {
		d.failed++
	}
	fmt.Fprintf(d.r.out, "%-4s %s: %s\n", level, name, fmt.Sprintf(format, a...))
}

// minVersion is the oldest release of each tool bs works with, by program.
var minVersion = map[string]string{
	"claude": "2.1.296", // cross-session messaging, which the doorbell rides on
	"agy":    "1.4.6",   // the oldest agy release bs works with
	"bd":     "1.1.0",   // bd query
}

// version runs program --version, found on the caller's PATH, and returns the first x.y.z
// it prints and where the program is, refusing one older than minVersion.
func (d *doctor) version(program string) (at, v string, err error) {
	at, raw, v, err := d.rawVersion(program)
	_ = raw
	return at, v, err
}

func (d *doctor) rawVersion(program string) (at, raw, v string, err error) {
	at, ok := checks.LookPath(d.path, program)
	if !ok && strings.Contains(program, "/") {
		return "", "", "", fmt.Errorf("%s is missing or not executable", program)
	} else if !ok {
		return "", "", "", fmt.Errorf("%s is not on PATH: install it (docs/SETUP-AGENT.md, step 3)", program)
	}
	ctx, cancel := context.WithTimeout(d.r.ctx, 5*time.Second)
	defer cancel()
	out, err := d.r.ports.Run.Run(ctx, "", at, "--version")
	if err != nil {
		return at, "", "", fmt.Errorf("%s --version: %w", at, err)
	}
	raw = strings.TrimSpace(string(out))
	if v = semver.FindString(raw); v == "" {
		return at, raw, "", fmt.Errorf("%s --version printed no version: %s", at, raw)
	}
	if min, ok := minVersion[filepath.Base(program)]; ok && older(v, min) {
		return at, raw, v, fmt.Errorf("%s %s is older than %s, the oldest bees works with: upgrade it (docs/SETUP-AGENT.md, step 3)", at, v, min)
	}
	return at, raw, v, nil
}

// semver is the first x.y.z in a --version line.
var semver = regexp.MustCompile(`\d+\.\d+\.\d+`)

// older reports whether version a (x.y.z) is before b. Both come from semver, so each
// part is digits and Atoi can't fail.
func older(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := range 3 {
		x, _ := strconv.Atoi(as[i])
		y, _ := strconv.Atoi(bs[i])
		if x != y {
			return x < y
		}
	}
	return false
}

// project checks the project, its repo and workspace kind, and its logbook dir.
func (d *doctor) project() {
	s := d.r.s
	switch {
	case s.Project == "":
		d.line("WARN", "project", "none: run in its repo (or with BS_PROJECT=<project> outside any repo); project checks skipped")
		return
	case s.Repo == "":
		d.line("WARN", "repo", "project %s (%s) has no repo: run in it, or set paths.repo in its project file", s.Project, s.ProjectFrom)
	case s.RepoMissing:
		d.line("FAIL", "repo", "%s (%s) doesn't exist: set paths.repo to the project's checkout", s.Repo, s.RepoFrom)
	default:
		kind, why, _ := s.Kind(s.GitTop)
		d.line("ok", "project", "%s (%s), repo %s, workspace %s (%s)", s.Project, s.ProjectFrom, s.Repo, kind, why)
	}
	// A kind spawn won't make yet is a spawn refused, said here first.
	switch kind, why, _ := s.Kind(s.GitTop); {
	case kind == config.CommandKind && s.Workspace.Command.Incomplete() != nil:
		d.line("FAIL", "workspace", "command (%s): %v: every spawn refuses it", why, s.Workspace.Command.Incomplete())
	case unmade(kind) == "" || s.Repo == "" || s.RepoMissing:
	case kind == config.NoWorkspace && s.GitTop:
		d.line("FAIL", "workspace", "workspace.kind = none over a git checkout (%s): %s, and workers would share %s with no branch of their own (bees-12.28); drop the override for git_worktree", why, unmade(kind), s.Repo)
	default:
		d.line("FAIL", "workspace", "none (%s): %s; make the project a git checkout, or wait for none", why, unmade(kind))
	}
	dir := filepath.Dir(s.Logbook)
	switch err := s.checkLogbook(d.r.env); {
	case err != nil:
		d.line("FAIL", "logbook dir", "%v; set paths.logbook_dir in %s", err, filepath.Join(s.Dir, "config.toml"))
	case syscall.Access(dir, wOK) == nil:
		d.line("ok", "logbook dir", "%s is writable", dir)
	default:
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			d.line("ok", "logbook dir", "%s: made at the first write", dir)
		} else {
			d.line("FAIL", "logbook dir", "%s isn't writable", dir)
		}
	}
}

// harness checks the configured harness's program and version, and the modes of its ring
// sockets (ADR-0009 T3) when it can tell them. A found agy points at ADR-0011's watch list:
// its ring types into an idle pane until agy can be pushed one (bees-13.97).
func (d *doctor) harness() {
	s := d.r.s
	name := "harness " + s.Harness
	at, raw, v, err := d.rawVersion(s.program(s.Harness))
	if err != nil {
		d.line("FAIL", name, "%v", err)
	} else {
		d.line("ok", name, "%s %s", at, v)
	}
	if s.Harness == agy.Name && at != "" {
		out, ok := d.agySignIn(at)
		d.agyModels(at, out, ok)
	} else if s.model(agy.Name, false)+s.model(agy.Name, true) != "" {
		if at, found := checks.LookPath(d.path, s.program(agy.Name)); found {
			out, err := d.agyModelList(at)
			d.agyModels(at, out, err == nil)
		}
	}
	if s.Harness == agy.Name && err == nil {
		d.line("ok", "agy ring", "agy %s can't be pushed a doorbell, so bs types it into an idle agy's empty input box (herdr agent prompt); re-probe a new agy against the watch list in docs/adr/0011-ring-by-push-where-the-harness-allows.md", v)
	}
	d.agyVersion(at, raw, err == nil)
	d.agyMode(s.Harness != agy.Name)
	d.agyOrder(s.Harness != agy.Name)
	h := d.r.ports.Harness
	if h == nil && d.r.ports.NewHarness != nil {
		h = d.r.ports.NewHarness(s.Harness, s.opts(s.Harness, false))
	}
	m, ok := h.(interface {
		Modes(home string) (string, error)
	})
	if !ok {
		return
	}
	if what, err := m.Modes(core.Getenv(d.r.env.Vars, "HOME")); err != nil {
		d.line("FAIL", "ring sockets", "%v: another user could ring a session; chmod it (0700 a dir, 0600 a file)", err)
	} else {
		d.line("ok", "ring sockets", "%s", what)
	}
}

// agyReprobe names what to re-probe when agy's version drifts from agy.Probed.
const agyReprobe = "re-probe agy's prompt as drawn (the > box between the last two rules, the '? for shortcuts' idle footer, the grey placeholder, the 'Requesting permission for:' menu), the hook payloads (PreToolUse, Stop), hook answers and non-zero exit, the --mode log line, Tools, Remote SSH_*, ANTIGRAVITY_CONVERSATION_ID, trustedWorkspaces, the launch flags and .agents/ files (.claude/skills/live-test/agy-probe.sh), and the watch list in docs/adr/0011-ring-by-push-where-the-harness-allows.md"

// agyVersion checks the installed agy's --version output against agy.Probed: agy
// auto-updates, and a release can silently change the contracts bs depends on
// (bees-13.13.15). Real agy --version prints one bare x.y.z line, so anything else (a
// pre-release suffix or extra lines) is treated as a mismatch too. Absent agy prints no
// line, as other agy lines.
func (d *doctor) agyVersion(at, raw string, ok bool) {
	if d.r.s.Harness != agy.Name {
		prog := d.r.s.program(agy.Name)
		if _, found := checks.LookPath(d.path, prog); !found {
			return
		}
		var err error
		if at, raw, _, err = d.rawVersion(prog); err != nil {
			d.line("WARN", "agy version", "%v (probed on %s)", err, agy.Probed)
			return
		}
	} else if !ok {
		return
	}
	if raw == agy.Probed {
		d.line("ok", "agy version", "%s %s matches %s, the version %s's agy contracts were probed on", at, raw, agy.Probed, bsname.Cmd)
		return
	}
	d.line("WARN", "agy version", "%s is %s, not %s (the version %s's agy contracts were probed on): %s", at, strings.ReplaceAll(raw, "\n", " / "), agy.Probed, bsname.Cmd, agyReprobe)
}

// agySignIn checks agy at is signed in as a worker's runs, without agy.Remote, which its
// launch unsets: agy reads them as a remote session and says "not signed in" there, and a
// herdr server started over ssh hands them to every pane (bees-13.13.13). agy models asks
// agy's server, so a check that can't tell warns too. It runs in the temp dir: agy logs
// its cwd as a workspace dir, and an agy session's cwd can be its start dir (bees-13.13.18).
// It returns what agy models printed, and whether it answered.
func (d *doctor) agySignIn(at string) ([]byte, bool) {
	out, err := d.agyModelList(at)
	switch {
	case err != nil && strings.Contains(strings.ToLower(err.Error()), "sign in"):
		d.line("WARN", "agy sign-in", "%s isn't signed in as workers run it (without %s), so an agy worker can't start: run agy once to sign in", at, strings.Join(agy.Remote, ", "))
	case err != nil:
		d.line("WARN", "agy sign-in", "can't tell whether workers' agy is signed in: %v", err)
	default:
		d.line("ok", "agy sign-in", "%s models answers without %s", at, strings.Join(agy.Remote, ", "))
	}
	return out, err == nil
}

// agyModelList runs agy at's models as a worker's agy runs, without agy.Remote, from the
// temp dir.
func (d *doctor) agyModelList(at string) ([]byte, error) {
	argv := []string{"env"}
	for _, v := range agy.Remote {
		argv = append(argv, "-u", v)
	}
	ctx, cancel := context.WithTimeout(d.r.ctx, 20*time.Second)
	defer cancel()
	return d.r.ports.Run.Run(ctx, os.TempDir(), append(argv, at, "models")...)
}

// agyModels checks each configured agy model ([worker.agy] and [queen.agy] model) is a name
// agy models lists: agy takes an unknown --model, says so only on screen, and runs its
// default instead (bees-13.13.22). Its lines are "<name>\t<label>"; either one counts. It
// says nothing when no agy model is set, and can't tell when agy models didn't answer.
func (d *doctor) agyModels(at string, out []byte, answered bool) {
	var names []string
	known := map[string]bool{}
	for _, l := range strings.Split(string(out), "\n") {
		name, label, _ := strings.Cut(strings.TrimSpace(l), "\t")
		if name == "" || strings.Contains(name, " ") {
			continue // "Fetching available models..."
		}
		names = append(names, name)
		known[name], known[strings.TrimSpace(label)] = true, true
	}
	for _, role := range []string{"worker", "queen"} {
		m := d.r.s.model(agy.Name, role == "queen")
		switch {
		case m == "":
		case !answered || len(names) == 0:
			d.line("WARN", "agy model", "can't check [%s.agy] model = %q: %s models listed none", role, m, at)
		case !known[m]:
			d.line("WARN", "agy model", "[%s.agy] model = %q isn't a model %s models lists, so agy runs its default instead: set one of %s", role, m, at, strings.Join(names, ", "))
		default:
			d.line("ok", "agy model", "[%s.agy] model = %q is one %s models lists", role, m, at)
		}
	}
}

// agyMode checks the newest agy start bs launched took the mode bs asked for: agy says it
// didn't only in its log, and runs on in default mode, asking about every edit and command
// (bees-13.13.14). Under another harness a spawn's --harness agy still starts agy, so it
// says only what a bs-started agy's log shows (quiet).
func (d *doctor) agyMode(quiet bool) {
	switch t, ok, err := d.r.s.agyLogs().Took(""); {
	case quiet && (err != nil || !ok):
	case err != nil:
		d.line("WARN", "agy mode", "can't tell whether agy took --mode %s: %v", agy.Mode, err)
	case !ok:
		d.line("ok", "agy mode", "no agy log of a %s session yet; workers start with --mode %s", bsname.Cmd, agy.Mode)
	case t.Fallback != "":
		d.line("WARN", "agy mode", "the newest agy %s started didn't take --mode %s, so it asks about every edit and command; its log %s says: %s", bsname.Cmd, cmp.Or(t.Asked, "?"), t.Log, t.Fallback)
	case t.Asked != agy.Mode:
		d.line("WARN", "agy mode", "the newest agy %s started asked for --mode %q, not %s (its log %s): started by an older %s?", bsname.Cmd, t.Asked, agy.Mode, t.Log, bsname.Cmd)
	default:
		d.line("ok", "agy mode", "the newest agy %s started took --mode %s (its log %s)", bsname.Cmd, agy.Mode, t.Log)
	}
}

// agyOrder checks agy would list the queen's repo and a worker's worktree ahead of their
// per-start dirs, as Prepare refuses to start one otherwise: agy runs every command in the
// first (bees-13.13.28). Under another harness only a spawn's --harness agy would hit it,
// so it says only a refusal, as a WARN.
func (d *doctor) agyOrder(quiet bool) {
	s := d.r.s
	if s.Project == "" || s.Repo == "" {
		return
	}
	start := cmp.Or(d.r.ports.StartDir, d.r.ports.CacheDir)
	ws := map[string]string{core.Queen(s.Project): s.Repo}
	if s.Worktrees != "" {
		w := s.Project + "-1"
		ws[w] = filepath.Join(s.Worktrees, w)
	}
	var after []string
	for _, name := range slices.Sorted(maps.Keys(ws)) {
		if !agy.Before(ws[name], start, name) {
			after = append(after, ws[name])
		}
	}
	level, what := "FAIL", "every agy start"
	if quiet {
		level, what = "WARN", "a spawn with --harness agy"
	}
	switch {
	case len(after) > 0:
		d.line(level, "agy workspace order", "%s would be refused: %s %s after the start dirs in %s, and agy runs every command in the first of its workspace dirs, sorted by path; %s", what, strings.Join(after, " and "), sorts(len(after)), start, agy.OrderFix)
	case !quiet:
		d.line("ok", "agy workspace order", "%s %s before the start dirs in %s, so agy runs commands in the workspace", strings.Join(slices.Sorted(maps.Values(ws)), " and "), sorts(len(ws)), start)
	}
}

// sorts is "sorts" for one path, else "sort".
func sorts(n int) string {
	if n == 1 {
		return "sorts"
	}
	return "sort"
}

// agyLogs is an agy adapter that finds agy's logs beside agy.settings, by default under
// this config's HOME.
func (s *settings) agyLogs() agy.Adapter {
	return agy.Adapter{Settings: cmp.Or(s.Expand(s.Agy.Settings), s.Expand("~/.gemini/antigravity-cli/settings.json"))}
}

// herdr checks the session's herdr server: running, its endpoint and private protocol
// compatible with the client, not older than the client nor running a stale binary (bs's
// herdr probes ran on the client's version, bees-12.44), and its socket closed to
// everyone else (T3).
func (d *doctor) herdr() {
	s := d.r.s
	name := "herdr session " + s.Session
	if at, ok := checks.LookPath(d.path, "herdr"); !ok {
		d.line("FAIL", "herdr", "herdr is not on PATH: install it (docs/SETUP-AGENT.md, step 3)")
		return
	} else {
		d.line("ok", "herdr", "%s", at)
	}
	ctx, cancel := context.WithTimeout(d.r.ctx, 5*time.Second)
	defer cancel()
	c := herdr.Client{Run: d.r.ports.Run, Session: s.Session}
	st, err := c.Status(ctx)
	if err != nil {
		d.line("FAIL", name, "%v", err)
		return
	}
	restart := strings.Join(c.Argv("server", "stop"), " ") + ", then start it again"
	switch {
	case st["server.status"] != "running":
		self, _ := os.Executable()
		d.line("FAIL", name, "server %s (socket %s): start it with this build first on its PATH, PATH=%s:$PATH %s, then run %s in one of its panes",
			cmp.Or(st["server.status"], "status unknown"), st["server.socket"], filepath.Dir(self), strings.Join(c.Argv(), " "), bsname.Cmd)
		return
	case st["server.endpoint_compatible"] == "no":
		d.line("FAIL", name, "client %s can't reach server %s's endpoint: restart the server (%s)", st["client.version"], st["server.version"], restart)
	case st["server.private_protocol_compatible"] == "no":
		d.line("FAIL", name, "client %s doesn't speak server %s's private protocol: restart the server (%s)", st["client.version"], st["server.version"], restart)
	case semver.MatchString(st["server.version"]) && semver.MatchString(st["client.version"]) && older(st["server.version"], st["client.version"]):
		d.line("WARN", name, "server %s is older than client %s, still running the binary it started from: restart it (%s) when no session you need runs; bees' herdr probes ran on the client's version", st["server.version"], st["client.version"], restart)
	case st["update.restart_needed"] == "yes":
		d.line("WARN", name, "herdr says its server needs a restart (update.restart_needed): %s, when no session you need runs", restart)
	case st["update.server_binary_stale"] == "yes":
		d.line("WARN", name, "herdr says its server runs a stale binary (update.server_binary_stale): %s, when no session you need runs", restart)
	default:
		d.line("ok", name, "server %s running, client %s", st["server.version"], st["client.version"])
	}
	switch sock := st["server.socket"]; sock {
	case "":
		d.line("FAIL", "herdr socket", "herdr status named no socket")
	default:
		if err := proc.Private(sock); err != nil {
			d.line("FAIL", "herdr socket", "%v: a socket open to others lets them drive this herdr; chmod 600 it, or restart the server", err)
		} else {
			d.line("ok", "herdr socket", "%s is the user's alone", sock)
		}
	}
}

// bd checks bd's version and that it finds a store from the project's repo (else here):
// bs bead and the bead checks of note and beads goals read it.
func (d *doctor) bd() {
	at, v, err := d.version("bd")
	if err != nil {
		d.line("FAIL", "bd", "%v", err)
		return
	}
	dir := cmp.Or(d.r.s.Repo, d.r.env.Dir)
	ctx, cancel := context.WithTimeout(d.r.ctx, 5*time.Second)
	defer cancel()
	out, err := d.r.ports.Run.Run(ctx, dir, at, "where")
	var ee *port.ExitError
	switch {
	case errors.As(err, &ee):
		d.line("FAIL", "bd", "%s %s, but bd where finds no store from %s: %v; set BEADS_DIR (docs/SETUP-AGENT.md, step 3)", at, v, dir, err)
		return
	case err != nil:
		d.line("FAIL", "bd", "%s %s, but bd where couldn't run from %s: %v", at, v, dir, err)
		return
	}
	store, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	d.line("ok", "bd", "%s %s, store %s", at, v, store)
}

// review checks what a pr, push or review goal needs of the review host: on GitHub, gh
// logged in and a GitHub remote in the repo (bs spawn refuses those goals without one,
// bees-12.42).
func (d *doctor) review() {
	s := d.r.s
	if f := s.hostPrompt(); f != "" {
		switch b, err := os.ReadFile(f); {
		case err != nil:
			d.line("FAIL", "review", "review.fragment: %v: %s spawn refuses pr, push and review goals until it can be read", err, bsname.Cmd)
		case strings.TrimSpace(string(b)) == "":
			d.line("FAIL", "review", "review.fragment %s is blank: %s spawn refuses pr, push and review goals", f, bsname.Cmd)
		default:
			d.line("ok", "review", "the review host's section from %s", f)
		}
	}
	if s.Review.Host == config.CommandHost {
		d.commandHost()
		return
	}
	if s.Review.Host != github.Name {
		return
	}
	at, v, err := d.version("gh")
	switch {
	case err != nil:
		d.line("WARN", "gh", "%v: pr, push and review goals need it; branch, verdict, note and beads don't", err)
	default:
		ctx, cancel := context.WithTimeout(d.r.ctx, 10*time.Second)
		defer cancel()
		var ee *port.ExitError
		if _, err := d.r.ports.Run.Run(ctx, "", at, "auth", "status"); errors.As(err, &ee) {
			d.line("WARN", "gh", "%s %s, but not logged in (%v): run gh auth login", at, v, err)
		} else if err != nil { // couldn't look: never "not logged in" (Rule G)
			d.line("WARN", "gh", "%s %s, but gh auth status couldn't run: %v", at, v, err)
		} else {
			d.line("ok", "gh", "%s %s, logged in", at, v)
		}
	}
	if s.Repo == "" || !s.GitTop {
		return
	}
	rev := d.r.ports.Review
	if rev == nil {
		rev = github.Host{Run: d.r.ports.Run}
	}
	ctx, cancel := context.WithTimeout(d.r.ctx, 10*time.Second)
	defer cancel()
	switch repo, ok, err := rev.Repo(ctx, s.Repo); {
	case err != nil:
		d.line("FAIL", "remote", "can't read %s's git remotes: %v", s.Repo, err)
	case !ok:
		d.line("WARN", "remote", "%s has no GitHub remote: %s spawn refuses --goal pr, push= and review= here (branch, verdict, note and beads work); add one with git remote add origin <url>", s.Repo, bsname.Cmd)
	default:
		d.line("ok", "remote", "%s for pr goals", repo)
	}
}

// commandHost checks a [review.command] host: its prompt section, which only
// review.fragment gives it, and its repo command's answer for the project.
func (d *doctor) commandHost() {
	s := d.r.s
	if s.hostPrompt() == "" {
		d.line("FAIL", "review", `review.host = "command" has no built-in prompt section: set review.fragment to a file saying how a worker uploads a change and the queen lands it`)
	}
	if s.Repo == "" {
		return
	}
	rev := d.r.ports.Review
	if rev == nil {
		var err error
		if rev, err = s.review(d.r.ports.Run, func(k string) string { return core.Getenv(d.r.env.Vars, k) }); err != nil {
			d.line("FAIL", "review", "%v", err)
			return
		}
	}
	ctx, cancel := context.WithTimeout(d.r.ctx, 70*time.Second)
	defer cancel()
	switch repo, ok, err := rev.Repo(ctx, s.Repo); {
	case err != nil:
		d.line("FAIL", "review", "can't ask the review host which repo %s is: %v", s.Repo, err)
	case !ok:
		d.line("WARN", "review", "[review.command] repo says %s belongs to no repo on the review host: %s spawn refuses --goal pr, push= and review= here", s.Repo, bsname.Cmd)
	default:
		d.line("ok", "review", "%s for pr goals, through [review.command]", repo)
	}
}

// unread warns of each key a file sets that bs doesn't act on yet: a guards.deny set
// and ignored would be a guard the keeper thinks is on.
func (d *doctor) unread() {
	unread := map[string][]string{}
	for _, f := range d.r.s.Fields() {
		// [workspace.command] is not ignored: spawn refuses it (the workspace line).
		if f.Unread != "" && !f.Unset && f.Source.Kind != "default" && !strings.HasPrefix(f.Key, "workspace.command") {
			unread[f.Unread] = append(unread[f.Unread], f.Key)
		}
	}
	for _, why := range slices.Sorted(maps.Keys(unread)) {
		d.line("WARN", "config", "%s set, but %s: %s ignores it", strings.Join(unread[why], ", "), why, bsname.Cmd)
	}
}

// commands checks that every argv the config names, of a key bs reads, starts a
// program: on this shell's PATH (in a pane, the session's), the PATH bs done, end and
// prune hand a cmd: check, which runs with only PATH, HOME and LANG; a relative path from
// the repo top, as a check runs in a worker's worktree. An unread key's argv runs
// nowhere yet, so its missing program is a WARN: it blocks nothing until bs reads it.
func (d *doctor) commands() {
	unread := map[string]bool{}
	for _, f := range d.r.s.Fields() {
		unread[f.Key] = f.Unread != ""
	}
	where := "this shell's PATH (a check runs on the PATH of the " + bsname.Cmd + " that runs it: run doctor in a pane of the session to check that one)"
	if d.r.s.Caller.Recorded() {
		where = "this pane's PATH, the one a check runs with"
	}
	argvs, missing := d.r.s.argvs(), 0
	for _, a := range argvs {
		program := a[1]
		if strings.Contains(program, "/") && !filepath.IsAbs(program) && d.r.s.Repo != "" {
			program = filepath.Join(d.r.s.Repo, program)
		}
		switch _, ok := checks.LookPath(d.path, program); {
		case ok:
		case unread[a[0]]:
			d.line("WARN", a[0], "%s is not on %s; %s doesn't read %s yet, so nothing runs it until it does", a[1], where, bsname.Cmd, a[0])
			missing++
		default:
			d.line("FAIL", a[0], "%s is not on %s", a[1], where)
			missing++
		}
	}
	if len(argvs) > 0 && missing == 0 {
		d.line("ok", "commands", "%d argv in the config, each argv[0] on %s", len(argvs), strings.SplitN(where, " (", 2)[0])
	}
}

// wOK is access(2)'s W_OK: the dir is writable.
const wOK = 2

// argvs is every command the config names, as {key, argv[0]}, in key order.
func (s *settings) argvs() [][2]string {
	var out [][2]string
	add := func(key string, argv []string) {
		if len(argv) > 0 && argv[0] != "" {
			out = append(out, [2]string{key, argv[0]})
		}
	}
	if c := s.Workspace.Command; c != nil {
		add("workspace.command.create", c.Create)
		add("workspace.command.remove", c.Remove)
		add("workspace.command.clean", c.Clean)
		add("workspace.command.branch", c.Branch)
		add("workspace.command.pushed", c.Pushed)
		add("workspace.command.has", c.Has)
		add("workspace.command.descends", c.Descends)
	}
	for _, name := range slices.Sorted(maps.Keys(s.Checks)) {
		add("checks."+name+".run", s.Checks[name].Run)
	}
	if c := s.Review.Command; c != nil && s.Review.Host == config.CommandHost {
		for _, a := range []struct {
			key  string
			argv []string
		}{{"repo", c.Repo}, {"changes", c.Changes}, {"view", c.View}, {"ci", c.CI}, {"post_review", c.PostReview}, {"fetch", c.Fetch}} {
			add("review.command."+a.key, a.argv)
		}
	}
	return out
}
