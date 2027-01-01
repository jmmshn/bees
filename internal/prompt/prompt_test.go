package prompt_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jmmshn/bees/internal/goal"
	"github.com/jmmshn/bees/internal/prompt"
)

// git wording, as a whole word: what a non-git worker must never read (bees-12.29).
var gitWords = regexp.MustCompile(`(?i)\b(git|branch(es)?|commits?|worktrees?|merged?|push(ed)?|PRs?|pull request)\b`)

// The role prompts and the shared parts name no VCS: a worker in a none or command
// workspace with a goal that isn't git's reads no git wording (bees-12.29).
// The queen's side, every goal type under none, is bees-13.19.
func TestANonGitWorkerReadsNoGitWording(t *testing.T) {
	got := prompt.Text(prompt.Worker, "web2", "claude", "none", []string{"verdict", "note", "beads"}, nil)
	if m := gitWords.FindAllString(got, -1); m != nil {
		t.Errorf("worker prompt under none with --goal verdict, note, beads says %q:\n%s", m, got)
	}
}

// Each role reads the shared lead and its own part of each fragment, never the other's.
func TestFragmentsSplitPerRole(t *testing.T) {
	w := prompt.Text(prompt.Worker, "web2", "claude", "git_worktree", []string{"branch"}, nil)
	q := prompt.Text(prompt.Queen, "web2", "claude", "git_worktree", goal.BuiltinTypes(), nil)
	for _, c := range []struct {
		text string
		has  []string
		not  []string
	}{
		{w, []string{"bs send queen-web2", "## Workspace", "its own git worktree", "Commit everything you hand off", "## Goal\n", "`--goal branch`", "Your goal is your branch"},
			[]string{"## Goals", "bs prune` removes", "merge it into its base"}},
		{q, []string{"queen-web2", "When the keeper says \"merge it\"", "3. `bs prune`", "bs spawn --goal", "## Workspace", "its own git worktree", "bs prune` removes", "## Goals", "merge it into its base", "`--goal pr`:", "`--goal verdict`:"},
			[]string{"Commit everything you hand off", "Your goal is your branch"}},
	} {
		for _, h := range c.has {
			if !strings.Contains(c.text, h) {
				t.Errorf("lacks %q:\n%s", h, c.text)
			}
		}
		for _, n := range c.not {
			if strings.Contains(c.text, n) {
				t.Errorf("has the other role's %q:\n%s", n, c.text)
			}
		}
		if strings.Contains(c.text, "{{") || strings.Contains(c.text, "<!--") {
			t.Errorf("unfilled placeholder or a role marker left:\n%s", c.text)
		}
	}
}

// Harness-only prose reaches only that harness's sessions, under Known pitfalls before the
// shared lines; a harness with no fragment (omp) reads only the shared ones (bees-13.20).
func TestPitfallsArePerHarness(t *testing.T) {
	const claude, agy, shared = "auto-mode permission denial", "agy's permission prompt", "Calling herdr directly"
	for _, r := range []prompt.Role{prompt.Worker, prompt.Queen} {
		for h, c := range map[string]struct{ has, not []string }{
			"claude": {[]string{claude}, []string{agy}},
			"agy":    {[]string{agy, "denied by `bs guard`"}, []string{claude, "Claude"}},
			"omp":    {nil, []string{claude, agy, "Claude"}},
		} {
			got := prompt.Text(r, "web2", h, "git_worktree", []string{"pr"}, nil)
			for _, s := range c.has {
				if i := strings.Index(got, s); i < 0 || i > strings.Index(got, shared) || i < strings.Index(got, "## Known pitfalls") {
					t.Errorf("%s on %s: %q missing or outside Known pitfalls before the shared lines:\n%s", r, h, s, got)
				}
			}
			for _, s := range c.not {
				if strings.Contains(got, s) {
					t.Errorf("%s on %s has %q:\n%s", r, h, s, got)
				}
			}
			if !strings.Contains(got, shared) {
				t.Errorf("%s on %s lacks the shared pitfalls", r, h)
			}
		}
	}
}

// A goal type with no fragment yet still names how to hand it off; each type appears once.
func TestAGoalWithNoFragmentStillSaysBsDone(t *testing.T) {
	got := prompt.Text(prompt.Worker, "web2", "claude", "git_worktree", []string{"cl", "branch", "branch"}, nil)
	if !strings.Contains(got, "`--goal cl`: `bs done` checks it") || strings.Count(got, "`--goal branch`:") != 1 {
		t.Fatalf("prompt:\n%s", got)
	}
}

// A verdict or note worker is told where its report goes, never a file (bees-13.7: five
// reports left in scratch/ were lost). A beads worker writes no report: its beads are it.
func TestNonPRGoalsSayWhereTheReportGoes(t *testing.T) {
	for g, want := range map[string]string{
		"verdict": "bs done --answer yes|no --report",
		"note":    "bd update <bead> --append-notes",
		"beads":   "bs bead new --parent <bead>",
	} {
		got := prompt.Text(prompt.Worker, "web2", "claude", "none", []string{g}, nil)
		if !strings.Contains(got, want) || (g != "beads" && !strings.Contains(got, "never leave") && !strings.Contains(got, "Never leave")) {
			t.Errorf("--goal %s worker prompt lacks %q or the scratch warning:\n%s", g, want, got)
		}
	}
}

// The goal fragments name no review host's commands; the host fragment does, by role.
func TestGoalFragmentsLeaveCommandsToTheHost(t *testing.T) {
	w := prompt.Text(prompt.Worker, "web2", "claude", "git_worktree", []string{"pr", "push", "review"}, nil)
	for _, host := range []string{"gh pr", "github"} {
		if strings.Contains(strings.ToLower(w), host) {
			t.Errorf("a goal fragment names %q:\n%s", host, w)
		}
	}
	hw, hq := prompt.Host(prompt.Worker, "github", ""), prompt.Host(prompt.Queen, "github", "")
	if !strings.Contains(hw, "gh pr create") || strings.Contains(hw, "gh pr merge") || !strings.Contains(hq, "gh pr merge") {
		t.Errorf("github's host fragment by role:\nworker %s\nqueen %s", hw, hq)
	}
	if prompt.Host(prompt.Worker, "fakecl", "") != "" {
		t.Error("a host with no fragment got one")
	}
	// The keeper's fragment (review.fragment) replaces the built-in one, split by role.
	own := "Review host: a CL host.\n<!-- worker -->\n- `{{bs}} done` after `mytool upload`.\n<!-- queen -->\n- `mytool submit`.\n"
	ow, oq := prompt.Host(prompt.Worker, "github", own), prompt.Host(prompt.Queen, "fakecl", own)
	if !strings.Contains(ow, "a CL host") || !strings.Contains(ow, "`bs done` after") || strings.Contains(ow, "gh pr") || strings.Contains(ow, "submit") ||
		!strings.Contains(oq, "mytool submit") || strings.Contains(oq, "upload") {
		t.Errorf("the keeper's host fragment by role:\nworker %s\nqueen %s", ow, oq)
	}
}

// Every shipped prompt names the command as {{bs}}, never a bare bs, so a rename reaches
// every line (bees-13.9); and a beads goal's worker files through bs bead new, which keeps
// it in the project, never bd create.
func TestPromptsNameTheCommandThroughBs(t *testing.T) {
	bare := regexp.MustCompile("(^|[`(\\s])bs (bead|epic|send|inbox|done|status|spawn|end|prune|goal|check)\\b")
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".md" {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(b), "\n") {
			if bare.MatchString(line) {
				t.Errorf("%s:%d names bs bare: %s", path, i+1, line)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile("goal/beads.md"); !strings.Contains(string(b), "{{bs}} bead new --parent <bead>") || strings.Contains(string(b), "bd create") {
		t.Errorf("goal/beads.md:\n%s", b)
	}
}

// A custom type's fragment is the keeper's text, split by role like a built-in one; a
// command workspace gets its own section, naming no VCS.
func TestACustomGoalsFragmentIsTheKeepers(t *testing.T) {
	own := prompt.Own{"cl": "`--goal cl`: a CL, complete once submitted.\n<!-- worker -->\n- Mail it with `cl mail`.\n<!-- queen -->\n- Submit it with `cl submit`.\n"}
	w := prompt.Text(prompt.Worker, "web2", "claude", "command", []string{"cl"}, own)
	q := prompt.Text(prompt.Queen, "web2", "claude", "command", []string{"cl"}, own)
	if !strings.Contains(w, "## Goal\n\n`--goal cl`: a CL") || !strings.Contains(w, "cl mail") || strings.Contains(w, "cl submit") || strings.Contains(w, "checks it and says") {
		t.Fatalf("worker:\n%s", w)
	}
	if !strings.Contains(q, "cl submit") || strings.Contains(q, "cl mail") {
		t.Fatalf("queen:\n%s", q)
	}
	ws := w[strings.Index(w, "\n## Workspace\n"):strings.Index(w, "\n## Goal\n")]
	if !strings.Contains(ws, "[workspace.command]") || strings.Contains(strings.ToLower(ws), "git") {
		t.Fatalf("command workspace section:\n%s", ws)
	}
}

// QUEEN.md allows fast, non-blocking ephemeral helpers and lightweight subagents while
// keeping project edits, builds, audits, and long tasks on workers; WORKER.md welcomes
// lightweight subagents (bees-10.9).
func TestLightweightSubagentsAndEphemeralHelpers(t *testing.T) {
	q := prompt.Text(prompt.Queen, "web2", "agy", "git_worktree", []string{"pr"}, nil)
	for _, want := range []string{
		"Fast, non-blocking helpers and lightweight subagents",
		"/tmp",
		"$XDG_RUNTIME_DIR",
		"still goes to a worker",
	} {
		if !strings.Contains(q, want) {
			t.Errorf("queen prompt lacks %q:\n%s", want, q)
		}
	}
	w := prompt.Text(prompt.Worker, "web2", "agy", "none", []string{"note"}, nil)
	if !strings.Contains(w, "lightweight subagents") {
		t.Errorf("worker prompt lacks lightweight subagents guidance:\n%s", w)
	}
}
