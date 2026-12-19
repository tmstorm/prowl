package core_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tmstorm/prowl/internal/agent"
	"github.com/tmstorm/prowl/internal/config"
	"github.com/tmstorm/prowl/internal/core"
	"github.com/tmstorm/prowl/internal/gh"
	"github.com/tmstorm/prowl/internal/ghtest"
	"github.com/tmstorm/prowl/internal/platform"
	"github.com/tmstorm/prowl/internal/store"
)

func newCore(t *testing.T, fake *ghtest.GitHub) (*core.Core, *store.Store) {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	c, err := fake.Client()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	co := core.New(config.Default(), c, st)
	if !co.TakeRole() {
		t.Fatal("a lone prowl didn't take the role")
	}
	t.Cleanup(co.ReleaseRole)
	return co, st
}

func refresh(t *testing.T, co *core.Core) core.Inbox {
	t.Helper()
	if _, err := co.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	return co.Inbox()
}

func find(in core.Inbox, key string) (core.PR, bool) {
	i := slices.IndexFunc(in.Items, func(it core.PR) bool { return it.Key == key })
	if i < 0 {
		return core.PR{}, false
	}
	return in.Items[i], true
}

// A sync classifies the inbox, and the next start shows it before syncing.
func TestRefreshAndRestart(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 1, "fix: one", "alice"), "me")}}
	co, st := newCore(t, fake)
	if it, ok := find(refresh(t, co), "o/api#1"); !ok || it.Bucket != core.NeedsReview {
		t.Fatalf("want o/api#1 in needs review, got %+v", it)
	}
	c, _ := fake.Client()
	next := core.New(config.Default(), c, st).Inbox()
	if _, ok := find(next, "o/api#1"); !ok || next.Viewer != "me" {
		t.Fatalf("a new core should start from the last sync: %+v", next)
	}
}

// A PR opened by link stays through syncs, and leaves once it's merged.
func TestOpenByLink(t *testing.T) {
	fake := &ghtest.GitHub{Others: []gh.PR{ghtest.PR("infra", 5, "chore: release", "bob")}, Closed: map[string]bool{}}
	co, _ := newCore(t, fake)
	if _, err := co.Open(t.Context(), "o/infra", 5); err != nil {
		t.Fatal(err)
	}
	if _, ok := find(refresh(t, co), "o/infra#5"); !ok {
		t.Fatal("a PR opened by link left the inbox on the next sync")
	}
	fake.Closed["o/infra#5"] = true
	if err := co.RefreshPR(t.Context(), "o/infra#5"); err != nil {
		t.Fatal(err)
	}
	if _, ok := find(co.Inbox(), "o/infra#5"); ok {
		t.Fatal("a merged PR stayed in the inbox")
	}
}

// Peeking at a repo brings in every open PR in it until Unpeek.
func TestPeek(t *testing.T) {
	co, _ := newCore(t, &ghtest.GitHub{Others: []gh.PR{ghtest.PR("infra", 5, "chore: release", "bob")}})
	co.PeekRepo("o/infra")
	if it, ok := find(refresh(t, co), "o/infra#5"); !ok || it.Bucket != core.Unclaimed {
		t.Fatalf("want the peeked repo's PR as unclaimed, got %+v", it)
	}
	if err := co.RefreshPR(t.Context(), "o/infra#5"); err != nil {
		t.Fatal(err)
	}
	if it, _ := find(co.Inbox(), "o/infra#5"); it.Bucket != core.Unclaimed {
		t.Fatalf("want the peeked PR unclaimed after it refreshed, got %v", it.Bucket)
	}
	co.Unpeek()
	if _, ok := find(refresh(t, co), "o/infra#5"); ok {
		t.Fatal("the PR stayed after Unpeek")
	}
}

// Without orgs, an author peek searches the owners of the repos in your
// inbox, not all of GitHub.
func TestPeekAuthorWithoutOrgs(t *testing.T) {
	mine := ghtest.Requested(ghtest.PR("api", 1, "fix: one", "alice"), "me")
	inOrg := ghtest.PR("web", 3, "feat: in your org", "alice")
	elsewhere := ghtest.PR("lib", 9, "fix: elsewhere", "alice")
	elsewhere.Repository.NameWithOwner = "x/lib"
	co, _ := newCore(t, &ghtest.GitHub{PRs: []gh.PR{mine}, Others: []gh.PR{inOrg, elsewhere}})
	refresh(t, co)
	co.PeekAuthor("alice")
	in := refresh(t, co)
	if _, ok := find(in, "o/web#3"); !ok {
		t.Fatal("the author's PR in an inbox owner's repo isn't in the inbox")
	}
	if _, ok := find(in, "x/lib#9"); ok {
		t.Fatal("the author peek searched past the inbox's owners")
	}
}

// Peeking at an app finds its PRs the way GitHub searches for an app,
// author:app/<name>.
func TestPeekAuthorApp(t *testing.T) {
	bump := ghtest.Requested(ghtest.PR("api", 1, "chore: bump x", "dependabot"), "me")
	other := ghtest.PR("web", 9, "chore: bump y", "dependabot")
	bump.Author.Typename, other.Author.Typename = "Bot", "Bot"
	co, _ := newCore(t, &ghtest.GitHub{PRs: []gh.PR{bump}, Others: []gh.PR{other}})
	refresh(t, co)
	co.PeekAuthor("dependabot")
	if _, ok := find(refresh(t, co), "o/web#9"); !ok {
		t.Fatal("the app's other PR isn't in the inbox")
	}
}

// A reviewed PR that isn't in the inbox keeps its history while it is open
// (opened by link, say) and loses it once merged, with the refs its reviews
// fetched into your checkout. Refs and worktrees of a PR prowl has no review
// of go too, whatever case the remote spells the repo in, and a checkout of
// a repo that isn't on GitHub keeps its refs.
func TestPruneClosedKeepsOpenPRs(t *testing.T) {
	path := os.Getenv("PATH")
	fake := &ghtest.GitHub{Others: []gh.PR{ghtest.PR("r", 1, "a", "bob"), ghtest.PR("r", 2, "b", "bob")},
		Closed: map[string]bool{"o/r#2": true}}
	co, st := newCore(t, fake)
	t.Setenv("PATH", path)
	for _, key := range []string{"o/r#1", "o/r#2"} {
		if _, err := st.StartRun(key, "h", "claude", "", 0); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	repo := filepath.Join(root, "r")
	_ = os.MkdirAll(repo, 0o755)
	gitIn(t, repo, "init", "-q")
	gitIn(t, repo, "remote", "add", "origin", "https://github.com/O/R.git")
	gitIn(t, repo, "commit", "-q", "--allow-empty", "-m", "first")
	for _, n := range []string{"1", "2", "3"} {
		gitIn(t, repo, "update-ref", "refs/prowl/pr-"+n+"-claude", "HEAD")
	}
	elsewhere := filepath.Join(root, "mirror")
	_ = os.MkdirAll(elsewhere, 0o755)
	gitIn(t, elsewhere, "init", "-q")
	gitIn(t, elsewhere, "remote", "add", "origin", "https://git.example.com/o/r.git")
	gitIn(t, elsewhere, "commit", "-q", "--allow-empty", "-m", "first")
	gitIn(t, elsewhere, "update-ref", "refs/prowl/pr-9-claude", "HEAD")
	orphan := agent.WorktreePath("o/r", 3, "claude")
	gitIn(t, repo, "worktree", "add", "-q", "--detach", orphan, "HEAD")
	if _, err := co.UpdateConfig(func(c *config.Config) error { c.RepoRoots = []string{root}; return nil }); err != nil {
		t.Fatal(err)
	}
	refresh(t, co)
	co.PruneClosed(t.Context())
	if runs, _ := st.Runs("o/r#1"); len(runs) != 1 {
		t.Error("an open PR outside the inbox lost its review history")
	}
	if runs, _ := st.Runs("o/r#2"); len(runs) != 0 {
		t.Error("a merged PR kept its review history")
	}
	out, _ := exec.Command("git", "-C", repo, "for-each-ref", "--format=%(refname)", "refs/prowl/").Output()
	if refs := strings.TrimSpace(string(out)); refs != "refs/prowl/pr-1-claude\nrefs/prowl/pr-3-claude" {
		t.Errorf("after the sync, refs left: %q", refs)
	}
	co.PruneOrphans()
	out, _ = exec.Command("git", "-C", repo, "for-each-ref", "--format=%(refname)", "refs/prowl/").Output()
	if refs := strings.TrimSpace(string(out)); refs != "refs/prowl/pr-1-claude" {
		t.Errorf("refs left: %q", refs)
	}
	if _, err := os.Stat(orphan); err == nil {
		t.Error("the orphaned worktree is still there")
	}
	if out, _ := exec.Command("git", "-C", elsewhere, "for-each-ref", "refs/prowl/").Output(); len(out) == 0 {
		t.Error("a checkout of a repo not on GitHub lost its refs")
	}
}

// Refresh reports what changed since the last sync, even one made by an
// earlier run, so `prowl watch` can catch up on what happened while it was
// off.
func TestChangesSinceLastRun(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 1, "fix: one", "alice"), "me")}}
	co, st := newCore(t, fake)
	if changes, _ := co.Refresh(t.Context()); len(changes) != 1 {
		t.Fatalf("the first sync ever should report the PR that needs you: %v", changes)
	}
	fake.PRs = append(fake.PRs, ghtest.Requested(ghtest.PR("api", 2, "fix: two", "alice"), "me"))
	co.ReleaseRole()
	c, _ := fake.Client()
	next := core.New(config.Default(), c, st)
	next.TakeRole()
	t.Cleanup(next.ReleaseRole)
	changes, err := next.Refresh(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Key != "o/api#2" {
		t.Fatalf("want only the PR that arrived while prowl was off, got %v", changes)
	}
}

// Watching a repo saves it in the config and brings in all its open PRs.
func TestWatch(t *testing.T) {
	co, _ := newCore(t, &ghtest.GitHub{Others: []gh.PR{ghtest.PR("infra", 5, "chore: release", "bob")}})
	if err := co.WatchRepo("o/infra", true); err != nil {
		t.Fatal(err)
	}
	if saved, _ := config.Load(); !slices.Contains(saved.WatchRepos, "o/infra") || !slices.Contains(co.Config().WatchRepos, "o/infra") {
		t.Fatalf("watch_repos not saved: %v", saved.WatchRepos)
	}
	if _, ok := find(refresh(t, co), "o/infra#5"); !ok {
		t.Fatal("a watched repo's PR is missing")
	}
	if err := co.WatchRepo("o/infra", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := find(refresh(t, co), "o/infra#5"); ok {
		t.Fatal("the PR stayed after unwatching")
	}
}

// A snoozed PR is marked in the inbox and left out of what changed, until
// you unsnooze it.
func TestSnooze(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.PR("api", 1, "feat: mine", "me")}}
	co, _ := newCore(t, fake)
	refresh(t, co)
	if err := co.Snooze("o/api#1", time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, ok := co.Inbox().Snoozed["o/api#1"]; !ok {
		t.Fatal("not marked snoozed")
	}
	fake.PRs[0].ReviewDecision = "CHANGES_REQUESTED"
	if changes, _ := co.Refresh(t.Context()); len(changes) != 0 {
		t.Fatalf("a snoozed PR was reported as changed: %v", changes)
	}
	if err := co.Unsnooze("o/api#1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := co.Inbox().Snoozed["o/api#1"]; ok {
		t.Fatal("still snoozed")
	}
	fake.PRs[0].ReviewDecision = "APPROVED"
	if changes, _ := co.Refresh(t.Context()); len(changes) != 1 {
		t.Fatalf("once unsnoozed, the approval should be a change: %v", changes)
	}
}

// Claiming a PR requests you as reviewer on GitHub.
func TestClaim(t *testing.T) {
	fake := &ghtest.GitHub{Others: []gh.PR{ghtest.PR("infra", 5, "chore: release", "bob")}}
	co, _ := newCore(t, fake)
	if _, err := co.Open(t.Context(), "o/infra", 5); err != nil {
		t.Fatal(err)
	}
	if err := co.Claim(t.Context(), "o/infra#5"); err != nil {
		t.Fatal(err)
	}
	if !fake.Wrote("POST /repos/o/infra/pulls/5/requested_reviewers") {
		t.Fatal("no review request sent")
	}
}

// MarkViewed returns when you last looked at a PR.
func TestMarkViewed(t *testing.T) {
	co, _ := newCore(t, &ghtest.GitHub{})
	if first, _ := co.MarkViewed("o/api#1"); !first.IsZero() {
		t.Fatalf("never viewed, got %v", first)
	}
	if again, _ := co.MarkViewed("o/api#1"); again.IsZero() {
		t.Fatal("the first view wasn't recorded")
	}
}

// Detail and Diff fetch what the PR page shows; Diff can start from the
// commit you last reviewed.
func TestDetailAndDiff(t *testing.T) {
	p := ghtest.Requested(ghtest.PR("api", 1, "fix: one", "alice"), "me")
	p.Reviews.Nodes = []gh.Review{{Author: &gh.Actor{Login: "me"}, State: "COMMENTED", SubmittedAt: time.Now(),
		Commit: &struct {
			Oid string `json:"oid"`
		}{"old"}}}
	fake := &ghtest.GitHub{PRs: []gh.PR{p}, Bodies: map[int]string{1: "the description"},
		Diffs: map[int]string{1: "full diff"}, Compares: map[string]string{"old...abc1234": "since your review"}}
	co, _ := newCore(t, fake)
	refresh(t, co)
	if det, err := co.Detail(t.Context(), "o/api#1"); err != nil || det.Body != "the description" {
		t.Fatalf("detail: %v %+v", err, det)
	}
	if d, err := co.Diff(t.Context(), "o/api#1", false); err != nil || d != "full diff" {
		t.Fatalf("full diff: %v %q", err, d)
	}
	if d, err := co.Diff(t.Context(), "o/api#1", true); err != nil || d != "since your review" {
		t.Fatalf("diff since review: %v %q", err, d)
	}
}

// Marking a file viewed, replying to a thread and resolving it go to GitHub.
func TestFilesAndThreads(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 1, "fix: one", "alice"), "me")},
		Threads: map[int][]gh.Thread{1: {{ID: "thread-1"}}}}
	co, _ := newCore(t, fake)
	refresh(t, co)
	if err := co.SetFileViewed(t.Context(), "o/api#1", "a.go", true); err != nil {
		t.Fatal(err)
	}
	if err := co.Reply(t.Context(), "thread-1", "done"); err != nil {
		t.Fatal(err)
	}
	if err := co.Resolve(t.Context(), "thread-1", true); err != nil {
		t.Fatal(err)
	}
	if err := co.Resolve(t.Context(), "thread-1", false); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"mutation markFileAsViewed", "POST /repos/o/api/pulls/1/comments/101/replies", "mutation resolveReviewThread", "mutation unresolveReviewThread"} {
		if !fake.Wrote(w) {
			t.Errorf("missing %s", w)
		}
	}
}

// OrgRepos lists every repo in your orgs.
func TestOrgRepos(t *testing.T) {
	co, _ := newCore(t, &ghtest.GitHub{Repos: []string{"o/api", "o/infra"}})
	cfg := config.Default()
	cfg.Orgs = []string{"o"}
	co.SetConfig(cfg)
	if got := co.OrgRepos(t.Context()); len(got) != 2 {
		t.Fatalf("got %v", got)
	}
}

// fakeClaude puts a claude on PATH that says it's logged in.
func fakeClaude(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\necho '{\"loggedIn\":true}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
}

// Run reports a review that progressed in the background, e.g. one an agent
// process finished.
func TestRunReportsReviews(t *testing.T) {
	co, st := newCore(t, &ghtest.GitHub{})
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	co.Run(ctx)
	id, _ := st.StartRun("o/api#1", "abc", "claude", "", 0)
	_ = st.FinishRun(id, "s1", "looks fine", "", nil)
	waitEvent(t, co, core.RunsChanged)
	if runs := co.Runs()["o/api#1"]; len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("reviews: %+v", runs)
	}
}

// A local review started by another prowl (`prowl review` in a checkout)
// joins the inbox when its run shows up, without waiting for a sync.
func TestRunShowsLocalReviewStartedElsewhere(t *testing.T) {
	dir := localRepo(t)
	path := os.Getenv("PATH")
	co, st := newCore(t, &ghtest.GitHub{})
	t.Setenv("PATH", path)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	co.Run(ctx)
	key := gh.LocalKey("o/api", "feat/x")
	if err := st.SaveLocal(store.Local{Key: key, Repo: "o/api", Branch: "feat/x", Dir: dir, Base: "main", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartRun(key, "abc", "claude", "", 0); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, co, core.LocalsChanged)
	if it, ok := find(co.Inbox(), key); !ok || it.Bucket != core.Local {
		t.Fatalf("the local review isn't in the inbox: %+v", co.Inbox().Items)
	}
}

// A review can't start without its agent or git, nor revise a review that
// doesn't exist.
func TestReviewNeedsAgentAndRun(t *testing.T) {
	co, _ := newCore(t, &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 1, "fix: one", "alice"), "me")}})
	refresh(t, co)
	if _, err := co.Review("o/api#1", ""); err == nil || !strings.Contains(err.Error(), "not on your PATH") {
		t.Fatalf("want a missing agent, got %v", err)
	}
	fakeClaude(t)
	if _, err := co.Review("o/api#1", ""); err == nil || !strings.Contains(err.Error(), "AI reviews need git") {
		t.Fatalf("want a missing git, got %v", err)
	}
	if _, err := co.Revise("o/api#1", "claude", "drop the nit"); err == nil || !strings.Contains(err.Error(), "no Claude review to revise") {
		t.Fatalf("want nothing to revise, got %v", err)
	}
}

// Excluding findings is saved, one at a time or all but must-fix, and
// discarding a run removes it with its notes.
func TestFindingsAndDiscard(t *testing.T) {
	_, st := newCore(t, &ghtest.GitHub{})
	id, _ := st.StartRun("o/api#1", "abc", "claude", "", 0)
	_ = st.FinishRun(id, "s1", "summary", "", []store.Finding{{Severity: "must-fix", Title: "a"}, {Severity: "nit", Title: "b"}})
	_ = st.AddNote("o/api#1", "claude", "you", "drop b")
	co := core.New(config.Default(), mustClient(t), st)
	if err := co.SetExcluded(id, 0, true); err != nil {
		t.Fatal(err)
	}
	if r, _ := st.Run(id); !r.Findings[0].Excluded || r.Findings[1].Excluded {
		t.Fatalf("after excluding the first: %+v", r.Findings)
	}
	if err := co.MustFixOnly("o/api#1", true); err != nil {
		t.Fatal(err)
	}
	if r, _ := st.Run(id); r.Findings[0].Excluded || !r.Findings[1].Excluded {
		t.Fatalf("must-fix only: %+v", r.Findings)
	}
	if len(co.Notes("o/api#1")["claude"]) != 1 {
		t.Fatal("the note is missing")
	}
	if err := co.Discard(id); err != nil {
		t.Fatal(err)
	}
	if len(co.Runs()["o/api#1"]) != 0 || len(co.Notes("o/api#1")) != 0 {
		t.Fatal("the run or its notes survived the discard")
	}
}

// Chat is the command that resumes the review's session in its worktree.
func TestChat(t *testing.T) {
	_, st := newCore(t, &ghtest.GitHub{})
	fakeClaude(t)
	id, _ := st.StartRun("o/api#1", "abc", "claude", "", 0)
	if _, err := core.New(config.Default(), mustClient(t), st).Chat("o/api#1", "claude"); err == nil || !strings.Contains(err.Error(), "wait for the review") {
		t.Fatalf("a running review can't be chatted with: %v", err)
	}
	_ = st.FinishRun(id, "s1", "summary", "", nil)
	co := core.New(config.Default(), mustClient(t), st)
	wt := agent.WorktreePath("o/api", 1, "claude")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	spec, err := co.Chat("o/api#1", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if args := strings.Join(spec.Args, " "); !strings.HasPrefix(args, "claude --resume s1 --setting-sources user --mcp-config") ||
		!strings.Contains(args, `"args":["agent-tools","o/api",`+strconv.Quote(wt)+`,"--chat"]`) || !strings.Contains(args, "--allowedTools mcp__prowl__run,mcp__prowl__docs") || spec.Dir != wt || spec.Quit == "" {
		t.Fatalf("a chat gets the docs tool without a run image: %q in %s, quit %q", spec.Args, spec.Dir, spec.Quit)
	}
	if !slices.Contains(spec.Env, "PROWL_REVIEW=o/api#1") {
		t.Error("the chat's agent should get PROWL_REVIEW naming the PR")
	}

	bin := t.TempDir()
	_ = os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := config.Default()
	cfg.Agent.RunImages = map[string]string{"*": "golang:1.27"}
	spec, err = core.New(cfg, mustClient(t), st).Chat("o/api#1", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if args := strings.Join(spec.Args, " "); !strings.Contains(args, `"args":["agent-tools","o/api",`+strconv.Quote(wt)+`,"--chat"]`) || !strings.Contains(args, "--allowedTools mcp__prowl__run") {
		t.Fatalf("a chat about a PR review gets the run tool on its worktree: %s", args)
	}
}

func mustClient(t *testing.T) *gh.Client {
	t.Helper()
	c, err := (&ghtest.GitHub{}).Client()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// An agent draft is one review from every agent's included findings: the
// main reviewer's summary as the body, PR-level findings under it, your
// pending comments last, and a change request when a finding is must-fix.
// Posting it marks what went out and keeps the draft beside your edit, and
// goes on the commit the agent reviewed even after the author pushed.
func TestAgentDraftAndSubmit(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")}}
	_, st := newCore(t, fake)
	claude, _ := st.StartRun("o/api#7", "abc1234", "claude", "", 0)
	_ = st.FinishRun(claude, "s1", "**Verdict: request changes**\n\nThe map write races.", "", []store.Finding{
		{Severity: "must-fix", Path: "a.go", Line: 10, Title: "nil map write", Body: "Init it."},
		{Severity: "nit", Path: "a.go", Line: 20, Title: "naming", Body: "Rename.", Excluded: true}})
	codex, _ := st.StartRun("o/api#7", "abc1234", "codex", "", 0)
	_ = st.FinishRun(codex, "s2", "codex summary", "", []store.Finding{{Severity: "should-fix", Title: "description is stale", Body: "Update it."}})
	c, _ := fake.Client()
	co := core.New(config.Default(), c, st)
	refresh(t, co)
	co.SetPending("o/api#7", []core.DraftComment{{Path: "b.go", Line: 3, Side: "RIGHT", Body: "mine"}})

	d, err := co.AgentDraft("o/api#7", "")
	if err != nil {
		t.Fatal(err)
	}
	if d.Event != "REQUEST_CHANGES" || !strings.HasPrefix(d.Body, "The map write races.") || !strings.Contains(d.Body, "description is stale") {
		t.Fatalf("draft: %+v", d)
	}
	if len(d.Comments) != 2 || d.Comments[0].Path != "a.go" || d.Comments[1].Body != "mine" {
		t.Fatalf("comments: %+v", d.Comments)
	}

	fake.PRs[0].HeadRefOid = "def5678"
	refresh(t, co)
	d.Body = "Races on the map. Init it first."
	if _, err := co.Submit(t.Context(), "o/api#7", d); err != nil {
		t.Fatal(err)
	}
	if rv := fake.Reviews(); len(rv) != 1 || rv[0]["event"] != "REQUEST_CHANGES" || rv[0]["commit_id"] != "abc1234" {
		t.Fatalf("sent: %v", rv)
	}
	if r, _ := st.Run(claude); r.Status != "posted" || !r.Findings[0].Posted || r.Findings[1].Posted {
		t.Fatalf("claude run after posting: %+v", r)
	}
	posts, _ := st.Posts(time.Time{})
	if len(posts) != 1 || !strings.HasPrefix(posts[0].Draft.Body, "The map write races.") || posts[0].Posted.Body != d.Body {
		t.Fatalf("posts: %+v", posts)
	}
	if len(co.Pending("o/api#7")) != 0 {
		t.Fatal("pending comments survived the review")
	}
}

// A finding added to the review while you edit its draft, such as an
// on-demand extension's, stays unposted when the draft goes out without it.
func TestPostMarksOnlyWhatWentOut(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")}}
	_, st := newCore(t, fake)
	run, _ := st.StartRun("o/api#7", "abc1234", "claude", "", 0)
	_ = st.FinishRun(run, "s1", "One issue.", "", []store.Finding{{Severity: "should-fix", Path: "a.go", Line: 10, Title: "naming", Body: "Rename."}})
	c, _ := fake.Client()
	co := core.New(config.Default(), c, st)
	refresh(t, co)
	d, err := co.AgentDraft("o/api#7", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.AddFindings(run, []store.Finding{{Severity: "nit", Path: "b.go", Line: 3, Title: "slow job", Body: "Cache it.", ExtensionID: "factory-1"}})
	if _, err := co.Submit(t.Context(), "o/api#7", d); err != nil {
		t.Fatal(err)
	}
	r, _ := st.Run(run)
	if len(r.Findings) != 2 || !r.Findings[0].Posted || r.Findings[1].Posted {
		t.Fatalf("findings after posting: %+v", r.Findings)
	}
}

// Approving an agent draft written before the author pushed approves the
// head; the draft's inline comments go first, on the commit they were
// written on. When the approval fails, a retry doesn't send them again.
func TestApproveAgentDraftAfterPush(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")},
		RejectReview: map[int]bool{2: true}}
	_, st := newCore(t, fake)
	run, _ := st.StartRun("o/api#7", "abc1234", "claude", "", 0)
	_ = st.FinishRun(run, "s1", "Looks fine.", "", []store.Finding{{Severity: "should-fix", Path: "a.go", Line: 10, Title: "naming", Body: "Rename."}})
	c, _ := fake.Client()
	co := core.New(config.Default(), c, st)
	refresh(t, co)
	d, err := co.AgentDraft("o/api#7", "")
	if err != nil {
		t.Fatal(err)
	}
	fake.PRs[0].HeadRefOid = "def5678"
	refresh(t, co)
	d.Event = "APPROVE"
	if sent, err := co.Submit(t.Context(), "o/api#7", d); err == nil || sent.Review {
		t.Fatalf("the approval should fail and not count as sent: %+v %v", sent, err)
	}
	if d, err = co.AgentDraft("o/api#7", ""); err != nil || len(d.Comments) != 0 {
		t.Fatalf("the retry draft still holds the sent comments: %+v %v", d.Comments, err)
	}
	d.Event = "APPROVE"
	if _, err := co.Submit(t.Context(), "o/api#7", d); err != nil {
		t.Fatal(err)
	}
	rv := fake.Reviews()
	if len(rv) != 2 || rv[0]["event"] != "COMMENT" || rv[0]["commit_id"] != "abc1234" || rv[0]["comments"] == nil ||
		rv[1]["event"] != "APPROVE" || rv[1]["commit_id"] != "def5678" || rv[1]["comments"] != nil {
		t.Fatalf("sent: %v", rv)
	}
}

// Posting one reviewer's review sends its summary, its findings, its
// replies and its event alone, and leaves the other reviewer's for later.
// That reviewer can still reply to a thread the other one's post started.
func TestAgentDraftOfOneReviewer(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")},
		Threads: map[int][]gh.Thread{7: {{ID: "t1"}, {ID: "t2"}}}}
	_, st := newCore(t, fake)
	claude, _ := st.StartRun("o/api#7", "abc1234", "claude", "", 0)
	_ = st.FinishRun(claude, "s1", "claude summary", "", []store.Finding{{Severity: "must-fix", Path: "a.go", Line: 10, Title: "nil map write", Body: "Init it."}})
	_ = st.SaveReplies(claude, []store.ThreadReply{{ThreadID: "t1", Path: "a.go", Line: 3, To: "alice", Body: "Thanks."}})
	codex, _ := st.StartRun("o/api#7", "abc1234", "codex", "", 0)
	_ = st.FinishRun(codex, "s2", "codex summary", "", []store.Finding{{Severity: "should-fix", Path: "b.go", Line: 5, Title: "naming", Body: "Rename."}})
	_ = st.SaveReplies(codex, []store.ThreadReply{{ThreadID: "t2", Path: "c.go", Line: 8, To: "alice", Body: "Still open."}})
	c, _ := fake.Client()
	co := core.New(config.Default(), c, st)
	refresh(t, co)

	d, err := co.AgentDraft("o/api#7", "codex")
	if err != nil {
		t.Fatal(err)
	}
	if d.Event != "COMMENT" || d.Body != "codex summary" || len(d.Comments) != 1 || d.Comments[0].Path != "b.go" ||
		len(d.Replies) != 1 || d.Replies[0].ThreadID != "t2" || !slices.Equal(d.Runs, []int64{codex}) {
		t.Fatalf("codex draft: %+v", d)
	}
	if _, err := co.Submit(t.Context(), "o/api#7", d); err != nil {
		t.Fatal(err)
	}
	if r, _ := st.Run(claude); r.Status == "posted" || r.Findings[0].Posted || r.Replies[0].Posted {
		t.Fatalf("claude run after posting codex's: %+v", r)
	}
	if r, _ := st.Run(codex); r.Status != "posted" || !r.Findings[0].Posted || !r.Replies[0].Posted {
		t.Fatalf("codex run after posting: %+v", r)
	}

	if d, err = co.AgentDraft("o/api#7", ""); err != nil {
		t.Fatal(err)
	}
	if d.Event != "REQUEST_CHANGES" || d.Body != "claude summary" || len(d.Comments) != 1 || d.Comments[0].Path != "a.go" || len(d.Replies) != 1 {
		t.Fatalf("what's left: %+v", d)
	}
	if _, err := co.AgentDraft("o/api#7", "gemini"); err == nil {
		t.Fatal("a draft from a reviewer that never ran")
	}
}

// A combined draft is one review on the main reviewer's commit. A review
// of another commit stays out of it, to post from its section, but its
// replies go with it. A reviewer whose findings were all left out isn't
// marked posted.
func TestAgentDraftOfOneCommit(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")},
		Threads: map[int][]gh.Thread{7: {{ID: "t1"}}}}
	_, st := newCore(t, fake)
	claude, _ := st.StartRun("o/api#7", "abc1234", "claude", "", 0)
	_ = st.FinishRun(claude, "s1", "claude summary", "", []store.Finding{{Severity: "should-fix", Path: "a.go", Line: 10, Title: "naming", Body: "Rename."}})
	codex, _ := st.StartRun("o/api#7", "def5678", "codex", "", 0)
	_ = st.FinishRun(codex, "s2", "codex summary", "", []store.Finding{{Severity: "must-fix", Path: "b.go", Line: 5, Title: "slow loop", Body: "Hoist it."}})
	_ = st.SaveReplies(codex, []store.ThreadReply{{ThreadID: "t1", Path: "old.go", Line: 3, To: "alice", Body: "Thanks, resolved."}})
	gemini, _ := st.StartRun("o/api#7", "abc1234", "gemini", "", 0)
	_ = st.FinishRun(gemini, "s3", "gemini summary", "", []store.Finding{{Severity: "nit", Path: "c.go", Line: 2, Title: "typo", Body: "Fix it.", Excluded: true}})
	fake.PRs[0].HeadRefOid = "def5678"
	c, _ := fake.Client()
	co := core.New(config.Default(), c, st)
	refresh(t, co)

	d, err := co.AgentDraft("o/api#7", "")
	if err != nil {
		t.Fatal(err)
	}
	if d.Event != "COMMENT" || d.Body != "claude summary" || len(d.Comments) != 1 || d.Comments[0].Path != "a.go" ||
		len(d.Replies) != 1 || d.Replies[0].ThreadID != "t1" {
		t.Fatalf("combined draft: %+v", d)
	}
	if _, err := co.Submit(t.Context(), "o/api#7", d); err != nil {
		t.Fatal(err)
	}
	if rv := fake.Reviews(); len(rv) != 1 || rv[0]["commit_id"] != "abc1234" {
		t.Fatalf("sent: %v", rv)
	}
	if r, _ := st.Run(codex); r.Status == "posted" || r.Findings[0].Posted || !r.Replies[0].Posted {
		t.Fatalf("codex after the combined post: %+v", r)
	}
	if r, _ := st.Run(gemini); r.Status == "posted" {
		t.Fatalf("gemini sent nothing but is marked posted: %+v", r)
	}
}

// Once the main reviewer's review is posted on its own, a combined post
// takes its summary from a reviewer not posted yet.
func TestCombinedPostAfterMainPosted(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")}}
	_, st := newCore(t, fake)
	for _, agent := range []string{"claude", "codex"} {
		id, _ := st.StartRun("o/api#7", "abc1234", agent, "", 0)
		_ = st.FinishRun(id, "s-"+agent, agent+" summary", "", []store.Finding{{Severity: "should-fix", Path: agent + ".go", Line: 1, Title: "naming", Body: "Rename."}})
	}
	c, _ := fake.Client()
	co := core.New(config.Default(), c, st)
	refresh(t, co)
	d, err := co.AgentDraft("o/api#7", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := co.Submit(t.Context(), "o/api#7", d); err != nil {
		t.Fatal(err)
	}
	if d, err = co.AgentDraft("o/api#7", ""); err != nil || d.Body != "codex summary" || len(d.Comments) != 1 || d.Comments[0].Path != "codex.go" {
		t.Fatalf("combined draft after claude posted: %+v %v", d, err)
	}
}

// After one reviewer's review is posted, another's finding on the same
// spot still goes out, at its own severity, whichever reviewed last.
func TestAgentDraftAfterAgreeingFindingPosted(t *testing.T) {
	for _, order := range [][]string{{"codex", "claude"}, {"claude", "codex"}} {
		t.Run(order[0]+" first", func(t *testing.T) {
			fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")}}
			_, st := newCore(t, fake)
			findings := map[string]store.Finding{
				"codex":  {Severity: "must-fix", Path: "a.go", Line: 10, Title: "nil map write", Body: "Init it."},
				"claude": {Severity: "nit", Path: "a.go", Line: 11, Title: "map not made", Body: "Make it."},
			}
			for _, agent := range order {
				id, _ := st.StartRun("o/api#7", "abc1234", agent, "", 0)
				_ = st.FinishRun(id, "s-"+agent, agent+" summary", "", []store.Finding{findings[agent]})
			}
			c, _ := fake.Client()
			co := core.New(config.Default(), c, st)
			refresh(t, co)
			d, err := co.AgentDraft("o/api#7", "codex")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := co.Submit(t.Context(), "o/api#7", d); err != nil {
				t.Fatal(err)
			}
			if d, err = co.AgentDraft("o/api#7", ""); err != nil {
				t.Fatal(err)
			}
			if d.Event != "COMMENT" || len(d.Comments) != 1 || !strings.Contains(d.Comments[0].Body, "map not made") {
				t.Fatalf("draft after codex posted: %+v", d)
			}
		})
	}
}

// A review that failed to post reopens in its own reviewer's draft, not in
// another reviewer's.
func TestFailedAgentDraftReopensForItsReviewer(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")},
		RejectReview: map[int]bool{1: true}}
	_, st := newCore(t, fake)
	for _, agent := range []string{"claude", "codex"} {
		id, _ := st.StartRun("o/api#7", "abc1234", agent, "", 0)
		_ = st.FinishRun(id, "s-"+agent, agent+" summary", "", []store.Finding{{Severity: "should-fix", Path: agent + ".go", Line: 1, Title: "naming", Body: "Rename."}})
	}
	c, _ := fake.Client()
	co := core.New(config.Default(), c, st)
	refresh(t, co)
	d, err := co.AgentDraft("o/api#7", "codex")
	if err != nil {
		t.Fatal(err)
	}
	d.Body = "my edit"
	if _, err := co.Submit(t.Context(), "o/api#7", d); err == nil {
		t.Fatal("the post should fail")
	}
	if d, _ := co.AgentDraft("o/api#7", "claude"); d.Reopened || d.Body != "claude summary" {
		t.Fatalf("claude's draft took codex's failed post: %+v", d)
	}
	if d, _ := co.AgentDraft("o/api#7", "codex"); !d.Reopened || d.Body != "my edit" {
		t.Fatalf("codex's draft lost the failed post: %+v", d)
	}
}

// Your own review carries your pending comments.
func TestApproveWithPending(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")}}
	co, st := newCore(t, fake)
	refresh(t, co)
	co.SetPending("o/api#7", []core.DraftComment{{Path: "b.go", Line: 3, Side: "RIGHT", Body: "nice"}})
	d := co.Draft("o/api#7", "APPROVE")
	if len(d.Comments) != 1 {
		t.Fatalf("draft: %+v", d)
	}
	if _, err := co.Submit(t.Context(), "o/api#7", d); err != nil {
		t.Fatal(err)
	}
	if rv := fake.Reviews(); len(rv) != 1 || rv[0]["event"] != "APPROVE" {
		t.Fatalf("sent: %v", rv)
	}
	if posts, _ := st.Posts(time.Time{}); len(posts) != 0 {
		t.Fatal("your own review isn't an agent post")
	}
	if it, ok := find(co.Inbox(), "o/api#7"); !ok || it.Bucket != core.Approved {
		t.Fatalf("after approving, the PR should be approved at once: %+v", it)
	}
}

// summarizer puts a claude on PATH that answers a summary turn with text,
// writing a line for each run, with its PROWL_REVIEW, to the returned file,
// or fails when text is empty.
func summarizer(t *testing.T, text string) string {
	t.Helper()
	bin := t.TempDir()
	count := filepath.Join(bin, "runs")
	answer := `echo '{"type":"result","session_id":"x","structured_output":{"summary":"` + text + `"}}'`
	if text == "" {
		answer = "exit 1"
	}
	script := "#!/bin/sh\ncase \"$1\" in auth) echo '{\"loggedIn\":true}';; *) echo run \"$PROWL_REVIEW\" >> " + count + "; cat > /dev/null\n" + answer + ";; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	return count
}

// Summarize writes a PR's summary and keeps it.
func TestSummarize(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")}, Diffs: map[int]string{7: "diff --git a/a.go b/a.go\n"}}
	co, st := newCore(t, fake)
	refresh(t, co)
	runs := summarizer(t, "Adds retries.")
	sum, err := co.Summarize(t.Context(), "o/api#7")
	if err != nil || sum.Text != "Adds retries." || sum.HeadOid != "abc1234" {
		t.Fatalf("summary: %v %+v", err, sum)
	}
	if b, _ := os.ReadFile(runs); string(b) != "run o/api#7\n" {
		t.Errorf("the summary's agent should get PROWL_REVIEW naming the PR: %q", b)
	}
	if co.Summary("o/api#7") == nil || len(co.Summarizing()) != 0 {
		t.Fatal("the summary isn't kept, or still shows as being written")
	}
	if saved, _ := st.Summaries(); saved["o/api#7"] == nil {
		t.Fatal("the summary wasn't saved")
	}
}

// A summary written while the plan is past a usage limit is kept, and
// warns you.
func TestSummaryPastUsageLimit(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")}, Diffs: map[int]string{7: "diff --git a/a.go b/a.go\n"}}
	co, _ := newCore(t, fake)
	refresh(t, co)
	bin := t.TempDir()
	_ = os.WriteFile(filepath.Join(bin, "claude"), []byte(`#!/bin/sh
case "$1" in auth) echo '{"loggedIn":true}'; exit;; esac
cat > /dev/null
echo '{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"five_hour":{"utilization":0.92},"seven_day":{"utilization":0.4}}}}'
echo '{"type":"result","session_id":"x","structured_output":{"summary":"Adds retries."}}'
`), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	sum, err := co.Summarize(t.Context(), "o/api#7")
	if err != nil || sum.Text != "Adds retries." || !strings.Contains(sum.Warning, "5-hour limit is 92% used") {
		t.Fatalf("summary: %v %+v", err, sum)
	}
	if co.Summary("o/api#7") == nil {
		t.Fatal("the summary isn't kept")
	}
}

// With auto_summary on, Run writes the summary of a PR that needs you and
// reports it. A summary that fails isn't tried again until the PR changes.
func TestAutoSummary(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")}, Diffs: map[int]string{7: "diff\n"}}
	co, _ := newCore(t, fake)
	cfg := config.Default()
	cfg.Agent.AutoSummary = true
	co.SetConfig(cfg)
	refresh(t, co)
	runs := summarizer(t, "")
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	co.Run(ctx)
	if e := waitEvent(t, co, core.SummaryChanged); e.Err == nil || e.Key != "o/api#7" {
		t.Fatalf("want a failed summary of o/api#7, got %+v", e)
	}
	time.Sleep(2500 * time.Millisecond)
	if b, _ := os.ReadFile(runs); strings.Count(string(b), "run") != 1 {
		t.Fatalf("a failed summary was retried on the same commit: %q", b)
	}
	summarizer(t, "Written on its own.")
	fake.PRs[0].HeadRefOid = "def5678"
	refresh(t, co)
	if e := waitEvent(t, co, core.SummaryChanged); e.Err != nil || co.Summary("o/api#7").Text != "Written on its own." {
		t.Fatalf("after a push: %+v %+v", e, co.Summary("o/api#7"))
	}
}

// waitEvent waits for core's next event of kind, skipping others.
func waitEvent(t *testing.T, co *core.Core, kind core.EventKind) core.Event {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case e := <-co.Events():
			if e.Kind == kind {
				return e
			}
		case <-deadline:
			t.Fatalf("no event of kind %d", kind)
		}
	}
}

// A logged-out agent shows in Accounts after a check, and can't review.
// Login gives the command that logs it in.
func TestLoggedOut(t *testing.T) {
	co, _ := newCore(t, &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 1, "fix: one", "alice"), "me")}})
	refresh(t, co)
	bin := t.TempDir()
	_ = os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\necho '{\"loggedIn\":false}'; exit 1\n"), 0o755)
	t.Setenv("PATH", bin)
	co.CheckAuth(t.Context())
	accts := co.Accounts()
	i := slices.IndexFunc(accts, func(a core.Account) bool { return a.Key == "claude" })
	if i < 0 || accts[i].Auth.LoggedIn || !accts[i].Auth.Known {
		t.Fatalf("accounts: %+v", accts)
	}
	if due := co.LoginsDue(); len(due) != 1 || due[0].Key != "claude" {
		t.Fatalf("logins due: %+v", due)
	}
	if _, err := co.Review("o/api#1", ""); err == nil || !strings.Contains(err.Error(), "isn't logged in") {
		t.Fatalf("want a refused review, got %v", err)
	}
	if err := co.CheckAgent("claude"); err == nil || !strings.Contains(err.Error(), "isn't logged in") {
		t.Fatalf("CheckAgent should say claude is logged out: %v", err)
	}
	if err := co.CheckAgent("codex"); err == nil || !strings.Contains(err.Error(), "not on your PATH") {
		t.Fatalf("CheckAgent should say codex is missing: %v", err)
	}
	if login, err := co.Login("claude"); err != nil || login.Args[0] != "claude" {
		t.Fatalf("login: %v %+v", err, login)
	}
}

// UpdateConfig saves and applies a setting; an edit to the file made outside
// prowl is picked up by Run and reported.
func TestConfigChanges(t *testing.T) {
	co, _ := newCore(t, &ghtest.GitHub{})
	if _, err := co.UpdateConfig(func(c *config.Config) error { c.GroupBy = "repo"; return nil }); err != nil {
		t.Fatal(err)
	}
	if saved, _ := config.Load(); saved.GroupBy != "repo" || co.Config().GroupBy != "repo" {
		t.Fatalf("not saved and applied: %q %q", saved.GroupBy, co.Config().GroupBy)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	co.Run(ctx)
	time.Sleep(1100 * time.Millisecond)
	edited, _ := config.Load()
	edited.Theme = "nord"
	if err := edited.Save(); err != nil {
		t.Fatal(err)
	}
	if e := waitEvent(t, co, core.ConfigChanged); e.Err != nil || co.Config().Theme != "nord" {
		t.Fatalf("the edit wasn't picked up: %v %q", e.Err, co.Config().Theme)
	}
}

// Detail carries the head commit's checks, only the latest run of each, and
// CheckLog the lines of a failed Actions job's log leading up to its error,
// without timestamps, group markers or the cleanup after it.
func TestChecks(t *testing.T) {
	var log strings.Builder
	log.WriteString("2026-11-11T10:00:00.0000000Z ##[group]Run go test ./...\n")
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&log, "2026-11-11T10:00:01.0000000Z line %d\n", i)
	}
	log.WriteString("2026-11-11T10:00:02.0000000Z ##[endgroup]\n2026-11-11T10:00:02.0000000Z ##[error]Process completed with exit code 1.\n")
	log.WriteString("2026-11-11T10:00:03.0000000Z Post job cleanup.\n2026-11-11T10:00:03.0000000Z Cleaning up orphan processes\n")
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 1, "fix: one", "alice"), "me")},
		Checks: map[int][]any{1: {ghtest.CheckRun("test", "FAILURE", true, 99), ghtest.CheckRun("lint", "", false, 98),
			ghtest.CheckRun("docs", "SKIPPED", false, 0), rerun(ghtest.CheckRun("docs", "FAILURE", false, 0), -time.Hour)}},
		JobLogs: map[int64]string{99: log.String()}, JobSteps: map[int64]string{99: "Run tests"}}
	co, _ := newCore(t, fake)
	refresh(t, co)
	det, err := co.Detail(t.Context(), "o/api#1")
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	for _, c := range det.Checks {
		states[c.Name] = c.State
	}
	if len(det.Checks) != 3 || states["test"] != "FAIL" || states["lint"] != "PENDING" || states["docs"] != "SKIPPED" || !det.Checks[0].Required || det.Checks[0].JobID != 99 {
		t.Fatalf("checks: %+v", det.Checks)
	}
	step, lines, err := co.CheckLog(t.Context(), "o/api#1", 99)
	if err != nil {
		t.Fatal(err)
	}
	if step != "Run tests" || len(lines) != 40 || lines[len(lines)-1] != "Process completed with exit code 1." || lines[0] != "line 22" {
		t.Fatalf("step %q, %d lines: %q ... %q", step, len(lines), lines[0], lines[len(lines)-1])
	}
}

// rerun moves a check run's start by d, e.g. to make it an older run.
func rerun(c map[string]any, d time.Duration) map[string]any {
	c["startedAt"] = c["startedAt"].(time.Time).Add(d)
	return c
}

// PostReply sends a drafted reply as you edited it, marks it sent and keeps
// the draft beside what you sent.
func TestPostReply(t *testing.T) {
	fake := &ghtest.GitHub{Threads: map[int][]gh.Thread{7: {{ID: "t1"}}}}
	co, st := newCore(t, fake)
	id, _ := st.StartRun("o/api#7", "abc", "claude", "", 0)
	_ = st.FinishRun(id, "s1", "fine", "", nil)
	_ = st.SaveReplies(id, []store.ThreadReply{{ThreadID: "t1", Path: "a.go", Line: 3, Body: "Thanks, looks right."}})
	if err := co.PostReply(t.Context(), id, "t1", "Thanks, the wrap helps."); err != nil {
		t.Fatal(err)
	}
	if !fake.Wrote("POST /repos/o/api/pulls/7/comments/107/replies") {
		t.Fatal("the reply wasn't sent")
	}
	if r, _ := st.Run(id); !r.Replies[0].Posted {
		t.Fatal("the draft isn't marked sent")
	}
	posts, _ := st.Posts(time.Time{})
	if len(posts) != 1 || posts[0].Draft.Comments[0].Body != "Thanks, looks right." || posts[0].Posted.Comments[0].Body != "Thanks, the wrap helps." {
		t.Fatalf("posts: %+v", posts)
	}
	if err := co.PostReply(t.Context(), id, "t9", "x"); err == nil {
		t.Fatal("a reply with no draft should fail")
	}
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// localRepo is a checkout of o/api on branch feat/x: one commit past main,
// a change not committed yet, and new files not added, one named like a
// git option.
func localRepo(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "api")
	_ = os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	gitIn(t, dir, "init", "--quiet", "--initial-branch=main")
	gitIn(t, dir, "remote", "add", "origin", "git@github.com:o/api.git")
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o644)
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "--quiet", "-m", "init")
	gitIn(t, dir, "checkout", "--quiet", "-b", "feat/x")
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644)
	gitIn(t, dir, "commit", "--quiet", "-am", "feat: add A")
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n\nfunc A() { panic(1) }\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "sub", "new file.go"), []byte("package sub\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "-p.txt"), []byte("dash\n"), 0o644)
	return dir
}

// A branch with nothing since it left the default branch, committed or not,
// has nothing to review: no agent runs and no local item appears. A new file
// is a change, which goes on to the agent (here an unconfigured one). Once
// the change is gone again, re-running the local review from prowl stops too.
func TestNothingToReview(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "api")
	_ = os.MkdirAll(dir, 0o755)
	gitIn(t, dir, "init", "--quiet", "--initial-branch=main")
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o644)
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "--quiet", "-m", "init")
	path := os.Getenv("PATH")
	co, _ := newCore(t, &ghtest.GitHub{})
	t.Setenv("PATH", path)
	if _, err := co.ReviewLocal(t.Context(), dir, "", true); !errors.Is(err, core.ErrNothingToReview) || !strings.Contains(err.Error(), "main has no changes since") {
		t.Fatalf("want nothing to review, got %v", err)
	}
	if _, ok := find(co.Inbox(), "local:api@main"); ok {
		t.Error("nothing to review should leave no local item")
	}
	_ = os.WriteFile(filepath.Join(dir, "b.go"), []byte("package a\n"), 0o644)
	if _, err := co.ReviewLocal(t.Context(), dir, "command", true); err == nil || errors.Is(err, core.ErrNothingToReview) {
		t.Fatal("a new file is a change to review")
	}
	_ = os.Remove(filepath.Join(dir, "b.go"))
	bin := t.TempDir()
	_ = os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\ncase \"$1\" in auth) echo '{\"loggedIn\":true}';; *) exit 1;; esac\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+path)
	if _, err := co.Review("local:api@main", ""); !errors.Is(err, core.ErrNothingToReview) {
		t.Fatalf("re-running an unchanged local review: %v", err)
	}
}

// A local review that prowl moves to the branch's PR while it runs comes
// back under the PR's key, with the agent's note, so prowl review prints
// its findings from there.
func TestLocalReviewMovedWhileRunning(t *testing.T) {
	dir := localRepo(t)
	path := os.Getenv("PATH")
	fake := &ghtest.GitHub{}
	co, st := newCore(t, fake)
	bin := t.TempDir()
	_ = os.WriteFile(filepath.Join(bin, "claude"), []byte(`#!/bin/sh
case "$1" in auth) echo '{"loggedIn":true}'; exit;; esac
cat > /dev/null
sleep 1
echo '{"type":"result","session_id":"s1","structured_output":{"summary":"Fine.","verdict":"comment","findings":[],"note":"Checked the tests.","points":[],"thread_replies":[],"guidelines_read":[],"skills_used":[]}}'
`), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+path)
	type result struct {
		key string
		err error
	}
	done := make(chan result, 1)
	go func() {
		key, err := co.ReviewLocal(t.Context(), dir, "", true)
		done <- result{key, err}
	}()
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if runs, _ := st.Runs("local:o/api@feat/x"); len(runs) == 1 {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("the local review never started")
		}
	}
	mine := ghtest.PR("api", 9, "feat: add A", "me")
	mine.HeadRefName = "feat/x"
	fake.PRs = []gh.PR{mine}
	refresh(t, co)
	r := <-done
	if r.err != nil || r.key != "o/api#9" {
		t.Fatalf("ReviewLocal: %q, %v", r.key, r.err)
	}
	if runs, _ := st.Runs(r.key); len(runs) != 1 || runs[0].Status != "done" {
		t.Fatalf("the PR should hold the finished review: %+v", runs)
	}
	notes, _ := st.Notes(r.key, "claude")
	if !slices.ContainsFunc(notes, func(n store.Note) bool { return n.Text == "Checked the tests." }) {
		t.Fatalf("the agent's note should follow the review to the PR: %+v", notes)
	}
}

// prowl review in a checkout reviews the branch in place, committed or not,
// and shows it under Mine as a local item with its own overview and diff.
// Once a PR of yours opens for the branch, the review moves to the PR (chat
// and revise need a new review there). From a git worktree it reviews that
// worktree's branch, and a local review whose branch is gone is forgotten.
func TestLocalReview(t *testing.T) {
	dir := localRepo(t)
	path := os.Getenv("PATH")
	fake := &ghtest.GitHub{}
	co, st := newCore(t, fake)
	bin := t.TempDir()
	_ = os.WriteFile(filepath.Join(bin, "claude"), []byte(`#!/bin/sh
case "$1 $2" in auth*) echo '{"loggedIn":true}'; exit;; "-p /usage") exit;; esac
d="$(dirname "$0")"
pwd >> "$d/dirs"
echo "$@" >> "$d/args"
cat >> "$d/prompts"
echo '{"type":"result","session_id":"s1","structured_output":{"summary":"A panics.","verdict":"request_changes","findings":[{"severity":"must-fix","path":"a.go","line":3,"title":"A panics","body":"Remove the panic.","rule":""}],"note":"","points":[],"thread_replies":[],"guidelines_read":[],"skills_used":[]}}'
`), 0o755)
	_ = os.WriteFile(filepath.Join(bin, "notify-send"), []byte("#!/bin/sh\n"), 0o755)
	_ = os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+path)
	if _, err := co.UpdateConfig(func(c *config.Config) error { c.Agent.RunImages = map[string]string{"*": "golang:1.27"}; return nil }); err != nil {
		t.Fatal(err)
	}

	key, err := co.ReviewLocal(t.Context(), filepath.Join(dir, "sub"), "", true)
	if err != nil {
		t.Fatal(err)
	}
	if key != "local:o/api@feat/x" {
		t.Fatalf("key %q", key)
	}
	if runs := co.Runs()[key]; len(runs) != 1 || runs[0].Status != "done" || len(runs[0].Findings) != 1 {
		t.Fatalf("runs: %+v", runs)
	}
	prompt := read(t, filepath.Join(bin, "prompts"))
	for _, want := range []string{"local changes on branch feat/x in o/api", "git diff ", "git status --short", "the `run` tool"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt is missing %q", want)
		}
	}
	if args := read(t, filepath.Join(bin, "args")); !strings.Contains(args, `"agent-tools","o/api"`) || !strings.Contains(args, `"--local"]`) {
		t.Errorf("a local review gets the run tool on your checkout, with its own cache: %s", args)
	}
	if strings.Contains(prompt, "Points raised") {
		t.Error("a local review has no points raised by others")
	}
	real, _ := filepath.EvalSymlinks(dir)
	if d := strings.TrimSpace(read(t, filepath.Join(bin, "dirs"))); !strings.HasPrefix(d, real) {
		t.Errorf("the agent ran in %q, not the checkout", d)
	}

	it, ok := find(co.Inbox(), key)
	if !ok || it.Bucket != core.Local || !it.Local() || it.Title != "feat: add A" {
		t.Fatalf("local item: %+v", it)
	}
	det, _ := co.Detail(t.Context(), key)
	for _, want := range []string{"feat/x", "feat: add A", "sub/new file.go"} {
		if !strings.Contains(det.Body, want) {
			t.Errorf("overview is missing %q", want)
		}
	}
	diff, _ := co.Diff(t.Context(), key, false)
	for _, want := range []string{"+func A() { panic(1) }", "sub/new file.go", "+package sub", "b/-p.txt"} {
		if !strings.Contains(diff, want) {
			t.Errorf("diff is missing %q", want)
		}
	}

	mine := ghtest.PR("api", 9, "feat: add A", "me")
	mine.HeadRefName = "feat/x"
	fake.PRs = []gh.PR{mine}
	if _, ok := find(refresh(t, co), key); ok {
		t.Fatal("once its PR is open, the local review should move to it")
	}
	runs := co.Runs()["o/api#9"]
	if len(runs) != 1 || runs[0].Origin != "local" || len(runs[0].Findings) != 1 {
		t.Fatalf("the PR should hold the local review: %+v", runs)
	}
	if _, err := co.Chat("o/api#9", "claude"); err == nil || !strings.Contains(err.Error(), "before the PR") {
		t.Fatalf("chat on a moved review: %v", err)
	}
	if _, err := co.Revise("o/api#9", "claude", "again"); err == nil || !strings.Contains(err.Error(), "before the PR") {
		t.Fatalf("revise on a moved review: %v", err)
	}

	wt := filepath.Join(t.TempDir(), "wt")
	gitIn(t, dir, "worktree", "add", "--quiet", "-b", "feat/y", wt)
	wtKey, err := co.ReviewLocal(t.Context(), wt, "", true)
	if err != nil || wtKey != "local:o/api@feat/y" {
		t.Fatalf("from a worktree: %q %v", wtKey, err)
	}
	gitIn(t, dir, "worktree", "remove", "--force", wt)
	gitIn(t, dir, "branch", "-D", "--quiet", "feat/y")
	if _, ok := find(refresh(t, co), wtKey); ok {
		t.Fatal("the local review outlived its branch")
	}
	if runs, _ := st.Runs(wtKey); len(runs) != 0 {
		t.Fatal("the gone branch's review history was kept")
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Once prowl watch holds the role, it checks the installed service, and
// remembers one prowl wrote for it, so it can bring it up to date after the
// next update that changes it.
func TestWatchingRefreshesService(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd is Linux only")
	}
	ui, st := newCore(t, &ghtest.GitHub{})
	ui.ReleaseRole()
	if _, err := ui.SetService(true); err == nil {
		t.Fatal("systemctl isn't on PATH, so installing should fail")
	}
	exe := core.LaunchPath()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "systemd", "user", "prowl-watch.service")
	unit, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.ServiceSum() != "" {
		t.Fatal("a failed install was remembered")
	}
	watch := core.New(config.Default(), nil, st)
	if err := watch.Watching(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(watch.StopWatching)
	if got, _ := os.ReadFile(path); string(got) != string(unit) || st.ServiceSum() != platform.ServiceSum(exe) {
		t.Fatalf("the up-to-date unit should be remembered as is:\n%s", got)
	}
}

// After a restart that starts a new process, as on Windows, the old prowl
// watch waits for the new one to say it runs. Its own record and one from
// before the restart don't count.
func TestStarted(t *testing.T) {
	co, st := newCore(t, &ghtest.GitHub{})
	at := time.Now()
	co.Restarting()
	quick := func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		return co.Started(ctx, at)
	}
	if quick() {
		t.Fatal("the old watcher's own record counted as the new one starting")
	}
	_ = st.SetWatcher(os.Getpid()+1, at.Add(-time.Minute))
	if quick() {
		t.Fatal("a record from before the restart counted")
	}
	time.AfterFunc(100*time.Millisecond, func() { _ = st.SetWatcher(os.Getpid()+1, time.Now()) })
	if !co.Started(t.Context(), at) {
		t.Fatal("the new watcher said it runs, but Started missed it")
	}
	co.Restarting()
	start := time.Now()
	if co.Started(t.Context(), time.Now().Add(-25*time.Second)) || time.Since(start) > time.Second {
		t.Fatal("Started should give up before the record from the restart goes stale")
	}
}

// A prowl watch restarting stops saying it runs, so its beat can't hide the
// new one's.
func TestRestartingStopsBeat(t *testing.T) {
	ui, st := newCore(t, &ghtest.GitHub{})
	ui.ReleaseRole()
	watch := core.New(config.Default(), nil, st)
	if err := watch.Watching(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	watch.Restarting()
	_ = st.SetWatcher(os.Getpid()+1, time.Now())
	watch.BeatDue()
	watch.TakeRole()
	if pid, _ := st.Watcher(); pid != os.Getpid()+1 {
		t.Fatalf("the restarting watcher wrote over the new one's record: %d", pid)
	}
}

// One prowl has the role. A UI hands it to a prowl watch that starts,
// between syncs, and doesn't take it back while the watcher runs. A watcher
// restarting into an update keeps its claim; one that stopped, or stopped
// saying it runs, gives it up.
func TestRole(t *testing.T) {
	ui, st := newCore(t, &ghtest.GitHub{})
	watch := core.New(config.Default(), nil, st)
	waited := make(chan error)
	told := false
	go func() { waited <- watch.Watching(t.Context(), func() { told = true }) }()
	time.Sleep(200 * time.Millisecond)
	if !ui.WatchRunning() {
		t.Fatal("a waiting prowl watch should count as running")
	}
	if ui.TakeRole() {
		t.Fatal("the UI kept the role while prowl watch waits for it")
	}
	if err := <-waited; err != nil || !told {
		t.Fatalf("prowl watch should have waited, then taken the role: %v", err)
	}
	if ui.TakeRole() {
		t.Fatal("the UI took the role back from prowl watch")
	}

	watch.Restarting()
	if !ui.WatchRunning() || ui.TakeRole() {
		t.Fatal("the UI took the role while prowl watch restarts")
	}
	if err := watch.Watching(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	watch.StopWatching()
	if ui.WatchRunning() || !ui.TakeRole() {
		t.Fatal("the UI should take the role once prowl watch stops")
	}
	ui.ReleaseRole()
	_ = st.SetWatcher(os.Getpid(), time.Now().Add(-time.Minute))
	if ui.WatchRunning() || !ui.TakeRole() {
		t.Fatal("a prowl watch that stopped saying it runs shouldn't count")
	}
}

// Only the prowl with the role syncs for everyone: it saves the inbox and
// measures changes from the stored snapshot, so a UI's sync or prowl list
// never uses a change up before it is notified. Another prowl fetches for
// its own screen, then takes up the inbox the one with the role saves.
func TestOnlyTheRoleSyncsForEveryone(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 1, "fix: one", "alice"), "me")}}
	holder, st := newCore(t, fake)
	refresh(t, holder)
	c, _ := fake.Client()
	other := core.New(config.Default(), c, st)
	if other.TakeRole() {
		t.Fatal("a second prowl took the role")
	}
	saved := st.InboxAt()
	fake.PRs = append(fake.PRs, ghtest.Requested(ghtest.PR("api", 2, "fix: two", "alice"), "me"))
	if changes, _ := other.Refresh(t.Context()); len(changes) != 0 {
		t.Fatalf("a prowl without the role took changes: %v", changes)
	}
	if _, ok := find(other.Inbox(), "o/api#2"); !ok {
		t.Fatal("a prowl without the role should still fetch for its screen")
	}
	if !st.InboxAt().Equal(saved) {
		t.Fatal("a prowl without the role saved the inbox")
	}

	time.Sleep(1100 * time.Millisecond)
	fake.PRs = append(fake.PRs, ghtest.Requested(ghtest.PR("api", 3, "fix: three", "alice"), "me"))
	changes, _ := holder.Refresh(t.Context())
	if len(changes) != 2 {
		t.Fatalf("the prowl with the role should see both new PRs: %v", changes)
	}
	time.Sleep(1100 * time.Millisecond)
	if !other.Follow(t.Context()) {
		t.Fatal("the other prowl didn't take up the saved inbox")
	}
	if _, ok := find(other.Inbox(), "o/api#3"); !ok {
		t.Fatal("the saved inbox is missing the PR the role's sync found")
	}
	if other.Follow(t.Context()) {
		t.Fatal("the same saved inbox was taken up twice")
	}
}

// Run takes the role before it returns, so a UI's first sync is already the
// one everyone sees, not one for its screen alone.
func TestRunTakesRoleFirst(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 1, "fix: one", "alice"), "me")}}
	first, st := newCore(t, fake)
	first.ReleaseRole()
	c, _ := fake.Client()
	ui := core.New(config.Default(), c, st)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	ui.Run(ctx)
	refresh(t, ui)
	if st.InboxAt().IsZero() {
		t.Fatal("the first sync after Run wasn't the one with the role")
	}
}

// A prowl whose Run has ended gives the role up though it lives on, as a
// TUI does on Windows while the one it reopened as runs.
func TestRunEndGivesRoleUp(t *testing.T) {
	first, st := newCore(t, &ghtest.GitHub{})
	ctx, stop := context.WithCancel(t.Context())
	first.Run(ctx)
	next := core.New(config.Default(), nil, st)
	if next.TakeRole() {
		t.Fatal("the role was free while the first prowl's Run ran")
	}
	stop()
	for start := time.Now(); !next.TakeRole(); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 2*time.Second {
			t.Fatal("the role stayed with a prowl whose Run ended")
		}
	}
	next.ReleaseRole()
}

// A peeked repo's PRs show beside the inbox, but are never saved with it
// or notified.
func TestPeekStaysOnScreen(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 1, "fix: one", "alice"), "me")},
		Others: []gh.PR{ghtest.PR("web", 9, "feat: elsewhere", "bob")}}
	co, st := newCore(t, fake)
	refresh(t, co)
	co.PeekRepo("o/web")
	changes, err := co.Refresh(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := find(co.Inbox(), "o/web#9"); !ok {
		t.Fatal("the peeked PR isn't in the inbox")
	}
	if slices.ContainsFunc(changes, func(p core.PR) bool { return p.Key == "o/web#9" }) {
		t.Fatal("a peeked PR was notified")
	}
	other := core.New(config.Default(), nil, st)
	if _, ok := find(other.Inbox(), "o/web#9"); ok {
		t.Fatal("a peeked PR was saved with the inbox")
	}
	co.Unpeek()
	if _, ok := find(refresh(t, co), "o/web#9"); ok {
		t.Fatal("the peeked PR outlived the peek")
	}
}

// An agent draft carries the draft replies you kept; submitting it posts
// the review, then sends each one in its thread. One you left out stays.
func TestDraftWithReplies(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")},
		Threads: map[int][]gh.Thread{7: {{ID: "t1"}, {ID: "t2"}}}}
	_, st := newCore(t, fake)
	id, _ := st.StartRun("o/api#7", "abc1234", "claude", "", 0)
	_ = st.FinishRun(id, "s1", "fine", "", nil)
	_ = st.SaveReplies(id, []store.ThreadReply{
		{ThreadID: "t1", Path: "a.go", Line: 3, To: "alice", Body: "Thanks."},
		{ThreadID: "t2", Path: "b.go", Line: 9, To: "alice", Body: "Not this one."}})
	c, _ := fake.Client()
	co := core.New(config.Default(), c, st)
	refresh(t, co)
	if err := co.SetReplyExcluded(id, "t2", true); err != nil {
		t.Fatal(err)
	}
	d, err := co.AgentDraft("o/api#7", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Replies) != 1 || d.Replies[0].ThreadID != "t1" {
		t.Fatalf("draft replies: %+v", d.Replies)
	}
	if _, err := co.Submit(t.Context(), "o/api#7", d); err != nil {
		t.Fatal(err)
	}
	if !fake.Wrote("POST /repos/o/api/pulls/7/reviews") || !fake.Wrote("POST /repos/o/api/pulls/7/comments/107/replies") {
		t.Fatal("the review and its reply weren't both sent")
	}
	r, _ := st.Run(id)
	if !r.Replies[0].Posted || r.Replies[1].Posted || !r.Replies[1].Excluded || r.Unsent() != 0 {
		t.Fatalf("replies after submit: %+v", r.Replies)
	}
}

// Each pending comment stays on the commit it was written on, through
// edits. Submitting comments from before and after a push posts one review
// per commit, the earlier first, so every comment lands on its own line. A
// failed review can't be revised.
func TestPendingCommitAndFailedRevise(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")}}
	co, st := newCore(t, fake)
	refresh(t, co)
	co.SetPending("o/api#7", []core.DraftComment{{Path: "a.go", Line: 1, Side: "RIGHT", Body: "one"}})
	fake.PRs[0].HeadRefOid = "def5678"
	refresh(t, co)
	co.SetPending("o/api#7", []core.DraftComment{{Path: "a.go", Line: 1, Side: "RIGHT", Body: "one, edited"}, {Path: "a.go", Line: 9, Side: "RIGHT", Body: "two"}})
	d := co.Draft("o/api#7", "APPROVE")
	if d.Comments[0].Commit != "abc1234" || d.Comments[1].Commit != "def5678" {
		t.Fatalf("commits: %q %q", d.Comments[0].Commit, d.Comments[1].Commit)
	}
	if _, err := co.Submit(t.Context(), "o/api#7", d); err != nil {
		t.Fatal(err)
	}
	rv := fake.Reviews()
	if len(rv) != 2 || rv[0]["commit_id"] != "abc1234" || rv[0]["event"] != "COMMENT" || rv[1]["commit_id"] != "def5678" || rv[1]["event"] != "APPROVE" {
		t.Fatalf("reviews: %v", rv)
	}
	if c := rv[0]["comments"].([]any); len(c) != 1 || c[0].(map[string]any)["body"] != "one, edited" {
		t.Fatalf("the earlier review's comments: %v", rv[0]["comments"])
	}

	id, _ := st.StartRun("o/api#7", "abc1234", "claude", "", 0)
	_ = st.FailRun(id, "boom")
	c, _ := fake.Client()
	co = core.New(config.Default(), c, st)
	refresh(t, co)
	fakeClaude(t)
	if _, err := co.Revise("o/api#7", "claude", "again"); err == nil || !strings.Contains(err.Error(), "nothing to revise") {
		t.Fatalf("revising a failed review: %v", err)
	}
}

// When the review after an earlier-commit one fails, the comments that went
// out aren't pending any more, so posting again doesn't send them twice.
// With no comment on the latest commit, the newest comments carry the
// review instead of an empty one.
func TestSplitReviewRetryAndNoEmptyReview(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")},
		RejectReview: map[int]bool{2: true}}
	co, _ := newCore(t, fake)
	refresh(t, co)
	co.SetPending("o/api#7", []core.DraftComment{{Path: "a.go", Line: 1, Side: "RIGHT", Body: "on A"}})
	fake.PRs[0].HeadRefOid = "bbb2222"
	refresh(t, co)
	co.SetPending("o/api#7", append(co.Pending("o/api#7"), core.DraftComment{Path: "a.go", Line: 5, Side: "RIGHT", Body: "on B"}))
	fake.PRs[0].HeadRefOid = "ccc3333"
	refresh(t, co)

	if sent, err := co.Submit(t.Context(), "o/api#7", co.Draft("o/api#7", "COMMENT")); err == nil || sent.Review {
		t.Fatalf("the second review should fail and not count as sent: %+v %v", sent, err)
	}
	if p := co.Pending("o/api#7"); len(p) != 1 || p[0].Body != "on B" {
		t.Fatalf("pending after the failure: %+v", p)
	}
	if _, err := co.Submit(t.Context(), "o/api#7", co.Draft("o/api#7", "COMMENT")); err != nil {
		t.Fatal(err)
	}
	rv := fake.Reviews()
	if len(rv) != 2 || rv[0]["commit_id"] != "abc1234" || rv[1]["commit_id"] != "bbb2222" || len(rv[1]["comments"].([]any)) != 1 {
		t.Fatalf("reviews: %v", rv)
	}
}

// A review that failed to post reopens with its text when you post the same
// event again, and never as a different one: an approval doesn't come back
// as a change request.
func TestUnsentReopensForItsEvent(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")},
		RejectReview: map[int]bool{1: true}}
	co, _ := newCore(t, fake)
	refresh(t, co)
	d := co.Draft("o/api#7", "APPROVE")
	d.Body = "Ship it."
	if _, err := co.Submit(t.Context(), "o/api#7", d); err == nil {
		t.Fatal("the first review should fail")
	}
	if d := co.Draft("o/api#7", "REQUEST_CHANGES"); d.Body != "" || d.Reopened {
		t.Fatalf("a change request reopened the approval: %+v", d)
	}
	if d := co.Draft("o/api#7", "APPROVE"); d.Body != "Ship it." || !d.Reopened {
		t.Fatalf("the approval didn't reopen: %+v", d)
	}
}

// A draft emptied down to its replies sends the replies and no review, says
// it posted, and leaves the agent's review unposted.
func TestRepliesOnly(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")},
		Threads: map[int][]gh.Thread{7: {{ID: "t1"}}}}
	_, st := newCore(t, fake)
	id, _ := st.StartRun("o/api#7", "abc1234", "claude", "", 0)
	_ = st.FinishRun(id, "s1", "", "", nil)
	_ = st.SaveReplies(id, []store.ThreadReply{{ThreadID: "t1", Path: "a.go", Line: 3, Body: "Thanks."}})
	c, _ := fake.Client()
	co := core.New(config.Default(), c, st)
	refresh(t, co)
	d, err := co.AgentDraft("o/api#7", "")
	if err != nil {
		t.Fatal(err)
	}
	d.Body = ""
	sent, err := co.Submit(t.Context(), "o/api#7", d)
	if err != nil || !sent.Review || sent.URL != "" {
		t.Fatalf("submitted %+v, %v", sent, err)
	}
	if len(fake.Reviews()) != 0 || !fake.Wrote("POST /repos/o/api/pulls/7/comments/107/replies") {
		t.Fatal("want the reply and no review")
	}
	if r, _ := st.Run(id); r.Status != "done" || !r.Replies[0].Posted {
		t.Fatalf("run %s, replies %+v", r.Status, r.Replies)
	}
}

// Closing posts the text as a plain comment, then closes the PR; with
// inline comments it posts them as a comment review first. A draft can be
// made ready again.
func TestCloseAndDraft(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me"),
		ghtest.Requested(ghtest.PR("api", 8, "feat: wip", "alice"), "me")}}
	co, _ := newCore(t, fake)
	refresh(t, co)
	if _, err := co.Submit(t.Context(), "o/api#7", core.Draft{Event: "CLOSE", Body: "Superseded by #9."}); err != nil {
		t.Fatal(err)
	}
	if !fake.Wrote("mutation addComment") || !fake.Wrote("mutation closePullRequest") || len(fake.Reviews()) != 0 {
		t.Fatalf("close: comment and close, no review; reviews %v", fake.Reviews())
	}
	d := core.Draft{Event: "DRAFT", Body: "Not ready yet.", Comments: []core.DraftComment{{Path: "a.go", Line: 1, Side: "RIGHT", Body: "missing test"}}}
	if _, err := co.Submit(t.Context(), "o/api#8", d); err != nil {
		t.Fatal(err)
	}
	if rv := fake.Reviews(); len(rv) != 1 || rv[0]["event"] != "COMMENT" || !fake.Wrote("mutation convertPullRequestToDraft") {
		t.Fatalf("draft with comments: %v", rv)
	}
	if err := co.MarkReady(t.Context(), "o/api#8"); err != nil || !fake.Wrote("mutation markPullRequestReadyForReview") {
		t.Fatalf("ready for review: %v", err)
	}
}

// A note is a plain comment in the conversation: no review, and your
// pending inline comments stay pending. Asking for reviews takes logins
// and org/team names.
func TestNoteAndRequestReviews(t *testing.T) {
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")}}
	co, _ := newCore(t, fake)
	refresh(t, co)
	co.SetPending("o/api#7", []core.DraftComment{{Path: "a.go", Line: 1, Side: "RIGHT", Body: "later"}})
	if _, err := co.Submit(t.Context(), "o/api#7", core.Draft{Event: "NOTE", Body: "Is this still needed?"}); err != nil {
		t.Fatal(err)
	}
	if !fake.Wrote("mutation addComment") || len(fake.Reviews()) != 0 || len(co.Pending("o/api#7")) != 1 {
		t.Fatalf("note: reviews %v, pending %v", fake.Reviews(), co.Pending("o/api#7"))
	}
	if err := co.RequestReviews(t.Context(), "o/api#7", []string{"@bob", " o/backend "}); err != nil {
		t.Fatal(err)
	}
	if !fake.Wrote("POST /repos/o/api/pulls/7/requested_reviewers") {
		t.Fatal("no review request sent")
	}
	if err := co.RequestReviews(t.Context(), "o/api#7", []string{" ", ""}); err == nil {
		t.Fatal("asking nobody should fail")
	}
}

// A change request someone dismissed, then asked you again, is a re-review:
// the dismissal event says what the review was, and it wasn't an approval.
func TestDismissedChangeRequest(t *testing.T) {
	pr := ghtest.Requested(ghtest.PR("api", 7, "fix: crash", "alice"), "me")
	at := time.Now().Add(-time.Hour)
	var ti gh.Event
	_ = json.Unmarshal([]byte(`{"__typename":"ReviewDismissedEvent","previousReviewState":"CHANGES_REQUESTED","review":{"id":"r1"}}`), &ti)
	pr.Reviews.Nodes = []gh.Review{{ID: "r1", Author: &gh.Actor{Login: "me"}, State: "DISMISSED", SubmittedAt: at}}
	pr.TimelineItems.Nodes = []gh.Event{ti}
	co, _ := newCore(t, &ghtest.GitHub{PRs: []gh.PR{pr}})
	it, ok := find(refresh(t, co), "o/api#7")
	if !ok || it.Bucket != core.ReReview || it.Reason != "re-requested" {
		t.Fatalf("dismissed change request: %v %q", it.Bucket, it.Reason)
	}
}

// Someone dismisses your approval without a push. A review you left before
// the dismissal doesn't answer it; one after it does, and the PR waits on the
// author.
func TestDismissedApprovalReviewedAfter(t *testing.T) {
	approved := time.Now().Add(-3 * time.Hour)
	commented, dismissed := approved.Add(time.Hour), approved.Add(2*time.Hour)
	pr := ghtest.PR("api", 7, "fix: crash", "alice")
	ti := gh.Event{Typename: "ReviewDismissedEvent", CreatedAt: dismissed, PreviousReviewState: "APPROVED", Review: &struct {
		ID string `json:"id"`
	}{ID: "r1"}}
	pr.TimelineItems.Nodes = []gh.Event{ti}
	pr.Reviews.Nodes = []gh.Review{
		{ID: "r1", Author: &gh.Actor{Login: "me"}, State: "DISMISSED", SubmittedAt: approved},
		{ID: "r2", Author: &gh.Actor{Login: "me"}, State: "COMMENTED", SubmittedAt: commented, Body: "one nit"},
	}
	fake := &ghtest.GitHub{PRs: []gh.PR{pr}}
	co, _ := newCore(t, fake)
	if it, ok := find(refresh(t, co), "o/api#7"); !ok || it.Bucket != core.ReApprove {
		t.Fatalf("review before the dismissal: %v %q", it.Bucket, it.Reason)
	}
	fake.PRs[0].Reviews.Nodes[1].SubmittedAt = dismissed.Add(time.Minute)
	if it, ok := find(refresh(t, co), "o/api#7"); !ok || it.Bucket != core.WaitingOnAuthor {
		t.Fatalf("review after the dismissal: %v %q", it.Bucket, it.Reason)
	}
}

// Each PR carries why it's in its bucket as a code, beside the wording.
func TestWhy(t *testing.T) {
	mine := ghtest.PR("api", 2, "feat: mine", "me")
	fake := &ghtest.GitHub{PRs: []gh.PR{ghtest.Requested(ghtest.PR("api", 1, "fix: one", "alice"), "me"), mine}}
	co, _ := newCore(t, fake)
	in := refresh(t, co)
	why := map[string]core.Why{}
	for _, p := range in.Items {
		why[p.Key] = p.Why
	}
	if why["o/api#1"] != core.WhyReviewRequested || why["o/api#2"] != core.WhyAwaitingReviewers {
		t.Fatalf("why = %v", why)
	}
}

// ReviewsOf reads one PR's reviews newest first; Current keeps each
// reviewer's newest, and Latest finds one reviewer's.
func TestReviewsOf(t *testing.T) {
	_, st := newCore(t, &ghtest.GitHub{})
	a, _ := st.StartRun("o/r#1", "h1", "claude", "", 0)
	_ = st.FinishRun(a, "s1", "first", "", nil)
	b, _ := st.StartRun("o/r#1", "h2", "codex", "", 0)
	c, _ := st.StartRun("o/r#1", "h2", "claude", "", 0)
	_ = st.AddNote("o/r#1", "codex", "you", "hi")
	reviews, notes, err := core.ReviewsOf(st, "o/r#1")
	if err != nil || len(reviews) != 3 || reviews[0].ID != c {
		t.Fatalf("reviews = %d, %v", len(reviews), err)
	}
	if cur := core.Current(reviews); len(cur) != 2 || cur[0].ID != c || cur[1].ID != b {
		t.Fatalf("current = %+v", cur)
	}
	if core.Latest(reviews, "claude").ID != c {
		t.Fatal("the latest claude review should be the newest")
	}
	if len(notes["codex"]) != 1 || len(notes["claude"]) != 0 {
		t.Fatalf("notes = %v", notes)
	}
}

// Dismissing a finding leaves it out of every current review that raised
// it, records why where you and the next review see it, and numbers findings
// as prowl findings does. Only you can dismiss a must-fix.
func TestDismiss(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key := "local:o/api@feat/x"
	claude, _ := st.StartRun(key, "abc", "claude", "", 0)
	_ = st.FinishRun(claude, "s1", "", "", []store.Finding{
		{Severity: "must-fix", Path: "a.go", Line: 3, Title: "A panics"},
		{Severity: "should-fix", Title: "Two unrelated features"},
	})
	codex, _ := st.StartRun(key, "abc", "codex", "", 0)
	_ = st.FinishRun(codex, "s2", "", "", []store.Finding{{Severity: "nit", Title: "Two unrelated features"}})

	number := func(title string) int {
		reviews, _, _ := core.ReviewsOf(st, key)
		return slices.IndexFunc(core.Combine(core.Current(reviews), true), func(f core.Finding) bool { return f.Title == title }) + 1
	}
	panics, unrelated := number("A panics"), number("Two unrelated features")
	if _, err := core.Dismiss(st, key, 3, "one change", false); err == nil {
		t.Fatal("dismissed a finding that doesn't exist")
	}
	if _, err := core.Dismiss(st, key, panics, "it can't panic", false); err == nil || !strings.Contains(err.Error(), "only the user") {
		t.Fatalf("your agent dismissed a must-fix: %v", err)
	}
	f, err := core.Dismiss(st, key, unrelated, "the user decided to keep them together", false)
	if err != nil || f.Title != "Two unrelated features" {
		t.Fatalf("dismiss: %+v, %v", f, err)
	}
	for _, id := range []int64{claude, codex} {
		r, _ := st.Run(id)
		f := r.Findings[len(r.Findings)-1]
		if !f.Excluded || f.Dismissed != "the user decided to keep them together" {
			t.Errorf("%s: %+v", r.Agent, f)
		}
	}
	if r, _ := st.Run(claude); r.Findings[0].Excluded {
		t.Error("dismissed the must-fix too")
	}
	notes, _ := st.Notes(key, "codex")
	if !slices.ContainsFunc(notes, func(n store.Note) bool {
		return n.Text == `your agent dismissed "Two unrelated features": the user decided to keep them together`
	}) {
		t.Errorf("no note: %+v", notes)
	}
	if n := number("A panics"); n != panics {
		t.Errorf("dismissing finding %d renumbered finding %d to %d", unrelated, panics, n)
	}
	if _, err := core.Dismiss(st, key, unrelated, "again", false); err == nil {
		t.Error("dismissed a finding twice")
	}
	if _, err := core.Dismiss(st, key, panics, "it can't panic", true); err != nil {
		t.Fatalf("you dismissing a must-fix: %v", err)
	}
	if notes, _ := st.Notes(key, "claude"); !strings.HasPrefix(notes[len(notes)-1].Text, "you dismissed") {
		t.Errorf("not noted as yours: %+v", notes)
	}
}

// Including a dismissed finding again in prowl undoes the dismissal, in
// every reviewer's copy, so the next review may raise it.
func TestIncludeUndoesDismiss(t *testing.T) {
	_, st := newCore(t, &ghtest.GitHub{})
	id, _ := st.StartRun("o/api#1", "abc", "claude", "", 0)
	_ = st.FinishRun(id, "s1", "", "", []store.Finding{{Severity: "nit", Title: "b"}})
	if _, err := core.Dismiss(st, "o/api#1", 1, "not worth it", false); err != nil {
		t.Fatal(err)
	}
	co := core.New(config.Default(), mustClient(t), st)
	if err := co.SetExcluded(id, 0, false); err != nil {
		t.Fatal(err)
	}
	if r, _ := st.Run(id); r.Findings[0].Excluded || r.Findings[0].Dismissed != "" {
		t.Fatalf("after including it again: %+v", r.Findings[0])
	}

	codex, _ := st.StartRun("o/api#1", "abc", "codex", "", 0)
	_ = st.FinishRun(codex, "s2", "", "", []store.Finding{{Severity: "should-fix", Title: "b"}, {Severity: "nit", Title: "c", Excluded: true, Dismissed: "not worth it"}})
	if _, err := core.Dismiss(st, "o/api#1", 1, "kept on purpose", false); err != nil {
		t.Fatal(err)
	}
	co = core.New(config.Default(), mustClient(t), st)
	if err := co.SetExcluded(id, 0, false); err != nil {
		t.Fatal(err)
	}
	r, _ := st.Run(codex)
	if r.Findings[0].Excluded || r.Findings[0].Dismissed != "" {
		t.Errorf("another reviewer's copy is still dismissed: %+v", r.Findings[0])
	}
	if !r.Findings[1].Excluded {
		t.Errorf("included an unrelated dismissal: %+v", r.Findings[1])
	}
}

// A finding one reviewer left out and another raised is still live: it is
// listed, keeps its number, and has the live reviewer's severity.
func TestCombineKeepsLiveFinding(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	key := "local:o/api@feat/x"
	claude, _ := st.StartRun(key, "abc", "claude", "", 0)
	_ = st.FinishRun(claude, "s1", "", "", []store.Finding{{Severity: "must-fix", Path: "a.go", Line: 10, Title: "A panics"}})
	codex, _ := st.StartRun(key, "abc", "codex", "", 0)
	_ = st.FinishRun(codex, "s2", "", "", []store.Finding{{Severity: "nit", Path: "a.go", Line: 11, Title: "Odd name", Excluded: true}})
	reviews, _, _ := core.ReviewsOf(st, key)
	all := core.Combine(core.Current(reviews), true)
	if len(all) != 1 || all[0].Excluded || all[0].Severity != "must-fix" || all[0].Title != "A panics" {
		t.Fatalf("combined: %+v", all)
	}
	if _, err := core.Dismiss(st, key, 1, "it can't panic", true); err != nil {
		t.Fatalf("the live finding should be dismissable: %v", err)
	}
}

// Including a dismissed finding again undoes the dismissal of what Dismiss
// left out with it, and only that: a nearby finding dismissed on its own
// with the same reason stays dismissed.
func TestIncludeUndoesOnlyItsDismissal(t *testing.T) {
	_, st := newCore(t, &ghtest.GitHub{})
	key := "o/api#1"
	var ids []int64
	for _, c := range []struct {
		agent string
		line  int
	}{{"claude", 13}, {"gemini", 7}, {"codex", 10}} {
		agent := c.agent
		id, _ := st.StartRun(key, "abc", agent, "", 0)
		findings := []store.Finding{{Severity: "nit", Path: "a.go", Line: c.line, Title: "t"}}
		if agent == "claude" {
			findings = append(findings, store.Finding{Severity: "nit", Path: "a.go", Line: 30, Title: "u"}, store.Finding{Severity: "nit", Path: "a.go", Line: 32, Title: "v"})
		}
		_ = st.FinishRun(id, "s", "", "", findings)
		ids = append(ids, id)
	}
	for _, title := range []string{"t", "u", "v"} {
		reviews, _, _ := core.ReviewsOf(st, key)
		n := slices.IndexFunc(core.Combine(core.Current(reviews), true), func(f core.Finding) bool { return f.Title == title && !f.Excluded }) + 1
		if _, err := core.Dismiss(st, key, n, "intended", false); err != nil {
			t.Fatalf("dismiss %s: %v", title, err)
		}
	}
	co := core.New(config.Default(), mustClient(t), st)
	if err := co.SetExcluded(ids[0], 0, false); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if r, _ := st.Run(id); r.Findings[0].Excluded {
			t.Errorf("%s's copy at line %d is still dismissed", r.Agent, r.Findings[0].Line)
		}
	}
	if err := co.SetExcluded(ids[0], 1, false); err != nil {
		t.Fatal(err)
	}
	if r, _ := st.Run(ids[0]); r.Findings[1].Excluded || !r.Findings[2].Excluded {
		t.Errorf("including u should leave v, dismissed on its own, out: %+v", r.Findings)
	}
}

// Including a copy again undoes the whole dismissal even when another
// reviewer's nearby copy was left out by hand before, which changes how the
// left-out copies group.
func TestIncludeUndoesDismissalBesideOneLeftOut(t *testing.T) {
	_, st := newCore(t, &ghtest.GitHub{})
	key := "o/api#1"
	ids := map[string]int64{}
	for _, c := range []struct {
		agent    string
		line     int
		excluded bool
	}{{"claude", 15, false}, {"gemini", 13, false}, {"codex", 10, true}} {
		id, _ := st.StartRun(key, "abc", c.agent, "", 0)
		_ = st.FinishRun(id, "s", "", "", []store.Finding{{Severity: "nit", Path: "a.go", Line: c.line, Title: "t", Excluded: c.excluded}})
		ids[c.agent] = id
	}
	if _, err := core.Dismiss(st, key, 1, "intended", false); err != nil {
		t.Fatal(err)
	}
	co := core.New(config.Default(), mustClient(t), st)
	if err := co.SetExcluded(ids["gemini"], 0, false); err != nil {
		t.Fatal(err)
	}
	if r, _ := st.Run(ids["claude"]); r.Findings[0].Excluded || r.Findings[0].Dismissed != "" {
		t.Errorf("claude's copy is still dismissed: %+v", r.Findings[0])
	}
	if r, _ := st.Run(ids["codex"]); !r.Findings[0].Excluded {
		t.Errorf("included codex's copy, which you left out by hand: %+v", r.Findings[0])
	}
}

// With the main reviewer posted, CombinedPost takes the newest review not
// posted yet, whatever order the reviews come in, and leaves out findings
// already posted.
func TestCombinedPostPicksNewest(t *testing.T) {
	claude := &core.Review{ID: 1, Agent: "claude", Status: core.ReviewPosted, HeadOid: "aaa"}
	codex := &core.Review{ID: 2, Agent: "codex", Status: core.ReviewDone, HeadOid: "aaa"}
	gemini := &core.Review{ID: 3, Agent: "gemini", Status: core.ReviewDone, HeadOid: "bbb",
		Findings: []core.Finding{{Title: "sent", Posted: true}, {Title: "left"}}}
	for _, order := range [][]*core.Review{{gemini, codex, claude}, {claude, codex, gemini}} {
		summary, toPost := core.CombinedPost(order, "claude")
		if summary != gemini || len(toPost) != 1 || len(toPost[0].Findings) != 1 || toPost[0].Findings[0].Title != "left" {
			t.Fatalf("order %v: summary %+v, to post %+v", order, summary, toPost)
		}
	}
}
