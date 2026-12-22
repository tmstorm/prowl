package tui_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/tmstorm/prowl/internal/agent"
	"github.com/tmstorm/prowl/internal/config"
	"github.com/tmstorm/prowl/internal/gh"
	"github.com/tmstorm/prowl/internal/ghtest"
	"github.com/tmstorm/prowl/internal/store"
)

func withComment(n int, who, body string) *fakeGitHub {
	f := &fakeGitHub{PRs: []gh.PR{needsReview("api", n, "fix: crash")}, Bodies: map[int]string{n: "the description"},
		Comments: map[int][]gh.Comment{n: {{ID: "c1", Author: &gh.Actor{Login: who}, CreatedAt: time.Now().Add(-48 * time.Hour), Body: body}}}}
	return f
}

// za toggles an activity item both ways, and so does a click on its head.
func TestFoldActivity(t *testing.T) {
	a := newApp(t, withComment(1, "bob", "first paragraph\n\nsecond paragraph"))
	a.keys("enter")
	a.want("second paragraph")
	a.search("commented")
	a.keys("z", "a")
	a.wantNot("second paragraph")
	a.keys("z", "a")
	a.want("second paragraph")
	a.click("▾ bob")
	a.wantNot("second paragraph")
}

// Scrolling through a long description survives a sync.
func TestCursorSurvivesSync(t *testing.T) {
	var body strings.Builder
	for i := 0; i < 40; i++ {
		body.WriteString("- bullet number " + strings.Repeat("x", i%7) + "\n")
	}
	f := &fakeGitHub{PRs: []gh.PR{needsReview("api", 1, "fix: one")}, Bodies: map[int]string{1: body.String()}}
	a := newApp(t, f)
	a.keys("enter")
	for i := 0; i < 20; i++ {
		a.keys("j")
	}
	before := a.cursor()
	a.refresh()
	if got := a.cursor(); got != before {
		t.Fatalf("a sync moved the cursor from %q to %q", before, got)
	}
}

// A sync that shows the PR changed refetches it, so the pane shows the change.
func TestSyncRefetchesChangedPR(t *testing.T) {
	f := &fakeGitHub{PRs: []gh.PR{needsReview("api", 1, "fix: one")}, Bodies: map[int]string{1: "old description"}}
	a := newApp(t, f)
	a.keys("enter")
	a.want("old description")
	f.Bodies[1] = "new description"
	f.PRs[0].UpdatedAt = time.Now()
	a.refresh()
	a.want("new description")
}

// The diff side by side: a removed line and the line replacing it share a
// row. A removed line starting with "--" stays a removed line.
func TestSplitDiff(t *testing.T) {
	diff := "diff --git a/q.sql b/q.sql\n--- a/q.sql\n+++ b/q.sql\n@@ -1,4 +1,3 @@\n ctx\n-old one\n+new one\n--- old note\n tail\n"
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 1, "fix: one")}, Diffs: map[int]string{1: diff}})
	a.keys("enter", "3")
	a.want("- -- old note", "+ new one")
	a.keys("s")
	t.Cleanup(func() { a.keys("s") })
	for _, l := range a.lines() {
		if strings.Contains(l, "old one") && strings.Contains(l, "new one") {
			return
		}
	}
	t.Fatalf("no row pairs old one with new one:\n%s", a.screen())
}

// In the split diff, search finds text on either side of a row that pairs a
// removed line with an added one, on the row where it is, but no match runs
// from one side into the other.
func TestSearchSplitDiffSides(t *testing.T) {
	var words []string
	for i := range 60 {
		words = append(words, fmt.Sprintf("word%02d", i))
	}
	diff := "diff --git a/a.md b/a.md\n--- a/a.md\n+++ b/a.md\n@@ -1,2 +1,2 @@\n ctx\n-old giraffe\n+" + strings.Join(words, " ") + "\n"
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 1, "fix: one")}, Diffs: map[int]string{1: diff}})
	a.keys("enter", "3", "s")
	t.Cleanup(func() { a.keys("s") })
	for _, word := range []string{"word58", "giraffe", "word00"} {
		a.search(word)
		if c := a.cursor(); !strings.Contains(c, word) {
			t.Errorf("searching for %q put the cursor on %q", word, c)
		}
	}
	row := strings.Fields(strings.Trim(a.cursor(), " │"))
	last := slices.Index(words, row[len(row)-1])
	across := words[last] + " " + words[last+1]
	a.search("ctx")
	a.search(across)
	a.wantNot("pattern not found")
	if c := a.cursor(); !strings.Contains(c, words[last]) {
		t.Errorf("searching for %q, which wraps, put the cursor on %q", across, c)
	}
	a.search("giraffeword00")
	a.want("pattern not found: giraffeword00")
}

// A diff line too long for the pane wraps, in the unified and the split
// diff, with every word on screen. Its rows are one line to comment on, to
// suggest a change to and to copy.
func TestLongDiffLinesWrap(t *testing.T) {
	var words []string
	for i := range 60 {
		words = append(words, fmt.Sprintf("word%02d", i))
	}
	long := strings.Join(words, " ")
	wide := strings.Repeat("界", 150) + "END"
	diff := "diff --git a/a.md b/a.md\n--- a/a.md\n+++ b/a.md\n@@ -1,2 +1,3 @@\n ctx\n-short\n+" + long + "\n+" + wide + "\n"
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}, Diffs: map[int]string{7: diff}})
	a.keys("enter", "3")
	whole := func() {
		t.Helper()
		a.want(append(words, "END")...)
		if n := strings.Count(a.screen(), "界"); n != 150 {
			t.Errorf("%d of 150 wide characters on screen:\n%s", n, a.screen())
		}
	}
	whole()
	a.keys("s")
	whole()
	a.keys("s")

	a.search("word00")
	row := strings.Fields(strings.Trim(a.cursor(), " │"))
	last := slices.Index(words, row[len(row)-1])
	across := words[last] + " " + words[last+1]
	a.search("ctx")
	a.search(across)
	a.wantNot("pattern not found")
	if c := a.cursor(); !strings.Contains(c, words[last]) {
		t.Errorf("searching for %q, which wraps, put the cursor on %q", across, c)
	}
	a.search("word58")
	if c := a.cursor(); !strings.Contains(c, "word58") {
		t.Errorf("searching for word58 put the cursor on %q", c)
	}
	a.search("word00")
	a.keys("j")
	if c := a.cursor(); strings.Contains(c, "word00") || !strings.Contains(c, "word") {
		t.Fatalf("j didn't move to the line's second row: %q", c)
	}
	a.keys("k", "v", "j", "y")
	if got := a.copied(); got != long {
		t.Errorf("copied %q, want the line once", got)
	}
	a.keys("j", "S")
	a.want("Comment on a.md:2", "```suggestion")
}

// A visual selection stays on its lines when a new width wraps the lines
// above it into another number of rows.
func TestSelectionSurvivesResize(t *testing.T) {
	diff := "diff --git a/a.md b/a.md\n--- a/a.md\n+++ b/a.md\n@@ -0,0 +1,4 @@\n+" + strings.Repeat("long ", 100) + "\n+first\n+second\n+third\n"
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}, Diffs: map[int]string{7: diff}})
	a.keys("enter", "3")
	a.search("first")
	a.keys("v", "j", "+", "y")
	if got := a.copied(); got != "first\nsecond" {
		t.Errorf("copied %q after going full width, want the two selected lines", got)
	}
}

// Several agents share the AI review tab: a section each with when it ran
// and how long it took, findings both raised marked, earlier runs under
// History (K there opens its docs), and <space>cd in a section discards that
// agent's review only.
func TestMultiAgentReviews(t *testing.T) {
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}})
	run := func(agent string, f ...store.Finding) {
		id, _ := a.st.StartRun("o/api#7", "abc1234", agent, "", 0)
		_ = a.st.FinishRun(id, "s-"+agent, agent+" says", "", f)
	}
	run("claude", store.Finding{Severity: "nit", Title: "old one", Path: "z.go", Line: 1})
	run("claude", store.Finding{Severity: "must-fix", Path: "a.go", Line: 10, Title: "nil map write"})
	run("codex", store.Finding{Severity: "should-fix", Path: "a.go", Line: 11, Title: "nil map"})
	a.cfg.Agent.Reviewers = []string{"claude", "codex"}
	a = reopen(a)
	a.keys("enter", "4")
	a.want("[4] AI review (2)", "▾ Claude", "▾ Codex", "also found by Codex", "also found by Claude",
		"1 of 2 findings will be posted", "History · 1 earlier run")
	runs, _ := a.st.Runs("o/api#7")
	a.want(runs[0].StartedAt.Format("Jan 2 15:04") + ", took 0s")
	a.before("▾ Claude", "▾ Codex")
	a.search("History · 1 earlier run")
	a.keys("K")
	a.want("prowl docs · AI reviews", "▌History")
	a.keys("esc", "zo", "j", "K")
	a.want("prowl docs · AI reviews", "▌History")
	a.keys("esc")
	a.search("Codex says")
	a.keys("space", "c", "d")
	a.wantNot("Codex says")
	a.want("claude says")
}

// After a review is posted the PR is fetched again: one merged in the
// meantime leaves the inbox.
func TestPostRefetchesPR(t *testing.T) {
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}})
	a.gh.Closed = map[string]bool{"o/api#7": true}
	a.keys("space", "a", "y")
	if !a.wrote("POST /repos/o/api/pulls/7/reviews") {
		t.Fatal("not approved")
	}
	a.wantNot("fix: crash")
}

// The AI review tab before any review: the owl, and how to start one.
func TestEmptyReviewTab(t *testing.T) {
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}})
	a.keys("enter", "4")
	a.want("No AI review yet", "( O,O )")
}

// Approving asks in a popup; a click outside doesn't answer it, the yes
// button approves on GitHub.
func TestApproveConfirm(t *testing.T) {
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}})
	a.keys("space", "a")
	a.want("Confirm", "approve api#7?")
	a.send(mouseAt(1, 1))
	if a.wrote("POST") {
		t.Fatal("a click outside the popup approved")
	}
	a.click("[ y  yes ]")
	if !a.wrote("POST /repos/o/api/pulls/7/reviews") || a.gh.Reviews()[0]["event"] != "APPROVE" {
		t.Fatalf("not approved: %v %v", a.gh.Reviews(), a.gh.Reviews())
	}
	a.want("APPROVED 1")
	a.wantNot("NEEDS REVIEW")
}

// A logged-out agent shows in the statusline and stops a review from starting.
func TestLoggedOutAgent(t *testing.T) {
	f := &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")},
		Bins: map[string]string{"claude": `echo '{"loggedIn":false}'; exit 1`}}
	a := newApp(t, f)
	a.want("Claude logged out")
	a.keys("space", "c", "c")
	a.want("isn't logged in")
}

// <space>ci opens the review's own session in a window: its output shows,
// typed keys reach it, and when it ends prowl offers to sync the findings
// and turns the mouse back on.
func TestChat(t *testing.T) {
	f := &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}, Bins: map[string]string{
		"claude": `case "$1" in auth) echo '{"loggedIn":true}';; --resume) echo ready; read x; echo "got $x"; read y;; esac`}}
	a := newApp(t, f)
	id, _ := a.st.StartRun("o/api#7", "abc1234", "claude", "", 0)
	_ = a.st.FinishRun(id, "s1", "summary", "", nil)
	if err := os.MkdirAll(agent.WorktreePath("o/api", 7, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	a = reopen(a)
	a.keys("enter", "space", "c", "i")
	a.waitFor("ready")
	a.paste("hello")
	a.keys("enter")
	a.waitFor("got hello")
	a.keys("ctrl+l")
	if a.cleared != 0 {
		t.Fatal("ctrl+l in the chat should go to the agent, not redraw prowl")
	}
	a.keys("enter")
	a.waitFor("chat ended")
	if a.mouseOn == 0 {
		t.Fatal("the mouse should be turned back on after the agent had the terminal")
	}
}

// Folding the description from inside it puts the cursor on its head.
func TestFoldFromInside(t *testing.T) {
	var body strings.Builder
	for i := 0; i < 30; i++ {
		body.WriteString("- a bullet point\n")
	}
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 1, "fix: one")}, Bodies: map[int]string{1: body.String()}})
	a.keys("enter", "j", "j", "j", "j", "j", "z", "c")
	if !strings.Contains(a.cursor(), "▸ Description") {
		t.Fatalf("cursor after zc: %q", a.cursor())
	}
}

// While an agent drafts its first review, the owl keeps watch in its tab.
// Its eyes blink with the clock, so the test looks for its feet.
func TestReviewRunningOwl(t *testing.T) {
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}})
	id, _ := a.st.StartRun("o/api#7", "abc1234", "claude", "", 0)
	_ = a.st.SetRunActivity(id, "reading a.go")
	a = reopen(a)
	a.keys("enter", "4")
	a.want("reading the PR", "===^===^===")
}

// + gives the PR pane the full width; 0 brings the inbox back.
func TestFocusMode(t *testing.T) {
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}, Bodies: map[int]string{7: "the description"}})
	a.keys("+")
	if top := a.lines()[0]; !strings.HasPrefix(top, "╭─[1]") || strings.Contains(top, "[0]") {
		t.Fatalf("focus mode should show only the PR pane: %q", top)
	}
	a.want("the description")
	a.keys("+")
	a.want("[0]", "the description")
	a.keys("+", "0")
	if top := a.lines()[0]; !strings.HasPrefix(top, "╭─[0]") {
		t.Fatalf("0 should bring the inbox back: %q", top)
	}
	a.keys("l")
	a.want("[0]")
}

// <space>ca has the agent summarize the PR; the summary shows at the top of
// the Overview, and says when the PR has moved on since.
func TestAISummary(t *testing.T) {
	f := &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}, Bodies: map[int]string{7: "the description"},
		Diffs: map[int]string{7: "diff --git a/a.go b/a.go\n"},
		Bins: map[string]string{"claude": `case "$1" in auth) echo '{"loggedIn":true}';; *) while read -r l; do :; done
echo '{"type":"system","subtype":"init","model":"claude-haiku-5-5"}'
echo '{"type":"result","session_id":"x","structured_output":{"summary":"Adds retries to the uploader."}}';; esac`}}
	a := newApp(t, f)
	a.keys("enter")
	a.want("<space>ca writes an AI summary")
	a.keys("space", "c", "a")
	a.waitFor("Adds retries to the uploader.")
	a.want("AI summary · Haiku 5.5 · for abc1234")
	a.before("AI summary", "the description")
	a.keys("/", "Adds retries", "enter", "K")
	a.want("prowl docs · AI reviews", "▌AI summary")
	a.keys("esc")
	f.PRs[0].HeadRefOid = "def5678"
	f.PRs[0].UpdatedAt = time.Now()
	a.refresh()
	a.want("new commits since, <space>ca to refresh")
}

// With auto_summary on, a PR that needs you gets its summary without asking.
func TestAutoSummary(t *testing.T) {
	f := &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}, Diffs: map[int]string{7: "diff --git a/a.go b/a.go\n"},
		Bins: map[string]string{"claude": `case "$1" in auth) echo '{"loggedIn":true}';; *) while read -r l; do :; done
echo '{"type":"result","session_id":"x","structured_output":{"summary":"Written on its own."}}';; esac`}}
	a := newApp(t, f, func(c *config.Config) { c.Agent.AutoSummary = true })
	a.keys("enter")
	a.waitFor("Written on its own.")
}

// Activity reads newest first: what's new since you last looked sits above
// the "you last looked" line, what you've seen below it, and the cursor
// opens on the newest new item.
func TestActivityNewestFirst(t *testing.T) {
	f := withComment(1, "bob", "the old comment")
	a := newApp(t, f)
	a.keys("enter")
	a.want("the old comment")
	f.Comments[1] = append(f.Comments[1], gh.Comment{ID: "c2", Author: &gh.Actor{Login: "carol"}, CreatedAt: time.Now().Add(5 * time.Second), Body: "the new comment"})
	a = reopen(a)
	a.keys("enter")
	a.before("carol", "you last looked", "bob")
	if !strings.Contains(a.cursor(), "carol") {
		t.Fatalf("the cursor should open on the new comment: %q", a.cursor())
	}
}

// A review dismissed after a push shows what it was in the activity.
func TestDismissedReviewActivity(t *testing.T) {
	f := &fakeGitHub{PRs: []gh.PR{needsReview("api", 1, "fix: one")},
		PRReviews: map[int][]gh.Review{1: {{ID: "r1", Author: &gh.Actor{Login: "carol"}, State: "DISMISSED", SubmittedAt: time.Now().Add(-time.Hour)}}},
		Timeline: map[int][]any{1: {map[string]any{"__typename": "ReviewDismissedEvent", "createdAt": time.Now(),
			"previousReviewState": "APPROVED", "review": map[string]any{"id": "r1"}}}}}
	a := newApp(t, f)
	a.keys("enter")
	a.want("approved, since dismissed")
}

// Commits pushed close together show as one push, newest first, so a folded
// push shows the commit its time is from.
func TestPushActivityNewestFirst(t *testing.T) {
	commit := func(oid, head string, at time.Time) map[string]any {
		return map[string]any{"__typename": "PullRequestCommit", "commit": map[string]any{"oid": oid, "messageHeadline": head,
			"committedDate": at, "author": map[string]any{"user": map[string]any{"login": "alice"}}}}
	}
	f := &fakeGitHub{PRs: []gh.PR{needsReview("api", 1, "fix: one")},
		Timeline: map[int][]any{1: {commit("aaaaaaa1111", "first try", time.Now().Add(-20*time.Minute)),
			commit("bbbbbbb2222", "address review", time.Now().Add(-10*time.Minute))}}}
	a := newApp(t, f)
	a.keys("enter")
	a.want("pushed 2 commits")
	screen := strings.Join(a.lines(), "\n")
	if newer, older := strings.Index(screen, "bbbbbbb  address review"), strings.Index(screen, "aaaaaaa  first try"); newer < 0 || older < newer {
		t.Fatalf("the push should list the newest commit first:\n%s", screen)
	}
}

// The Overview lists CI: a failed check open with its reason, required ones
// marked, running ones a line each, the rest folded. gl on a failed Actions
// check shows the end of its log.
func TestChecks(t *testing.T) {
	failed := ghtest.CheckRun("test", "FAILURE", true, 99)
	failed["title"] = "1 test failed"
	failed["annotations"] = map[string]any{"nodes": []any{map[string]any{"path": "a.go", "message": "want 2, got 3",
		"annotationLevel": "FAILURE", "location": map[string]any{"start": map[string]any{"line": 42}}}}}
	f := &fakeGitHub{PRs: []gh.PR{needsReview("api", 1, "fix: one")},
		Checks:  map[int][]any{1: {ghtest.CheckRun("build", "SUCCESS", true, 97), failed, ghtest.CheckRun("lint", "", false, 98)}},
		JobLogs: map[int64]string{99: "2026-11-11T10:00:01.0000000Z --- FAIL: TestSum\n"}, JobSteps: map[int64]string{99: "Run tests"}}
	a := newApp(t, f)
	a.keys("enter")
	a.want("Checks · 1 failed · 1 running · 1 passed", "✗ test · ci · required", "1 test failed", "a.go:42  want 2, got 3",
		"● lint · ci · running", "▸ ✓ 1 passed", "gl shows the end of the log")
	a.wantNot("build · ci")
	a.search("1 test failed")
	a.keys("g", "l")
	a.waitFor("--- FAIL: TestSum")
	a.want("Log · failed at Run tests")
}

// An AI review of an older commit than the PR's head dims its icon, and the
// legend says so; a review of head doesn't.
func TestAIReviewBehindHead(t *testing.T) {
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}})
	old, _ := a.st.StartRun("o/api#7", "old5678", "claude", "", 0)
	_ = a.st.FinishRun(old, "s1", "fine", "", nil)
	a = reopen(a)
	a.want("AI review behind head")
	current, _ := a.st.StartRun("o/api#7", "abc1234", "claude", "", 0)
	_ = a.st.FinishRun(current, "s2", "fine", "", nil)
	a = reopen(a)
	a.want("AI review")
	a.wantNot("behind head")
}

// A reply an agent drafted shows under its review, on its thread, in the
// tab's count and the legend; x leaves it out and puts it back, c opens it
// filled in, and sending it posts the reply and marks it sent.
func TestDraftReply(t *testing.T) {
	thread := gh.Thread{ID: "t1", Path: "a.go", Line: 3}
	thread.Comments.Nodes = []gh.Comment{{ID: "c1", Author: &gh.Actor{Login: "me"}, Body: "Return the error."},
		{ID: "c2", Author: &gh.Actor{Login: "alice"}, Body: "Done, wrapped too."}}
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}, Threads: map[int][]gh.Thread{7: {thread}}})
	id, _ := a.st.StartRun("o/api#7", "abc1234", "claude", "", 0)
	_ = a.st.FinishRun(id, "s1", "fine", "", nil)
	_ = a.st.SaveReplies(id, []store.ThreadReply{{ThreadID: "t1", Path: "a.go", Line: 3, To: "alice", Last: "Done, wrapped too.", Body: "Thanks, looks right."}})
	a = reopen(a)
	a.want("replies to send")
	a.keys("enter")
	a.want("↩ draft reply", "AI review (↩1)")
	a.keys("4")
	a.want("1 reply goes out with it, in its thread", "Draft replies", "[x] ↩ draft a.go:3 · to alice",
		"you: Return the error.", "alice, ", "┃ Done, wrapped too.", "your reply:", "Thanks, looks right.")
	a.before("you: Return the error.", "┃ Done, wrapped too.", "your reply:", "Thanks, looks right.")
	a.search("Thanks, looks right")
	a.keys("x")
	a.want("[ ] ↩ left out a.go:3")
	a.wantNot("1 reply goes out", "(↩1)")
	a.keys("x")
	a.want("[x] ↩ draft a.go:3")
	a.keys("c")
	a.want("Reply on a.go:3")
	a.keys("ctrl+s")
	if !a.wrote("POST /repos/o/api/pulls/7/comments/107/replies") {
		t.Fatalf("the reply wasn't sent: %v", a.gh.Reviews())
	}
	a.waitFor("✓ sent a.go:3")
	a.wantNot("1 reply goes out", "(↩1)")
}

// Points raised show under the review, what still needs attention first, your
// own as "you", and the count of those still open in the section's head.
func TestPoints(t *testing.T) {
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}})
	id, _ := a.st.StartRun("o/api#7", "abc1234", "claude", "", 0)
	_ = a.st.FinishRun(id, "s1", "fine", "", nil)
	_ = a.st.SavePoints(id, []store.Point{
		{Who: "me", Point: "add a test", Verdict: "addressed", Why: "a_test.go covers it."},
		{Who: "axes[bot]", Path: "a.go", Line: 40, Point: "nil map write", Verdict: "open", Why: "m is never made."}})
	a = reopen(a)
	a.keys("enter", "4")
	a.want("1 still open", "Points raised", "● open · axes[bot] a.go:40", "m is never made.", "✓ addressed · you")
	a.before("● open", "✓ addressed")
	a.keys("/", "m is never made", "enter", "K")
	a.want("prowl docs · AI reviews", "▌Re-reviews and points raised")
}

// A local review shows under Mine as ⌂ with its branch, its Overview is the
// branch, and actions that need GitHub say there's no PR yet. Discarding
// its runs one by one works to the last, and then it leaves the list.
func TestLocalReview(t *testing.T) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git")
	}
	dir := filepath.Join(t.TempDir(), "api")
	run := func(args ...string) {
		cmd := exec.Command(gitBin, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	_ = os.MkdirAll(dir, 0o755)
	run("init", "--quiet", "--initial-branch=main")
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o644)
	run("add", ".")
	run("commit", "--quiet", "-m", "init")
	run("checkout", "--quiet", "-b", "feat/x")
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644)
	run("commit", "--quiet", "-am", "feat: add A")

	a := newApp(t, &fakeGitHub{Bins: map[string]string{"git": `exec ` + gitBin + ` "$@"`}})
	key := gh.LocalKey("o/api", "feat/x")
	_ = a.st.SaveLocal(store.Local{Key: key, Repo: "o/api", Branch: "feat/x", Dir: dir, Base: "main", At: time.Now()})
	id, _ := a.st.StartRun(key, "abc1234", "claude", "", 0)
	_ = a.st.FinishRun(id, "s1", "A is fine.", "", nil)
	a = reopen(a)
	a.keys("4")
	a.want("LOCAL", "⌂", "feat: add A")
	a.keys("enter")
	a.want("api ⌂ feat/x", "⌂ feat/x → main", "Branch", "Local review of  feat/x", "reviewed just now")
	a.wantNot("Reviewers", "Activity")
	a.keys("space", "a")
	a.want("isn't on GitHub")
	for i := 0; i < 3; i++ {
		id, _ := a.st.StartRun(key, "abc1234", "claude", "", 0)
		_ = a.st.FinishRun(id, "s1", fmt.Sprintf("run %d", i), "", nil)
	}
	a = reopen(a)
	a.keys("4", "enter", "4")
	for i := 0; i < 4; i++ {
		a.keys("space", "c", "d")
		a.want("discarded Claude's review")
	}
	a.wantNot("feat: add A")
}

// A review that suggests closing the PR says so in its section head and
// above its findings, with the keys that do it.
func TestSuggestsClosing(t *testing.T) {
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}})
	id, _ := a.st.StartRun("o/api#7", "abc1234", "claude", "", 0)
	_ = a.st.FinishRun(id, "s1", "Superseded.", "", nil)
	_ = a.st.SaveAction(id, "close", "Closing in favor of #9, which does the same with a migration.")
	a = reopen(a)
	a.keys("enter", "4")
	a.want("suggests closing", "Suggests closing this PR", "<space>X, or event: close in <space>p", "Closing in favor of #9")
	a.keys("/", "Closing in favor", "enter", "K")
	a.want("prowl docs · AI reviews", "▌Closing or drafting")
}

// S on a diff line starts a suggested change holding that line; <leader>A
// asks someone for a review, by a name nobody in the list matches too.
func TestSuggestAndAskForReview(t *testing.T) {
	diff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,1 +1,2 @@\n ctx line\n+return nil\n"
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}, Diffs: map[int]string{7: diff}})
	a.keys("enter", "3")
	a.search("return nil")
	a.keys("S")
	a.want("Comment on a.go:2", "```suggestion")
	a.keys("esc")
	a.want("pending comment saved")
	a.keys("K")
	a.want("prowl docs · Reviewing a PR", "▌Inline comments and suggestions")
	a.keys("esc")
	a.keys("space", "A")
	a.want("Ask for reviews on api#7")
	a.keys("newcomer", "enter")
	a.waitFor("asked newcomer to review")
	if !a.wrote("POST /repos/o/api/pulls/7/requested_reviewers") {
		t.Fatal("no review request sent")
	}
}

// <leader>A lists who can review: someone asked already and someone who
// reviewed first, with where they stand, then whom GitHub suggests, then the
// repo's people and its org's teams. You filter as you type and check several. The PR's author
// and you aren't listed, and someone who reviewed starts checked.
func TestAskForReviewsPicker(t *testing.T) {
	p := ghtest.Requested(needsReview("api", 7, "fix: crash"), "carol")
	p.Reviews.Nodes = []gh.Review{{Author: &gh.Actor{Login: "dave"}, State: "APPROVED", SubmittedAt: time.Now()}}
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{p}, Assignable: []string{"alice", "bob", "carol", "dave", "erin", "me"}, Teams: []string{"backend"},
		Suggested: []string{"erin"}})
	a.keys("space", "A")
	a.want("Ask for reviews on api#7", "carol", "Carol Example · asked", "[x] dave", "Dave Example · approved",
		"[ ] erin", "Erin Example · suggested", "bob", "Bob Example", "@o/backend", "backend team")
	a.before("carol", "dave", "erin", "bob", "@o/backend")
	a.wantNot("Alice Example", "Me Example")
	a.keys("bac", " ")
	a.want("[x] @o/backend")
	a.wantNot("Bob Example")
	a.keys("enter")
	a.want("asked dave, o/backend to review")
	if !a.wrote("POST /repos/o/api/pulls/7/requested_reviewers") {
		t.Fatal("no review request sent")
	}
}

// A click below the rows on screen checks nobody, and a filter that leaves
// fewer rows than the picker had scrolled past keeps it drawing, with the
// cursor on a row that's left.
func TestReviewerPickerScrollThenFilter(t *testing.T) {
	var people []string
	for i := range 32 {
		people = append(people, fmt.Sprintf("kay%02d", i))
	}
	for i := range 8 {
		people = append(people, fmt.Sprintf("wes%02d", i))
	}
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}, Assignable: people})
	a.keys("space", "A")
	a.want("kay00")
	a.clickFirst("space or click check")
	a.wantNot("[x]")
	for range 39 {
		a.keys("down")
	}
	a.want("wes07")
	a.keys("k")
	a.want("kay31")
	a.wantNot("wes07")
}

// Enter with nobody checked asks the row under the cursor once you've typed
// a filter, and nobody before; a typed name that matches nobody is asked
// along with whoever is checked; a click checks a row.
func TestReviewerPickerEnterAndClick(t *testing.T) {
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}, Assignable: []string{"bob", "carol"}})
	a.keys("space", "A", "enter")
	if a.wrote("POST /repos/o/api/pulls/7/requested_reviewers") {
		t.Fatal("enter on an untouched list asked someone")
	}
	a.keys("space", "A", "bob", "enter")
	a.want("asked bob to review")

	p := needsReview("api", 7, "fix: crash")
	p.Reviews.Nodes = []gh.Review{{Author: &gh.Actor{Login: "dave"}, State: "APPROVED", SubmittedAt: time.Now()}}
	b := newApp(t, &fakeGitHub{PRs: []gh.PR{p}, Assignable: []string{"bob", "dave"}})
	b.keys("space", "A", "newcomer", "enter")
	b.want("asked dave, newcomer to review")

	c := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}, Assignable: []string{"bob", "carol"}})
	c.keys("space", "A")
	c.clickFirst("Carol Example")
	c.want("[x] carol")
	c.wantNot("[x] bob")
}

// yy copies the cursor's line of a PR, and v selects lines for y to copy: a
// diff line as its code, without line numbers or the +/- mark, and a side by
// side row as both its lines. V marks the file viewed, and ys copies the
// Slack line that yy used to.
func TestYank(t *testing.T) {
	diff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,3 +1,3 @@\n ctx line\n-old one\n+\treturn nil\n tail\n"
	f := withComment(7, "bob", "first paragraph\n\nsecond paragraph")
	f.Diffs = map[int]string{7: diff}
	a := newApp(t, f)
	a.keys("y", "y")
	if got := a.copied(); got != "" {
		t.Fatalf("yy in the inbox copied %q", got)
	}
	a.keys("y", "s")
	if got := a.copied(); !strings.HasPrefix(got, "https://github.com/o/api/pull/7 Needs review") {
		t.Fatalf("ys copied %q", got)
	}

	a.keys("enter")
	a.search("second paragraph")
	a.keys("y", "y")
	a.want("copied 1 line")
	if got := strings.TrimSpace(a.copied()); got != "second paragraph" {
		t.Fatalf("yy copied %q", got)
	}

	a.keys("3")
	a.search("ctx line")
	a.keys("v", "j", "j", "y")
	a.want("copied 3 lines")
	if got := a.copied(); got != "ctx line\nold one\n\treturn nil" {
		t.Fatalf("y copied %q", got)
	}

	a.keys("s")
	t.Cleanup(func() { a.keys("s") })
	a.search("old one")
	a.keys("y", "y")
	if got := a.copied(); got != "old one\n\treturn nil" {
		t.Fatalf("yy side by side copied %q", got)
	}

	a.keys("V")
	a.want("✓ viewed")
}

// Dragging over a PR's lines selects them for y, and a drag that starts in
// the inbox selects nothing. A click on another tab ends the selection, and
// a click on the cursor's line still comments on it.
func TestDragSelects(t *testing.T) {
	diff := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,3 +1,3 @@\n ctx line\n-old one\n+new one\n tail\n"
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}, Diffs: map[int]string{7: diff}})
	a.keys("enter", "3")
	x, y := a.find("old one")
	a.send(mouseAt(x, y))
	ix, iy := a.find("api #7")
	a.send(tea.MouseMsg{X: ix, Y: iy, Button: tea.MouseButtonLeft, Action: tea.MouseActionRelease})
	a.send(mouseAt(ix, iy))
	a.send(tea.MouseMsg{X: x, Y: y + 1, Button: tea.MouseButtonLeft, Action: tea.MouseActionMotion})
	a.wantNot("VISUAL")

	a.drag("old one", "tail")
	a.want("VISUAL")
	a.keys("y")
	if got := a.copied(); got != "old one\nnew one\ntail" {
		t.Fatalf("y copied %q", got)
	}

	a.keys("v")
	a.click("[2] Overview")
	a.wantNot("VISUAL")
	a.click("[3] Diff")
	a.click("new one")
	a.wantNot("VISUAL", "Comment on a.go")
	a.click("new one")
	a.want("Comment on a.go:2")
}

// A PR opened a moment ago reads "opened just now", not "now ago".
func TestOpenedJustNow(t *testing.T) {
	p := needsReview("api", 7, "fix: crash")
	p.CreatedAt = time.Now()
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{p}})
	a.keys("enter")
	a.want("opened just now")
	a.wantNot("now ago")
}

// <leader>e lists the PR's on-demand extensions with how each last went.
// v shows a result; an extension that asks first runs only after a yes.
func TestExtensionsPicker(t *testing.T) {
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}}, func(c *config.Config) {
		c.Agent.Extensions = []config.Extension{
			{Name: "factory", Command: "acme-factory", Repos: []string{"*"}, OnDemand: true, Key: "f", Confirm: true},
			{Name: "notes", Command: "acme-notes", Repos: []string{"*"}, OnDemand: true},
		}
	})
	id, err := a.st.StartExtensionJob("o/api#7", "factory", "abc", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	_ = a.st.FinishExtensionJob(id, `{"summary":"job 12 started","findings":[{"severity":"nit","title":"Slow job","body":"Cache the deps.","path":"ci.yml","line":3}]}`, "", 1)
	a = reopen(a)
	a.keys("space", "e")
	a.want("Extensions for", "f  factory", "done just now · job 12 started", "asks first", "notes", "never run here")
	a.keys("v")
	a.want("factory on", "job 12 started", "Slow job: Cache the deps.", "ci.yml:3", "1 finding joined the AI review as drafts.")
	a.keys("esc", "space", "e", "f")
	a.want("run factory on", "It can change things outside prowl.", "CONFIRM")
	a.keys("n")
	a.want("cancelled")
}

// <leader>p in an agent's section posts that agent's review alone; on the
// tab's head it posts every agent's findings as one review.
func TestPostFromAgentSection(t *testing.T) {
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}})
	for _, agent := range []string{"claude", "codex"} {
		id, _ := a.st.StartRun("o/api#7", "abc1234", agent, "", 0)
		_ = a.st.FinishRun(id, "s-"+agent, agent+" says", "", []store.Finding{{Severity: "should-fix", Path: agent + ".go", Line: 1, Title: agent + " finding"}})
	}
	a.cfg.Agent.Reviewers = []string{"claude", "codex"}
	a = reopen(a)
	draft := func() string {
		b, err := os.ReadFile(filepath.Join(config.DataDir(), "drafts", "review-api-7.md"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	a.keys("enter", "4")
	a.want("or one agent's with")
	a.keys("space", "p")
	if d := draft(); !strings.Contains(d, "claude finding") || !strings.Contains(d, "codex finding") {
		t.Fatalf("the head's draft isn't every agent's:\n%s", d)
	}
	a.search("codex says")
	a.keys("space", "p")
	if d := draft(); strings.Contains(d, "claude") || !strings.Contains(d, "codex finding") || !strings.Contains(d, "codex says") {
		t.Fatalf("codex's section draft:\n%s", d)
	}
}

// The review tab says when an agent reviewed another commit than the main
// agent, so its findings post only from its section.
func TestReviewOfAnotherCommitHeader(t *testing.T) {
	a := newApp(t, &fakeGitHub{PRs: []gh.PR{needsReview("api", 7, "fix: crash")}})
	for agent, head := range map[string]string{"claude": "abc1234", "codex": "def5678"} {
		id, _ := a.st.StartRun("o/api#7", head, agent, "", 0)
		_ = a.st.FinishRun(id, "s-"+agent, agent+" says", "", []store.Finding{{Severity: "should-fix", Path: agent + ".go", Line: 1, Title: agent + " finding"}})
	}
	a.cfg.Agent.Reviewers = []string{"claude", "codex"}
	a = reopen(a)
	a.keys("enter", "4")
	a.want("1 of 2 findings will be posted", "Codex reviewed another commit")
}
