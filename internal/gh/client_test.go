package gh_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tmstorm/prowl/internal/gh"

	"github.com/cli/go-gh/v2/pkg/api"
)

type roundTrip func(*http.Request) *http.Response

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := f(r)
	resp.Request = r
	return resp, nil
}

func reply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)),
		Header: http.Header{"Content-Type": []string{"application/json"}}}
}

func fake(t *testing.T, f roundTrip) *gh.Client {
	t.Helper()
	c, err := gh.NewWith(api.ClientOptions{Host: "github.com", AuthToken: "test", Transport: f})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A search with more results than one page follows the pages.
func TestFetchInboxPages(t *testing.T) {
	calls := 0
	c := fake(t, func(r *http.Request) *http.Response {
		b, _ := io.ReadAll(r.Body)
		q := string(b)
		switch {
		case strings.Contains(q, "{ viewer {"):
			return reply(200, `{"data":{"viewer":{"login":"me"}}}`)
		case strings.Contains(q, "organization(login"):
			return reply(200, `{"data":{"organization":{"teams":{"nodes":[]}}}}`)
		case strings.Contains(q, `"after":null`) && strings.Contains(q, "involves"):
			calls++
			return reply(200, `{"data":{"search":{"nodes":[{"id":"A"}],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}}}}`)
		case strings.Contains(q, `"after":"c1"`):
			calls++
			return reply(200, `{"data":{"search":{"nodes":[{"id":"B"}],"pageInfo":{"hasNextPage":false}}}}`)
		case strings.Contains(q, "nodes(ids:"):
			return reply(200, `{"data":{"nodes":[{"id":"A","number":1},{"id":"B","number":2}]}}`)
		}
		return reply(200, `{"data":{"search":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}`)
	})
	in, err := c.FetchInbox(t.Context(), []string{"o"}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(in.PRs) != 2 || calls != 2 {
		t.Fatalf("got %d PRs from %d pages, want 2 from 2", len(in.PRs), calls)
	}
}

// The PRs known from the last sync load once, in their own query,
// and only a new one loads after them. A known PR the searches no longer find
// is left out, and when the known PRs fail to load (one was deleted, say)
// every PR found loads after the searches.
func TestFetchInboxKnown(t *testing.T) {
	for _, c := range []struct {
		name      string
		knownFail bool
		loads     string
	}{
		{"known PRs load once", false, `["A","GONE"] ["B"]`},
		{"known PRs fail to load", true, `["A","B"] ["A","GONE"]`},
	} {
		var mu sync.Mutex
		var loads []string
		cl := fake(t, func(r *http.Request) *http.Response {
			b, _ := io.ReadAll(r.Body)
			q := string(b)
			switch {
			case strings.Contains(q, "{ viewer {"):
				return reply(200, `{"data":{"viewer":{"login":"me"}}}`)
			case strings.Contains(q, "nodes(ids:"):
				_, ids, _ := strings.Cut(q, `"ids":`)
				ids, _, _ = strings.Cut(ids, "]")
				mu.Lock()
				loads = append(loads, ids+"]")
				mu.Unlock()
				if c.knownFail && strings.Contains(ids, "GONE") {
					return reply(200, `{"errors":[{"message":"Could not resolve to a node"}]}`)
				}
				var nodes []string
				for _, id := range []string{"A", "B"} {
					if strings.Contains(ids, id) {
						nodes = append(nodes, `{"id":"`+id+`","number":1}`)
					}
				}
				return reply(200, `{"data":{"nodes":[`+strings.Join(nodes, ",")+`,null]}}`)
			case strings.Contains(q, "involves"):
				return reply(200, `{"data":{"search":{"nodes":[{"id":"A"},{"id":"B"}],"pageInfo":{"hasNextPage":false}}}}`)
			}
			return reply(200, `{"data":{"search":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}`)
		})
		in, err := cl.FetchInbox(t.Context(), nil, nil, []string{"A", "GONE"}, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(in.PRs) != 2 || in.PRs[0].ID != "A" || in.PRs[1].ID != "B" {
			t.Errorf("%s: got %+v, want A and B", c.name, in.PRs)
		}
		slices.Sort(loads)
		if got := strings.Join(loads, " "); got != c.loads {
			t.Errorf("%s: loaded %s, want %s", c.name, got, c.loads)
		}
	}
}

// A kept PR is in the inbox though no search finds it, until it closes.
func TestFetchInboxKeep(t *testing.T) {
	cl := fake(t, func(r *http.Request) *http.Response {
		b, _ := io.ReadAll(r.Body)
		q := string(b)
		switch {
		case strings.Contains(q, "{ viewer {"):
			return reply(200, `{"data":{"viewer":{"login":"me"}}}`)
		case strings.Contains(q, "nodes(ids:"):
			return reply(200, `{"data":{"nodes":[{"id":"S","number":2,"state":"OPEN"},{"id":"X","number":3,"state":"MERGED"}]}}`)
		}
		return reply(200, `{"data":{"search":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}`)
	})
	in, err := cl.FetchInbox(t.Context(), nil, nil, nil, []string{"S", "X"})
	if err != nil {
		t.Fatal(err)
	}
	if len(in.PRs) != 1 || in.PRs[0].ID != "S" {
		t.Errorf("got %+v, want only the open kept PR", in.PRs)
	}
}

// The inbox loads each conversation comment's body, which the inbox reads
// for mentions. Like GitHub, the fake returns the body only when the query
// asks for it.
func TestFetchInboxCommentBodies(t *testing.T) {
	asksBody := regexp.MustCompile(`(?m)^\s*comments\(last: \d+\) \{ nodes \{[^\n]*\bbody\b`)
	cl := fake(t, func(r *http.Request) *http.Response {
		var req struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch {
		case strings.Contains(req.Query, "{ viewer {"):
			return reply(200, `{"data":{"viewer":{"login":"me"}}}`)
		case strings.Contains(req.Query, "nodes(ids:"):
			comment := `{"author":{"login":"carol"}}`
			if asksBody.MatchString(req.Query) {
				comment = `{"author":{"login":"carol"},"body":"@me have a look"}`
			}
			return reply(200, `{"data":{"nodes":[{"id":"A","number":1,"state":"OPEN","comments":{"nodes":[`+comment+`]}}]}}`)
		}
		return reply(200, `{"data":{"search":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}`)
	})
	in, err := cl.FetchInbox(t.Context(), nil, nil, nil, []string{"A"})
	if err != nil {
		t.Fatal(err)
	}
	if len(in.PRs) != 1 || len(in.PRs[0].Comments.Nodes) != 1 || in.PRs[0].Comments.Nodes[0].Body != "@me have a look" {
		t.Fatalf("got %+v, want the comment with its body", in.PRs)
	}
}

// The inbox loads when each review thread was opened, which tells a review
// after a dismissal from one before it. Like GitHub, the fake returns the
// time only when the query asks for it.
func TestFetchInboxThreadOpenedAt(t *testing.T) {
	asksOpenedAt := regexp.MustCompile(`opener: comments\(first: 1\) \{ nodes \{[^\n]*\bcreatedAt\b`)
	opened := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	cl := fake(t, func(r *http.Request) *http.Response {
		var req struct{ Query string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch {
		case strings.Contains(req.Query, "{ viewer {"):
			return reply(200, `{"data":{"viewer":{"login":"me"}}}`)
		case strings.Contains(req.Query, "nodes(ids:"):
			opener := `{"author":{"login":"me"}}`
			if asksOpenedAt.MatchString(req.Query) {
				opener = `{"author":{"login":"me"},"createdAt":"` + opened.Format(time.RFC3339) + `"}`
			}
			return reply(200, `{"data":{"nodes":[{"id":"A","number":1,"state":"OPEN","reviewThreads":{"nodes":[{"opener":{"nodes":[`+opener+`]}}]}}]}}`)
		}
		return reply(200, `{"data":{"search":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}`)
	})
	in, err := cl.FetchInbox(t.Context(), nil, nil, nil, []string{"A"})
	if err != nil {
		t.Fatal(err)
	}
	if len(in.PRs) != 1 || len(in.PRs[0].ReviewThreads.Nodes) != 1 || !in.PRs[0].ReviewThreads.Nodes[0].Opener.Nodes[0].CreatedAt.Equal(opened) {
		t.Fatalf("got %+v, want the thread with when it was opened", in.PRs)
	}
}

// A rejected inline comment (422) retries with the comments in the body; any
// other error does not, since the first post may have gone through.
func TestSubmitReviewFallback(t *testing.T) {
	for _, c := range []struct {
		first int
		posts int
	}{{422, 2}, {502, 1}} {
		posts := 0
		cl := fake(t, func(r *http.Request) *http.Response {
			posts++
			if posts == 1 {
				return reply(c.first, `{"message":"nope"}`)
			}
			return reply(200, `{"html_url":"u"}`)
		})
		_, _ = cl.SubmitReview(t.Context(), "o/r", 1, "abc", "COMMENT", "body", []gh.DraftComment{{Path: "a.go", Line: 1, Body: "x"}})
		if posts != c.posts {
			t.Errorf("first response %d: %d posts, want %d", c.first, posts, c.posts)
		}
	}
}

// A reply goes out through REST, under the thread's first comment, so it's
// published at once instead of sitting in a pending review that blocks the
// next review you submit. A thread that isn't there is an error.
func TestReplyToThread(t *testing.T) {
	var sent []string
	cl := fake(t, func(r *http.Request) *http.Response {
		b, _ := io.ReadAll(r.Body)
		sent = append(sent, r.Method+" "+r.URL.Path+" "+string(b))
		if strings.HasSuffix(r.URL.Path, "/graphql") {
			if strings.Contains(string(b), `"id":"gone"`) {
				return reply(200, `{"data":{"node":null}}`)
			}
			return reply(200, `{"data":{"node":{"pullRequest":{"number":7,"repository":{"nameWithOwner":"o/api"}},"comments":{"nodes":[{"fullDatabaseId":"42"}]}}}}`)
		}
		return reply(201, `{}`)
	})
	if err := cl.ReplyToThread(t.Context(), "t1", "Thanks."); err != nil {
		t.Fatal(err)
	}
	if len(sent) != 2 || strings.Contains(sent[0], "mutation") || sent[1] != `POST /repos/o/api/pulls/7/comments/42/replies {"body":"Thanks."}` {
		t.Fatalf("sent %q", sent)
	}
	if err := cl.ReplyToThread(t.Context(), "gone", "Thanks."); err == nil {
		t.Fatal("a missing thread should be an error")
	}
}

func TestIsBot(t *testing.T) {
	for _, c := range []struct {
		a    *gh.Actor
		want bool
	}{
		{&gh.Actor{Login: "axis", Typename: "Bot"}, true},
		{&gh.Actor{Login: "dependabot[bot]"}, true},
		{&gh.Actor{Login: "sovereignify-agents"}, true},
		{&gh.Actor{Login: "alice", Typename: "User"}, false},
	} {
		if got := c.a.IsBot(map[string]bool{"sovereignify-agents": true}); got != c.want {
			t.Errorf("%+v: %v", c.a, got)
		}
	}
}

// Terminal control characters in GitHub's answers are replaced, in JSON
// (go-gh does that) and in diffs.
func TestCleansControlCharacters(t *testing.T) {
	c := fake(t, func(r *http.Request) *http.Response {
		if strings.HasSuffix(r.URL.Path, "/pulls/1") {
			resp := reply(200, "+evil \x1b]52;c;aGk=\x07 line\r\n+ok\n")
			resp.Header.Set("Content-Type", "application/vnd.github.diff")
			return resp
		}
		return reply(200, `{"data":{"repository":{"pullRequest":{"title":"a \u001b[2J b","state":"OPEN","number":1}}}}`)
	})
	pr, err := c.PR(t.Context(), "o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(pr.Title, 0x1b) {
		t.Fatalf("title %q", pr.Title)
	}
	diff, err := c.PRDiff(t.Context(), "o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(diff, "\x1b\x07\r") || !strings.Contains(diff, "+ok") {
		t.Fatalf("diff %q", diff)
	}
}

// Your own reviews are fetched on their own and merged in, so an old review
// of yours outside the latest reviews by everyone still counts.
func TestMyReviewsMergedIn(t *testing.T) {
	c := fake(t, func(r *http.Request) *http.Response {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), "{ viewer { login } }") {
			return reply(200, `{"data":{"viewer":{"login":"me"}}}`)
		}
		if !strings.Contains(string(b), `"me":"me"`) {
			t.Errorf("the PR query should ask for my reviews: %s", b)
		}
		return reply(200, `{"data":{"repository":{"pullRequest":{"number":1,"state":"OPEN",
  "reviews":{"nodes":[{"id":"r2","author":{"login":"bob"},"state":"COMMENTED","submittedAt":"2026-11-02T00:00:00Z"},
                      {"id":"r1","author":{"login":"me"},"state":"APPROVED","submittedAt":"2026-11-03T00:00:00Z"}]},
  "mine":{"nodes":[{"id":"r0","author":{"login":"me"},"state":"CHANGES_REQUESTED","submittedAt":"2026-11-01T00:00:00Z"},
                   {"id":"r1","author":{"login":"me"},"state":"APPROVED","submittedAt":"2026-11-03T00:00:00Z"}]}}}}}`)
	})
	pr, err := c.PR(t.Context(), "o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range pr.Reviews.Nodes {
		ids = append(ids, r.ID)
	}
	if strings.Join(ids, ",") != "r0,r2,r1" {
		t.Fatalf("reviews %v, want r0,r2,r1", ids)
	}
}

// A PR with more than a page of threads loads the rest of them.
func TestDetailLoadsEveryPage(t *testing.T) {
	c := fake(t, func(r *http.Request) *http.Response {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), `"after":"c1"`) {
			return reply(200, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[{"id":"t2"}],"pageInfo":{"hasNextPage":false}}}}}}`)
		}
		return reply(200, `{"data":{"repository":{"pullRequest":{"body":"b",
  "reviewThreads":{"nodes":[{"id":"t1"}],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}},
  "files":{"nodes":[{"path":"a.go"}],"pageInfo":{"hasNextPage":false}}}}}}`)
	})
	d, err := c.FetchDetail(t.Context(), "o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Threads) != 2 || d.Threads[1].ID != "t2" || len(d.Files) != 1 {
		t.Fatalf("threads %+v files %+v", d.Threads, d.Files)
	}
}

// A failed lookup of your login is asked again next time; a good one is
// remembered.
func TestViewerRetriesAfterFailure(t *testing.T) {
	calls := 0
	c := fake(t, func(r *http.Request) *http.Response {
		calls++
		if calls == 1 {
			return reply(502, `{"message":"bad gateway"}`)
		}
		return reply(200, `{"data":{"viewer":{"login":"me"}}}`)
	})
	if _, err := c.Viewer(t.Context()); err == nil {
		t.Fatal("the first lookup should fail")
	}
	if me, err := c.Viewer(t.Context()); err != nil || me != "me" {
		t.Fatalf("second lookup: %q %v", me, err)
	}
	if _, _ = c.Viewer(t.Context()); calls != 2 {
		t.Fatalf("a good login should be remembered: %d calls", calls)
	}
}

// A new login takes effect without a restart: a 401 makes prowl read the
// token again and retry once, and it keeps the new token after that.
func TestNewLoginWithoutRestart(t *testing.T) {
	t.Setenv("GH_TOKEN", "old")
	var seen []string
	c, err := gh.NewWith(api.ClientOptions{Host: "github.com", Transport: roundTrip(func(r *http.Request) *http.Response {
		seen = append(seen, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "token new" {
			return reply(401, `{"message":"Bad credentials"}`)
		}
		return reply(200, `{"data":{"viewer":{"login":"me"}}}`)
	})})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GH_TOKEN", "new")
	if me, err := c.Viewer(t.Context()); err != nil || me != "me" {
		t.Fatalf("viewer: %q %v (sent %v)", me, err, seen)
	}
	if strings.Join(seen, ",") != "token old,token new" {
		t.Fatalf("sent %v", seen)
	}
}

// A refreshed token goes to GitHub only: a release download that redirects
// to storage on another host doesn't carry it there.
func TestTokenStaysOnGitHub(t *testing.T) {
	t.Setenv("GH_TOKEN", "old")
	storage := "not asked"
	c, err := gh.NewWith(api.ClientOptions{Host: "github.com", Transport: roundTrip(func(r *http.Request) *http.Response {
		switch {
		case r.URL.Hostname() == "objects.example.com":
			storage = r.Header.Get("Authorization")
			return &http.Response{StatusCode: 200, Request: r, Body: io.NopCloser(strings.NewReader("prowl")),
				Header: http.Header{"Content-Type": []string{"application/octet-stream"}}}
		case r.Header.Get("Authorization") != "token new":
			return reply(401, `{"message":"Bad credentials"}`)
		case strings.HasSuffix(r.URL.Path, "/releases/assets/1"):
			return &http.Response{StatusCode: 302, Request: r, Body: http.NoBody,
				Header: http.Header{"Location": []string{"https://objects.example.com/prowl.tar.gz"}}}
		}
		return reply(200, `{"data":{"viewer":{"login":"me"}}}`)
	})})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GH_TOKEN", "new")
	if _, err := c.Viewer(t.Context()); err != nil {
		t.Fatal(err)
	}
	b, err := c.Download(t.Context(), "o/prowl", gh.Release{Tag: "v1", Assets: []gh.Asset{{ID: 1, Name: "prowl.tar.gz"}}}, "prowl.tar.gz")
	if err != nil || string(b) != "prowl" {
		t.Fatalf("download: %q, %v", b, err)
	}
	if storage != "" {
		t.Fatalf("the storage host got %q", storage)
	}
}

// Review candidates are the repo's assignable people, then its org's teams
// as org/slug. A repo owned by a person has no teams, and that's no error.
func TestReviewCandidates(t *testing.T) {
	for _, c := range []struct {
		name, teams, want string
	}{
		{"org repo", `{"data":{"organization":{"teams":{"nodes":[{"slug":"backend","name":"Backend"}]}}}}`,
			"[{bob Bob false} {acme/backend Backend true}]"},
		{"personal repo", `{"errors":[{"message":"Could not resolve to an Organization with the login of 'acme'."}]}`,
			"[{bob Bob false}]"},
	} {
		cl := fake(t, func(r *http.Request) *http.Response {
			b, _ := io.ReadAll(r.Body)
			if strings.Contains(string(b), "assignableUsers") {
				return reply(200, `{"data":{"repository":{"assignableUsers":{"nodes":[{"login":"bob","name":"Bob"}],"pageInfo":{"hasNextPage":false}}}}}`)
			}
			return reply(200, c.teams)
		})
		got, err := cl.ReviewCandidates(t.Context(), "acme/api")
		if err != nil || fmt.Sprint(got) != c.want {
			t.Errorf("%s: %v, %v; want %s", c.name, got, err, c.want)
		}
	}
}

// GitHub's suggested reviewers leave out the PR's author.
func TestSuggestedReviewers(t *testing.T) {
	cl := fake(t, func(r *http.Request) *http.Response {
		return reply(200, `{"data":{"repository":{"pullRequest":{"suggestedReviewers":[
{"isAuthor":true,"reviewer":{"login":"alice","name":"Alice"}},{"isAuthor":false,"reviewer":{"login":"bob","name":"Bob"}}]}}}}`)
	})
	got, err := cl.SuggestedReviewers(t.Context(), "acme/api", 7)
	if err != nil || fmt.Sprint(got) != "[{bob Bob false}]" {
		t.Fatalf("suggested = %v, %v", got, err)
	}
}

type hang struct{}

func (hang) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// Cancelling a sync stops it waiting on GitHub.
func TestFetchInboxCancel(t *testing.T) {
	c, err := gh.NewWith(api.ClientOptions{Host: "github.com", AuthToken: "test", Transport: hang{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(10*time.Millisecond, cancel)
	if _, err := c.FetchInbox(ctx, nil, nil, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

// The client keeps how many requests GitHub said were left, for the sync's
// log line.
func TestRateLeft(t *testing.T) {
	c, err := gh.NewWith(api.ClientOptions{Host: "github.com", AuthToken: "test", Transport: roundTrip(func(r *http.Request) *http.Response {
		resp := reply(200, `{"data":{"viewer":{"login":"me"}}}`)
		resp.Header.Set("X-RateLimit-Remaining", "4321")
		return resp
	})})
	if err != nil {
		t.Fatal(err)
	}
	if n := c.RateLeft(); n != -1 {
		t.Fatalf("before any request: %d", n)
	}
	if _, err := c.Viewer(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := c.RateLeft(); n != 4321 {
		t.Fatalf("rate left: %d", n)
	}
}
