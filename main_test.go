package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tmstorm/prowl/internal/config"
	"github.com/tmstorm/prowl/internal/core"
	"github.com/tmstorm/prowl/internal/gh"
	"github.com/tmstorm/prowl/internal/ghtest"
	"github.com/tmstorm/prowl/internal/logs"
	"github.com/tmstorm/prowl/internal/skill"
	"github.com/tmstorm/prowl/internal/store"
)

// -h on any command prints its section of the prowl command's docs instead
// of running it, and help and the docs neither read nor write the config or
// the data directory, so they work with a broken config.
func TestHelp(t *testing.T) {
	home := t.TempDir()
	for _, v := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "APPDATA", "LOCALAPPDATA"} {
		t.Setenv(v, filepath.Join(home, v))
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"update", "--help"}, "## prowl update"},
		{[]string{"review", "-h"}, "## prowl review"},
		{[]string{"findings", "123", "--help"}, "## prowl findings"},
		{[]string{"--help"}, "prowl docs cli explains every command"},
		{[]string{"docs", "stale_after"}, "`stale_after`"},
	} {
		if out := stdout(t, func() error { return run(c.args) }); !strings.Contains(out, c.want) {
			t.Errorf("prowl %s printed %q, want %q", strings.Join(c.args, " "), out, c.want)
		}
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Errorf("help wrote %v", entries)
	}
}

// The first run of each version refreshes a skill an earlier prowl wrote,
// as the prowl that ran the update is the older one. prowl skill install
// records where it wrote the skill, so prowl skill refresh finds it there,
// and leaves the one you changed.
func TestSkillRefresh(t *testing.T) {
	home := t.TempDir()
	for _, v := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "APPDATA", "LOCALAPPDATA"} {
		t.Setenv(v, filepath.Join(home, v))
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	old, err := os.ReadFile(filepath.Join("internal", "skill", "testdata", "SKILL-v0.1.0.md"))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(home)
	claude := filepath.Join(skill.Dir("claude"), "SKILL.md")
	_ = os.MkdirAll(filepath.Dir(claude), 0o755)
	_ = os.WriteFile(claude, old, 0o644)
	stdout(t, func() error { return run([]string{"skill", "install", "custom"}) })
	if b, _ := os.ReadFile(claude); string(b) != string(skill.Content) {
		t.Error("the first run of this version didn't refresh the skill an earlier prowl wrote")
	}
	stdout(t, func() error { return run([]string{"skill", "install", "--agent", "codex"}) })
	custom := filepath.Join(home, "custom", "SKILL.md")
	_ = os.WriteFile(custom, old, 0o644)
	_ = os.WriteFile(filepath.Join(skill.Dir("codex"), "SKILL.md"), []byte("my own version"), 0o644)

	out := stdout(t, func() error { return run([]string{"skill", "refresh"}) })
	if b, _ := os.ReadFile(custom); string(b) != string(skill.Content) {
		t.Error("the skill in the dir you installed it to wasn't refreshed")
	}
	if !strings.Contains(out, skill.Dir("codex")+" as it is: you changed it") {
		t.Errorf("refresh didn't say it left the changed skill: %q", out)
	}
	_ = os.WriteFile(claude, old, 0o644)
	stdout(t, func() error { return run([]string{"skill", "print"}) })
	if b, _ := os.ReadFile(claude); string(b) != string(old) {
		t.Error("a later run of the same version refreshed the skills again")
	}
}

// stdout is what f prints, failing the test if f fails.
func stdout(t *testing.T, f func() error) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	ferr := f()
	os.Stdout = old
	w.Close()
	b, _ := io.ReadAll(r)
	if ferr != nil {
		t.Fatal(ferr)
	}
	return string(b)
}

// Every command reads its flags the same way: before or after its
// arguments, with the value after a space or an =.
func TestFlags(t *testing.T) {
	home := t.TempDir()
	for _, v := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "APPDATA", "LOCALAPPDATA"} {
		t.Setenv(v, filepath.Join(home, v))
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"edits", "--since=12h", "--repo", "api"}, "no posted AI reviews in that time"},
		{[]string{"edits", "--since", "soon"}, "want e.g. 30d or 12h"},
		{[]string{"findings", "--agent=codex", "o/api#1", "--all"}, "no finished review for o/api#1 yet"},
		{[]string{"findings", "--agent"}, "flag needs an argument"},
		{[]string{"slack", "now"}, `unexpected argument "now"`},
		{[]string{"uninstall", "--force"}, "not defined: -force"},
	} {
		if err := run(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("prowl %s: %v, want %q", strings.Join(c.args, " "), err, c.want)
		}
	}
}

// prowl list --json prints what needs you as one JSON array a status bar can
// read, and an empty array, not null, when nothing does.
func TestListJSON(t *testing.T) {
	for _, v := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME"} {
		t.Setenv(v, t.TempDir())
	}
	t.Setenv("PATH", t.TempDir())
	for _, c := range []struct {
		prs  []gh.PR
		want string
	}{
		{nil, "[]\n"},
		{[]gh.PR{ghtest.Requested(ghtest.PR("api", 1, "fix: retry on timeout", "bob"), "me"), ghtest.PR("web", 2, "feat: dark mode", "carol")}, ""},
	} {
		client, err := (&ghtest.GitHub{PRs: c.prs}).Client()
		if err != nil {
			t.Fatal(err)
		}
		st, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err = list(context.Background(), config.Default(), client, st, []string{"--json"}, &out)
		st.Close()
		if err != nil {
			t.Fatal(err)
		}
		if c.want != "" {
			if out.String() != c.want {
				t.Errorf("no PRs: got %q, want %q", out.String(), c.want)
			}
			continue
		}
		var prs []listedPR
		if err := json.Unmarshal(out.Bytes(), &prs); err != nil {
			t.Fatalf("not JSON: %v\n%s", err, out.String())
		}
		if len(prs) != 1 {
			t.Fatalf("got %d PRs, want only the one requesting a review: %+v", len(prs), prs)
		}
		got := prs[0]
		if got.PR != "o/api#1" || got.Bucket != "needs review" || got.Author != "bob" || got.URL != "https://github.com/o/api/pull/1" || got.Since.IsZero() {
			t.Errorf("got %+v", got)
		}
	}
}

// prowl logs prints the end of the log, the lines of the last --since, or
// one run's lines with what its agent printed.
func TestLogs(t *testing.T) {
	home := t.TempDir()
	for _, v := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "APPDATA", "LOCALAPPDATA"} {
		t.Setenv(v, filepath.Join(home, v))
	}
	at := func(ago time.Duration) string { return time.Now().Add(-ago).Format("2006-01-02T15:04:05") }
	log := "time=" + at(2*time.Hour) + ` level=INFO msg=synced proc=watch pid=1 prs=3` + "\n" +
		"time=" + at(10*time.Minute) + ` level=ERROR msg="review failed" proc=agent-run pid=2 run=412 pr=o/api#7` + "\n" +
		"time=" + at(5*time.Minute) + ` level=INFO msg="review done" proc=agent-run pid=3 run=4120 pr=o/api#8` + "\n"
	if err := os.MkdirAll(filepath.Dir(logs.RunPath("412")), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(logs.Path(), []byte(log), 0o600)
	_ = os.WriteFile(logs.RunPath("412"), []byte("claude: rate limited\n"), 0o600)
	for _, c := range []struct {
		args      []string
		want, not []string
	}{
		{[]string{"logs"}, []string{"prs=3", "run=412 ", "run=4120"}, nil},
		{[]string{"logs", "--since", "1h"}, []string{"run=412 ", "run=4120"}, []string{"prs=3"}},
		{[]string{"logs", "--since", "1d"}, []string{"prs=3", "run=412 ", "run=4120"}, nil},
		{[]string{"logs", "--run", "412"}, []string{`msg="review failed"`, "what run 412 printed", "claude: rate limited"}, []string{"prs=3", "run=4120"}},
	} {
		out := stdout(t, func() error { return run(c.args) })
		for _, w := range c.want {
			if !strings.Contains(out, w) {
				t.Errorf("prowl %s is missing %q:\n%s", strings.Join(c.args, " "), w, out)
			}
		}
		for _, n := range c.not {
			if strings.Contains(out, n) {
				t.Errorf("prowl %s printed %q:\n%s", strings.Join(c.args, " "), n, out)
			}
		}
	}
}

// The perf tip shows once per repo, and never for a repo perf runs on.
func TestPerfTip(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.Default()
	cfg.Agent.Extensions = []config.Extension{{Name: "perf", Repos: []string{"acme/fast"}}}
	co := core.New(cfg, nil, st)
	if tip := perfTip(cfg, co, "local:acme/web@feat/x"); !strings.Contains(tip, "measure acme/web's benchmarks") {
		t.Fatalf("first tip: %q", tip)
	}
	if tip := perfTip(cfg, co, "local:acme/web@feat/y"); tip != "" {
		t.Fatalf("the tip showed twice: %q", tip)
	}
	if tip := perfTip(cfg, co, "local:acme/fast@main"); tip != "" {
		t.Fatalf("the tip showed where perf runs: %q", tip)
	}
}

// With auto_adversarial on, prowl review on a branch that touches auth runs
// the adversarial profile next to the plain review, at once, and says why. A
// branch that touches nothing sensitive gets the plain review only, and so
// does every branch with the setting off.
func TestReviewAddsAdversarial(t *testing.T) {
	bin := fakeReviewer(t, "")

	for _, c := range []struct {
		on            bool
		file          string
		want          []string
		adversarialed bool
	}{
		{true, "internal/auth/login.go", []string{"claude", "claude:adversarial"}, true},
		{true, "internal/cart/total.go", []string{"claude"}, false},
		{false, "internal/auth/login.go", []string{"claude"}, false},
	} {
		_ = os.Remove(filepath.Join(bin, "prompts"))
		t.Chdir(branchChanging(t, c.file))
		st, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		cfg := config.Default()
		cfg.Agent.AutoAdversarial = c.on
		if err := review(context.Background(), cfg, nil, st, nil); err != nil {
			t.Fatal(err)
		}
		runs, _ := st.Runs("local:o/api@feat/x")
		var got []string
		for _, r := range runs {
			got = append(got, r.Reviewer())
		}
		slices.Sort(got)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: reviewers %v, want %v", c.file, got, c.want)
		}
		if b, _ := os.ReadFile(filepath.Join(bin, "prompts")); strings.Contains(string(b), "Review focus: adversarial") != c.adversarialed {
			t.Errorf("%s: adversarial focus in the prompts is %v", c.file, !c.adversarialed)
		}
		st.Close()
	}
}

// When the plain review can't run, prowl review cancels the adversarial one
// instead of waiting minutes for findings it would never print, and with
// --detach doesn't start it.
func TestReviewCancelsAdversarialWhenPlainFails(t *testing.T) {
	fakeReviewer(t, "sleep 60")
	t.Chdir(branchChanging(t, "internal/auth/login.go"))
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.StartRun("local:o/api@feat/x", "abc", "claude", "", os.Getpid()); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Agent.AutoAdversarial = true
	start := time.Now()
	if err := review(context.Background(), cfg, nil, st, nil); err == nil || !strings.Contains(err.Error(), "already reviewing") {
		t.Fatalf("review ended with %v", err)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Fatalf("waited %s for the adversarial review", took)
	}
	before, _ := st.Runs("local:o/api@feat/x")
	if err := review(context.Background(), cfg, nil, st, []string{"--detach"}); err == nil || !strings.Contains(err.Error(), "already reviewing") {
		t.Fatalf("detached review ended with %v", err)
	}
	if after, _ := st.Runs("local:o/api@feat/x"); len(after) != len(before) {
		t.Errorf("a detached review started %d more after the plain one failed", len(after)-len(before))
	}
}

// fakeReviewer puts a claude on PATH that answers a review with no findings,
// after running wait (e.g. "sleep 60"), and records each prompt in the
// returned directory's prompts file.
func fakeReviewer(t *testing.T, wait string) string {
	t.Helper()
	for _, v := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(v, t.TempDir())
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	bin := t.TempDir()
	_ = os.WriteFile(filepath.Join(bin, "claude"), []byte(`#!/bin/sh
case "$1" in auth) echo '{"loggedIn":true}'; exit;; esac
cat >> "$(dirname "$0")/prompts"
`+wait+`
echo '{"type":"result","session_id":"s1","structured_output":{"summary":"Fine.","verdict":"comment","findings":[],"note":"","guidelines_read":[],"skills_used":[]}}'
`), 0o755)
	_ = os.WriteFile(filepath.Join(bin, "notify-send"), []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return bin
}

// branchChanging is a checkout of o/api on branch feat/x that adds file.
func branchChanging(t *testing.T, file string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "api")
	_ = os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755)
	for _, args := range [][]string{{"init", "--quiet", "--initial-branch=main"}, {"remote", "add", "origin", "git@github.com:o/api.git"}, {"commit", "--quiet", "--allow-empty", "-m", "init"}, {"checkout", "--quiet", "-b", "feat/x"}} {
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	_ = os.WriteFile(filepath.Join(dir, file), []byte("package x\n"), 0o644)
	return dir
}

// prowl dismiss needs a reason, and from a shell without a terminal, as a
// coding agent's is, it dismisses a should-fix but refuses a must-fix.
func TestDismissCommand(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key := "local:o/api@feat/x"
	id, _ := st.StartRun(key, "abc", "claude", "", 0)
	_ = st.FinishRun(id, "s1", "", "", []store.Finding{{Severity: "must-fix", Path: "a.go", Line: 3, Title: "A panics"}, {Severity: "should-fix", Title: "Two unrelated features"}})
	if err := dismiss(st, []string{"2", key}); err == nil || !strings.Contains(err.Error(), "--reason") {
		t.Errorf("without a reason: %v", err)
	}
	if err := dismiss(st, []string{"1", "--reason", "it can't panic", key}); err == nil || !strings.Contains(err.Error(), "must-fix") {
		t.Errorf("an agent dismissed a must-fix: %v", err)
	}
	if err := dismiss(st, []string{"2", "--reason", "kept together on purpose", key}); err != nil {
		t.Fatal(err)
	}
	if r, _ := st.Run(id); r.Findings[0].Excluded || r.Findings[1].Dismissed != "kept together on purpose" {
		t.Errorf("findings: %+v", r.Findings)
	}
	if d := dismissed(st, key); len(d) != 1 || d[0] != `"Two unrelated features" (kept together on purpose)` {
		t.Errorf("prowl review would list: %q", d)
	}
	newer, _ := st.StartRun(key, "def", "claude", "", 0)
	_ = st.FinishRun(newer, "s2", "", "", []store.Finding{{Severity: "should-fix", Title: "Two unrelated features"}})
	if d := dismissed(st, key); len(d) != 0 {
		t.Errorf("listed a dismissal the newest review undid: %q", d)
	}
}
