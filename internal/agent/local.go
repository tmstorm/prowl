package agent

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/tmstorm/prowl/internal/gh"
	"github.com/tmstorm/prowl/internal/store"
)

// localHistory is what a local review starts from: where the branch left
// the default branch, and the commit this reviewer last reviewed, if any.
func localHistory(dir string, j Job, runs []*store.Run, current int64) history {
	h := history{base: cmp.Or(MergeBase(dir, j.Base), j.Base)}
	h.lastOid, _, _ = lastRun(runs, store.Reviewer(j.Agent, j.Profile), current)
	return h
}

// MergeBase is where the branch checked out in dir left base, preferring
// the remote's copy of base, or "" when git can't tell.
func MergeBase(dir, base string) string {
	for _, b := range []string{"origin/" + base, base} {
		if out, err := gitOutput(dir, "merge-base", b, "HEAD"); err == nil {
			return strings.TrimSpace(string(out))
		}
	}
	return ""
}

// lastRun is the commit and time of reviewer's latest finished run other
// than current, and whether there is one.
func lastRun(runs []*store.Run, reviewer string, current int64) (string, time.Time, bool) {
	for _, r := range runs {
		if r.ID != current && r.Reviewer() == reviewer && r.Finished() {
			return r.HeadOid, r.FinishedAt, true
		}
	}
	return "", time.Time{}, false
}

// localChanges are the files changed since base, committed or not, and the
// untracked ones.
func localChanges(dir, base string) []string {
	out, _ := gitOutput(dir, "diff", "--name-only", base)
	untracked, _ := gitOutput(dir, "ls-files", "--others", "--exclude-standard")
	var files []string
	for _, l := range strings.Split(string(out)+string(untracked), "\n") {
		if l != "" {
			files = append(files, l)
		}
	}
	return files
}

// localGaps keeps a review before the PR from talking itself out of a
// problem: the reader's own rules for reviewing other people's PRs, and its
// own sense of what is worth raising, would otherwise leave in the note what
// the author can still fix before anyone sees it.
const localGaps = "## Before the pull request\n\nThis review is the author's check before anyone else reads the change, so raise everything a reviewer of the PR would. Every problem you find in the code is a finding, at the severity it deserves, never only a note: the note is for what you couldn't check. A problem stays a finding when its window is narrow, when similar code elsewhere in the repo has it too, or when it seems minor. Where the code does something other than what its docs, comments, route or API description promise, judge it against what this code promises, not against how other code behaves. Limits in How to review on how much to report, such as reporting only what matters or keeping nits few, don't apply here, and neither do rules in the reader's own instructions for reviewing other people's PRs, such as must-fix only or not raising what the author already knows: the reader is the author. The Severity section above still decides each finding's severity and which severities to report, and whoever acts on the findings decides which to fix.\n\n"

// localHeader opens the prompt of a local review. On a re-review, an agent
// that can run commands tests only what changed, as on a PR.
func localHeader(j Job, reader string, h history, canRun bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, `You are reviewing local changes on branch %s in %s for %s, before a pull request exists. Nothing you write is posted: it goes back to %s, or to the coding agent working in this checkout.

The checkout is the current directory, and some of the work may not be committed yet. Do not change any file. See the change with:
  git diff %s          (everything since the branch left %s, committed or not)
  git status --short   (untracked files are new; read them)
  git log %s..HEAD

`, j.Branch, j.Repo, reader, reader, gh.Short(h.base), j.Base, gh.Short(h.base))
	if h.lastOid != "" {
		fmt.Fprintf(&b, "You reviewed this branch before, at commit %s. Start from what changed since then (git diff %s), then raise every problem that is still there, in code you already reviewed too: the latest review is the only one the author works from, so an earlier finding not fixed yet is a finding again, unless the author dismissed it.", gh.Short(h.lastOid), gh.Short(h.lastOid))
		if canRun {
			b.WriteString(" " + testWhatChanged)
		}
		b.WriteString("\n\n")
	}
	return b.String()
}

// sensitiveWords are path words that mark a change to auth, permissions,
// secrets, CI, releases or a published API description: where a review
// should also be adversarial.
var sensitiveWords = []string{
	"auth", "authn", "authz", "authenticate", "authenticator", "authentication", "authorize", "authorizer", "authorization", "oauth", "oidc", "saml", "sso",
	"login", "logout", "signin", "signup", "session", "sessions", "password", "passwords",
	"credential", "credentials", "token", "tokens", "jwt", "secret", "secrets", "crypto",
	"permission", "permissions", "rbac", "acl", "acls", "policy", "policies", "iam", "security",
	"openapi", "swagger", "release", "releases", "goreleaser",
}

// Sensitive is the first of files that touches auth, permissions, secrets,
// CI, releases or a published API description, judged by its path, or "".
func Sensitive(files []string) string {
	for _, f := range files {
		lower := strings.ToLower(f)
		if strings.HasPrefix(lower, ".github/workflows/") || path.Ext(lower) == ".proto" {
			return f
		}
		if sensitivePath(pathWords(f)) {
			return f
		}
	}
	return ""
}

// sensitivePath reports whether a path's words, alone or two run together,
// name something sensitive, so SignIn and sign_in count as signin.
func sensitivePath(words []string) bool {
	for i, w := range words {
		if slices.Contains(sensitiveWords, w) || i > 0 && slices.Contains(sensitiveWords, words[i-1]+w) {
			return true
		}
	}
	return false
}

// pathWords splits a path into lowercase words at anything but a letter or
// digit, where letters meet digits, and where camelCase changes case, so
// useAuth.ts is use, auth and ts, JWTAuth is jwt and auth, and oauth2 is
// oauth and 2.
func pathWords(p string) []string {
	var words []string
	var w []rune
	rs := []rune(p)
	for i, r := range rs {
		sep := !unicode.IsLetter(r) && !unicode.IsDigit(r)
		split := sep
		if i > 0 && !sep {
			prev, next := rs[i-1], rune(0)
			if i+1 < len(rs) {
				next = rs[i+1]
			}
			split = unicode.IsUpper(r) && (unicode.IsLower(prev) || unicode.IsUpper(prev) && unicode.IsLower(next)) ||
				unicode.IsDigit(r) != unicode.IsDigit(prev)
		}
		if split && len(w) > 0 {
			words = append(words, strings.ToLower(string(w)))
			w = w[:0]
		}
		if !sep {
			w = append(w, r)
		}
	}
	if len(w) > 0 {
		words = append(words, strings.ToLower(string(w)))
	}
	return words
}
