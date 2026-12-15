// Package core is prowl without a UI: it syncs and classifies the inbox,
// acts on pull requests and runs agent reviews. The TUI and `prowl watch`
// are clients of it.
package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tmstorm/prowl/internal/agent"
	"github.com/tmstorm/prowl/internal/config"
	"github.com/tmstorm/prowl/internal/gh"
	"github.com/tmstorm/prowl/internal/inbox"
	"github.com/tmstorm/prowl/internal/platform"
	"github.com/tmstorm/prowl/internal/slack"
	"github.com/tmstorm/prowl/internal/store"
)

// Core is safe for use from several goroutines. Calls to GitHub never hold
// its lock.
type Core struct {
	gh *gh.Client
	st *store.Store

	syncing   sync.Mutex    // one sync at a time
	reacting  sync.Mutex    // one pass over the Slack emoji at a time
	reactWake chan struct{} // wakes Run to bring the Slack emoji in step
	syncWake  chan struct{} // wakes Run to sync now

	mu          sync.Mutex
	cfg         config.Config
	cfgMod      time.Time // the config file's mtime when last read or written
	accounts    []Account
	inbox       classified
	peek        map[string]bool  // search filters whose open PRs are fetched this session, e.g. "repo:o/api"
	opened      map[string]prRef // PRs opened by link this session, kept through syncs
	extras      map[string]bool  // the PRs in the inbox only because they were opened or peeked
	peeked      map[string]bool  // the extras a peek found, classified as if their repo were watched
	runs        map[string][]*Review
	extJobs     map[string][]ExtensionJob   // each PR's newest job of each on-demand extension
	drafted     map[string]store.Review     // agent drafts on their way out, as prowl wrote them
	unsent      map[string]Draft            // reviews that failed to post, by PR, until reopened
	shared      map[string]inbox.Share      // PRs shared in Slack, as of the last sync
	reactions   map[string]string           // Slack reactions on your PRs, as of the last sync
	slackLinks  map[string]string           // the Slack message that shared each PR, as of the last sync
	slackShares map[string]store.SlackShare // each shared PR's newest share by someone else
	candidates  map[string][]Candidate      // who can review, by repo, for the session

	slack      *slack.Client     // nil when you aren't signed in to Slack
	slackErr   error             // why the last sync couldn't read Slack
	slackMe    string            // your Slack user ID, once known; set under mu by a sync
	slackUsers []slack.User      // the workspace's people, read once
	slackWho   string            // who you are signed in as, e.g. "sam in Acme"
	slackTeam  string            // your Slack workspace ID
	slackApp   bool              // the Slack app opens slack:// links
	activity   []ChannelActivity // your channels and their PR links, read once
	dmLinks    int               // PR links that reached you in DMs, with activity

	updateStep  string    // what a running update is doing, "" when none runs
	updateRetry time.Time // a failed background install waits until then to try again

	serviceOnce   sync.Once
	service       bool           // prowl watch runs at login
	watch         bool           // this process is prowl watch
	role          *platform.Lock // held while this process does the background work
	beat          time.Time      // when this prowl watch last said it runs
	behind        bool           // a sync or reload ran without the role since the last one with it
	synced        bool           // a sync finished in this process
	pendingSeen   map[string]bool
	reminded      string // the logins due as last notified
	restartFailed bool   // a restart into an update didn't start, and you were told
	restarting    bool   // this prowl watch gave the role up to restart, so it stops saying it runs

	summaries     map[string]store.Summary
	summarizing   map[string]bool
	summaryFailed map[string]string // PR -> the head commit its summary failed on

	events chan Event
}

type prRef struct {
	repo string
	n    int
}

// Inbox is the classified inbox as of the last sync.
type Inbox struct {
	Items   []PR
	Snoozed map[string]time.Time
	Viewer  string
	At      time.Time
}

// synced is a sync's answer as it is saved: GitHub's inbox, and what Slack
// says about its PRs.
type synced struct {
	gh.Inbox
	Shared     map[string]inbox.Share
	Reactions  map[string]string
	SlackLinks map[string]string
}

// classified is the inbox as core keeps it.
type classified struct {
	Items   []inbox.Item
	Snoozed map[string]time.Time
	Viewer  string
	Teams   []string // your teams, for classifying a single PR later
	At      time.Time
}

// Bucket is an inbox section. It is the classifier's own type, with its
// order and names.
type Bucket = inbox.Bucket

const (
	NeedsReview     = inbox.NeedsReview
	ReReview        = inbox.ReReview
	Addressed       = inbox.Addressed
	Activity        = inbox.Activity
	TeamRequest     = inbox.TeamRequest
	Mine            = inbox.Mine
	WaitingOnAuthor = inbox.WaitingOnAuthor
	Approved        = inbox.Approved
	Involved        = inbox.Involved
	ReApprove       = inbox.ReApprove
	Unclaimed       = inbox.Unclaimed
	Watching        = inbox.Watching
	Recheck         = inbox.Recheck
	Local           = inbox.Local
	Shared          = inbox.Shared
)

// Why is the reason a PR is in its bucket, as a code: compare it, not
// Reason, whose wording can change.
type Why = inbox.Why

// The reasons a PR is in its bucket.
const (
	WhyReviewRequested        = inbox.ReviewRequested
	WhyTeamReviewRequested    = inbox.TeamReviewRequested
	WhyAskedAgain             = inbox.AskedAgain
	WhyReRequested            = inbox.ReRequested
	WhyReviewDismissed        = inbox.ReviewDismissed
	WhyChangeRequestDismissed = inbox.ChangeRequestDismissed
	WhyAuthorPushed           = inbox.AuthorPushed
	WhyAuthorReplied          = inbox.AuthorReplied
	WhyCommented              = inbox.Commented
	WhyRepliedInThread        = inbox.RepliedInThread
	WhyApprovalStands         = inbox.ApprovalStands
	WhyPushedSinceApproval    = inbox.PushedSinceApproval
	WhyYouRequestedChanges    = inbox.YouRequestedChanges
	WhyYouCommented           = inbox.YouCommented
	WhyYouApproved            = inbox.YouApproved
	WhyDraft                  = inbox.Draft
	WhyNobodyAsked            = inbox.NobodyAsked
	WhyWithOthers             = inbox.WithOthers
	WhyMentioned              = inbox.Mentioned
	WhyNewFeedback            = inbox.NewFeedback
	WhyReadyToMerge           = inbox.ReadyToMerge
	WhyChangesRequested       = inbox.ChangesRequested
	WhyAwaitingReviewers      = inbox.AwaitingReviewers
	WhySharedInChannel        = inbox.SharedInChannel
	WhySentToYou              = inbox.SentToYou
	WhyLocalReview            = inbox.LocalReview
)

// PR is a pull request in the inbox, or a local branch reviewed before it
// has one, with where it sits in the inbox and why.
type PR struct {
	Key            string
	Repo, RepoName string // owner/name, and name alone
	Number         int    // 0 for a local review
	Title, Body    string
	URL            string
	Author         string
	Branch, Base   string
	HeadOid        string
	Draft          bool
	ReviewDecision string // APPROVED, CHANGES_REQUESTED, REVIEW_REQUIRED or ""
	Mergeable      string // MERGEABLE, CONFLICTING, UNKNOWN
	CI             string // the head commit's checks: SUCCESS, FAILURE, PENDING, ERROR, EXPECTED or ""
	Additions      int
	Deletions      int
	ChangedFiles   int
	CreatedAt      time.Time
	UpdatedAt      time.Time
	Milestone      Milestone       // zero when it has none
	Requests       []ReviewRequest // who is asked to review now
	Reviews        []PRReview

	Bucket               Bucket
	Why                  Why
	Reason               string    // Why for people, e.g. "re-requested, 2 commits since your review"
	Since                time.Time // when the ball landed in your court, or the state began
	ReviewStatus         string    // approved | changes requested | needs review | needs rebase | draft
	ChangedSinceApproval bool      // you approved and it changed since, but your approval still counts
	LastReviewedOid      string    // the commit you last reviewed, if any
	MyLastReview         *PRReview
	UnresolvedCount      int
	ThreadCount          int    // review threads, resolved or not
	SlackLink            string // the Slack message that shared it
	SlackReactions       string // on your PR: who reacted on its Slack share, e.g. "#reviews: Bob ✅"
}

// Local reports whether this is a local branch, not a pull request.
func (p PR) Local() bool { return p.Number == 0 }

// ReviewRequest is a person, or a team of the repo's org, asked to review.
type ReviewRequest struct {
	Login      string // a person's
	Team, Name string // a team's slug and name
}

// PRReview is a review on GitHub, by a person or a bot.
type PRReview struct {
	ID            string
	Author        Actor
	State         string // APPROVED, CHANGES_REQUESTED, COMMENTED, DISMISSED, PENDING
	PreviousState string // what a DISMISSED review was, when known
	SubmittedAt   time.Time
	Body          string
}

// Actor is a GitHub account. A deleted one is "ghost", and counts as a bot.
type Actor struct {
	Login string
	Bot   bool // an app, Actions, a [bot] login, or in the bots setting
}

func actorOf(a *gh.Actor, bots map[string]bool) Actor {
	return Actor{Login: a.Name(), Bot: a.IsBot(bots)}
}

func prReviewOf(r gh.Review, bots map[string]bool) PRReview {
	return PRReview{ID: r.ID, Author: actorOf(r.Author, bots), State: r.State, PreviousState: r.PreviousState,
		SubmittedAt: r.SubmittedAt, Body: r.Body}
}

func prsOf(items []inbox.Item, bots map[string]bool) []PR {
	out := make([]PR, 0, len(items))
	for _, it := range items {
		out = append(out, prOf(it, bots))
	}
	return out
}

func prOf(it inbox.Item, bots map[string]bool) PR {
	pr := it.PR
	p := PR{Key: pr.Key(), Repo: pr.Repository.NameWithOwner, RepoName: pr.Repository.Name, Number: pr.Number,
		Title: pr.Title, Body: pr.Body, URL: pr.URL, Author: pr.Author.Name(), Branch: pr.HeadRefName,
		Base: pr.BaseRefName, HeadOid: pr.HeadRefOid, Draft: pr.IsDraft, ReviewDecision: pr.ReviewDecision,
		Mergeable: pr.Mergeable, CI: pr.CIState(), Additions: pr.Additions, Deletions: pr.Deletions,
		ChangedFiles: pr.ChangedFiles, CreatedAt: pr.CreatedAt, UpdatedAt: pr.UpdatedAt,
		Bucket: it.Bucket, Why: it.Why, Reason: it.Reason, Since: it.Since, ReviewStatus: it.ReviewStatus,
		ChangedSinceApproval: it.ChangedSinceApproval, LastReviewedOid: it.LastReviewedOid,
		UnresolvedCount: it.UnresolvedCount, ThreadCount: it.ThreadCount, SlackLink: it.SlackLink, SlackReactions: it.SlackReactions}
	if m := pr.Milestone; m != nil {
		p.Milestone.Title = m.Title
		if m.DueOn != nil {
			p.Milestone.Due = *m.DueOn
		}
	}
	if it.SharedToo != "" {
		p.Reason += " · " + it.SharedToo
	}
	for _, rr := range pr.ReviewRequests.Nodes {
		r := rr.RequestedReviewer
		p.Requests = append(p.Requests, ReviewRequest{Login: r.Login, Team: r.Slug, Name: r.Name})
	}
	for _, r := range pr.Reviews.Nodes {
		p.Reviews = append(p.Reviews, prReviewOf(r, bots))
	}
	if it.MyLastReview != nil {
		r := prReviewOf(*it.MyLastReview, bots)
		p.MyLastReview = &r
	}
	return p
}

// New starts from the inbox saved by the last sync, if any, so a UI can
// draw it at once while the first sync runs.
func New(cfg config.Config, c *gh.Client, st *store.Store) *Core {
	co := &Core{gh: c, st: st, cfg: cfg, cfgMod: config.ModTime(), accounts: accountList(cfg), events: make(chan Event, 64),
		reactWake: make(chan struct{}, 1), syncWake: make(chan struct{}, 1)}
	co.loadRuns()
	co.summaries = map[string]store.Summary{}
	if sums, err := st.Summaries(); err == nil {
		for key, sum := range sums {
			co.summaries[key] = *sum
		}
	}
	if in, at := co.savedInbox(); in != nil {
		items := co.classify(in)
		snoozed, _ := st.Snoozed(heads(items))
		co.install(in, items, snoozed, extraPRs{}, nil, at)
	}
	return co
}

// savedInbox is the inbox the last sync with the role saved, and when, or
// nil.
func (co *Core) savedInbox() (*synced, time.Time) {
	data, at, err := co.st.LastInbox()
	if err != nil || data == nil {
		return nil, time.Time{}
	}
	var in synced
	if json.Unmarshal(data, &in) != nil {
		return nil, time.Time{}
	}
	return &in, at
}

// install makes items the inbox, with extras (PRs opened by link or found
// by a peek) beside them.
func (co *Core) install(in *synced, items []inbox.Item, snoozed map[string]time.Time, extras extraPRs, shares map[string]store.SlackShare, at time.Time) {
	co.mu.Lock()
	defer co.mu.Unlock()
	co.shared, co.slackShares, co.reactions, co.slackLinks = in.Shared, shares, in.Reactions, in.SlackLinks
	co.inbox = classified{Items: items, Snoozed: snoozed, Viewer: in.Viewer, Teams: in.Teams, At: at}
	co.extras, co.peeked = map[string]bool{}, map[string]bool{}
	co.inbox.Items = co.withLocals(co.withExtras(items, extras, in.Viewer))
}

// setConfig replaces the config without saving it. UpdateConfig saves.
func (co *Core) setConfig(cfg config.Config) {
	accts := accountList(cfg)
	co.mu.Lock()
	defer co.mu.Unlock()
	for i := range accts {
		for _, old := range co.accounts {
			if old.Key == accts[i].Key {
				accts[i].Auth = old.Auth
			}
		}
	}
	co.cfg, co.accounts = cfg, accts
}

// Inbox returns a copy of the current inbox.
func (co *Core) Inbox() Inbox {
	co.mu.Lock()
	defer co.mu.Unlock()
	return Inbox{Items: prsOf(co.inbox.Items, co.cfg.BotSet()), Snoozed: maps.Clone(co.inbox.Snoozed),
		Viewer: co.inbox.Viewer, At: co.inbox.At}
}

// PeekRepo fetches every open PR of repo (owner/name) on each sync this
// session, as if it were watched, for this process alone: they are never
// saved, notified or given Slack emoji.
func (co *Core) PeekRepo(repo string) {
	co.mu.Lock()
	defer co.mu.Unlock()
	co.addPeek("repo:" + repo)
}

// PeekAuthor fetches every open PR login has in your orgs on each sync this
// session, the way PeekRepo does.
func (co *Core) PeekAuthor(login string) {
	co.mu.Lock()
	defer co.mu.Unlock()
	filter := "author:" + login
	if slices.ContainsFunc(co.inbox.Items, func(it inbox.Item) bool {
		return it.PR.Author.Name() == login && it.PR.Author.Typename == "Bot"
	}) {
		filter = "author:app/" + strings.TrimSuffix(login, "[bot]")
	}
	co.addPeek(filter)
}

// PeekMilestone fetches every open PR in a milestone in your orgs on each
// sync this session, the way PeekRepo does. A milestone belongs to one
// repo, so this finds the ones with the same title in every repo, in any
// case.
func (co *Core) PeekMilestone(title string) {
	co.mu.Lock()
	defer co.mu.Unlock()
	co.addPeek(`milestone:"` + title + `"`)
}

// addPeek adds a search filter to fetch on each sync. co.mu is held.
func (co *Core) addPeek(filter string) {
	if co.peek == nil {
		co.peek = map[string]bool{}
	}
	co.peek[filter] = true
}

// Unpeek stops fetching what PeekRepo, PeekAuthor and PeekMilestone added.
func (co *Core) Unpeek() {
	co.mu.Lock()
	defer co.mu.Unlock()
	co.peek = nil
}

// Open fetches a PR outside the inbox (a link from Slack, say) and keeps it
// in the inbox for the rest of the session.
func (co *Core) Open(ctx context.Context, repo string, n int) (PR, error) {
	pr, err := co.gh.PR(ctx, repo, n)
	if err != nil {
		return PR{}, fmt.Errorf("open %s#%d: %w", repo, n, err)
	}
	co.mu.Lock()
	defer co.mu.Unlock()
	if co.opened == nil {
		co.opened = map[string]prRef{}
	}
	co.opened[pr.Key()] = prRef{repo, n}
	co.inbox.Items = co.withExtras(co.inbox.Items, extraPRs{opened: []gh.PR{*pr}}, co.inbox.Viewer)
	if it, ok := co.item(pr.Key()); ok {
		return prOf(it, co.cfg.BotSet()), nil
	}
	return PR{}, fmt.Errorf("open %s#%d: not classified", repo, n)
}

// Refresh syncs the inbox with GitHub. With the role (see Run) it is the
// sync everyone sees: it reads Slack, saves the inbox, measures what changed
// since the last such sync, notifies it and brings the Slack emoji in step.
// It returns those changes: PRs that newly need you, moved section, or were
// pushed to while addressed, and your own PRs that moved, snoozed ones left
// out; before the first sync ever, every such PR is a change. A process
// that isn't prowl watch leaves its first sync's changes to the screen.
// Without the role it fetches for this process's screen alone, with what
// Slack said at the last sync with it, and returns nothing.
func (co *Core) Refresh(ctx context.Context) (_ []PR, err error) {
	co.syncing.Lock()
	defer co.syncing.Unlock()
	start := time.Now()
	co.mu.Lock()
	hold := co.role != nil
	co.behind = co.behind || !hold
	cfg, watch, first := co.cfg, co.watch, !co.synced
	peek, scopes := slices.Collect(maps.Keys(co.peek)), co.peekScopes()
	opened := slices.Collect(maps.Values(co.opened))
	sl := co.slack
	slackOn := sl != nil && co.authErr("slack") == nil
	var known []string
	for _, it := range co.inbox.Items {
		if !co.extras[it.PR.Key()] && !it.PR.Local() {
			known = append(known, it.PR.ID)
		}
	}
	co.mu.Unlock()
	defer func() {
		took := time.Since(start).Round(100 * time.Millisecond)
		if err != nil {
			slog.Warn("sync failed", "took", took, "role", hold, "err", err)
			return
		}
		co.mu.Lock()
		n := len(co.inbox.Items)
		co.mu.Unlock()
		slog.Info("synced", "prs", n, "took", took, "role", hold, "github_rate_left", co.gh.RateLeft())
	}()

	var kept []store.SlackShare
	if sl != nil {
		kept, _ = co.st.SlackShares()
	}
	var keep []string
	for _, s := range newestShares(cfg, co.slackMe, kept) {
		keep = append(keep, s.PRID)
	}
	var extras extraPRs
	var fetching sync.WaitGroup
	fetching.Go(func() { extras = co.fetchExtras(ctx, opened, peek, scopes) })
	var newlyShared []gh.PR
	var slackErr error
	switch {
	case slackOn && hold:
		fetching.Go(func() { newlyShared, slackErr = co.syncSlack(ctx, sl, cfg, kept) })
	case slackOn:
		fetching.Go(func() { slackErr = co.slackIdentity(ctx, sl) })
	}
	fetched, err := co.gh.FetchInbox(ctx, cfg.Orgs, cfg.WatchRepos, known, keep)
	fetching.Wait()
	if err != nil {
		return nil, fmt.Errorf("refresh: %w", err)
	}
	in := &synced{Inbox: *fetched}
	var shares map[string]store.SlackShare
	if sl != nil {
		shares = co.withShares(in, cfg, newlyShared)
	}
	if slackOn && hold {
		var err error
		in.Reactions, err = co.reactionsOnYours(ctx, sl, cfg, in)
		slackErr = errors.Join(slackErr, err)
	} else {
		co.mu.Lock()
		in.Reactions = co.reactions
		co.mu.Unlock()
	}
	items := co.classify(in)
	var changes []inbox.Item
	if hold {
		if data, err := json.Marshal(in); err == nil {
			logErr("save inbox", co.st.SaveInbox(data, time.Now()))
		}
		prev, err := co.st.AllStates()
		if err != nil {
			return nil, fmt.Errorf("refresh: %w", err)
		}
		changes = changed(items, prev)
		if err := co.st.ReplaceStates(states(items)); err != nil {
			return nil, fmt.Errorf("refresh: %w", err)
		}
		co.pruneLocals()
		co.foldLocals(items, in.Viewer)
	}
	snoozed, err := co.st.Snoozed(heads(items))
	if err != nil {
		return nil, fmt.Errorf("refresh: %w", err)
	}
	co.install(in, items, snoozed, extras, shares, time.Now())
	if hold && slackOn && slackErr == nil {
		slackErr = co.reconcileReactions(ctx, sl)
	}
	if slack.LoggedOut(slackErr) {
		co.setLoggedOut("slack")
		slackErr = nil
	}
	logErr("slack sync", slackErr)
	co.mu.Lock()
	co.slackErr, co.synced = slackErr, true
	if hold {
		co.behind = false
	}
	co.mu.Unlock()
	changes = slices.DeleteFunc(changes, func(it inbox.Item) bool { _, ok := snoozed[it.PR.Key()]; return ok })
	prs := prsOf(changes, cfg.BotSet())
	if watch || !first {
		notify(prs, cfg.NotifyTimeout.Duration)
	}
	return prs, nil
}

// follow takes up the inbox the process with the role saved, when this
// process doesn't have the role and the saved one is newer than its own.
// It reports whether it did.
func (co *Core) follow(ctx context.Context) bool {
	at := co.st.InboxAt()
	co.mu.Lock()
	newer := co.role == nil && at.After(co.inbox.At)
	co.mu.Unlock()
	if !newer {
		return false
	}
	co.syncing.Lock()
	defer co.syncing.Unlock()
	in, at := co.savedInbox()
	co.mu.Lock()
	if in == nil || co.role != nil || !at.After(co.inbox.At) {
		co.mu.Unlock()
		return false
	}
	co.behind = true
	cfg, shares := co.cfg, co.slackShares
	sl, me := co.slack, co.slackMe
	peek, scopes := slices.Collect(maps.Keys(co.peek)), co.peekScopes()
	opened := slices.Collect(maps.Values(co.opened))
	co.mu.Unlock()
	extras := co.fetchExtras(ctx, opened, peek, scopes)
	if sl != nil && me != "" {
		shares = co.withShares(in, cfg, nil)
	}
	items := co.classify(in)
	snoozed, _ := co.st.Snoozed(heads(items))
	co.install(in, items, snoozed, extras, shares, at)
	return true
}

// extraPRs are the PRs in the inbox beside the ones that involve you.
type extraPRs struct {
	opened []gh.PR // opened by link
	peeked []gh.PR // found by a peek
}

// peekScopes are the owners an author or milestone peek searches: your
// orgs, or without orgs the owners of the repos in your inbox, so a peek
// never searches all of GitHub. co.mu is held.
func (co *Core) peekScopes() []string {
	var out []string
	for _, org := range co.cfg.Orgs {
		out = append(out, "org:"+org)
	}
	if len(out) > 0 {
		return out
	}
	for _, it := range co.inbox.Items {
		if it.PR.Local() {
			continue
		}
		owner, _, _ := strings.Cut(it.PR.Repository.NameWithOwner, "/")
		if s := "user:" + owner; owner != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// fetchExtras fetches the PRs opened by link and every open PR the peeks
// find. A repo peek is searched as it is, and any other peek in each scope
// (see peekScopes).
func (co *Core) fetchExtras(ctx context.Context, opened []prRef, peek, scopes []string) extraPRs {
	var searches []string
	for _, f := range peek {
		if strings.HasPrefix(f, "repo:") {
			searches = append(searches, f)
			continue
		}
		for _, scope := range scopes {
			searches = append(searches, scope+" "+f)
		}
	}
	byLink := make([]*gh.PR, len(opened))
	found := make([][]gh.PR, len(searches))
	var wg sync.WaitGroup
	for i, o := range opened {
		wg.Go(func() {
			var err error
			byLink[i], err = co.gh.PR(ctx, o.repo, o.n)
			logErr(fmt.Sprintf("fetch %s#%d", o.repo, o.n), err)
		})
	}
	for i, q := range searches {
		wg.Go(func() {
			var err error
			found[i], err = co.gh.SearchPRs(ctx, q)
			logErr("fetch "+q, err)
		})
	}
	wg.Wait()
	var out extraPRs
	for _, pr := range byLink {
		if pr != nil && pr.State == "OPEN" {
			out.opened = append(out.opened, *pr)
		}
	}
	for _, prs := range found {
		out.peeked = append(out.peeked, prs...)
	}
	return out
}

func (co *Core) classify(in *synced) []inbox.Item {
	co.mu.Lock()
	opt := co.options(in.Shared, in.Reactions, in.SlackLinks)
	co.mu.Unlock()
	return inbox.Classify(&in.Inbox, opt)
}

// options classify with the settings and what Slack says about the PRs.
// co.mu is held.
func (co *Core) options(shared map[string]inbox.Share, reactions, links map[string]string) inbox.Options {
	return inbox.Options{Bots: co.cfg.BotSet(), RecheckAfterPush: co.cfg.RecheckAfterPush, Shared: shared, Reactions: reactions, SlackLinks: links}
}

// withExtras adds PRs opened by link or found by a peek to items, unless a
// sync already brought them in, and marks them extras. co.mu is held.
func (co *Core) withExtras(items []inbox.Item, prs extraPRs, viewer string) []inbox.Item {
	have := map[string]bool{}
	for _, it := range items {
		have[it.PR.Key()] = true
	}
	fresh := func(prs []gh.PR) []gh.PR {
		var add []gh.PR
		for _, pr := range prs {
			if !have[pr.Key()] {
				have[pr.Key()] = true
				add = append(add, pr)
			}
		}
		return add
	}
	peeked, opened := fresh(prs.peeked), fresh(prs.opened)
	if co.extras == nil {
		co.extras = map[string]bool{}
	}
	if co.peeked == nil {
		co.peeked = map[string]bool{}
	}
	opt := co.options(co.shared, co.reactions, co.slackLinks)
	watched := co.watched()
	for _, pr := range peeked {
		co.extras[pr.Key()], co.peeked[pr.Key()] = true, true
		watched[pr.Repository.NameWithOwner] = true
	}
	if len(peeked) > 0 {
		items = append(items, inbox.Classify(&gh.Inbox{Viewer: viewer, Teams: co.inbox.Teams, Watched: watched, PRs: peeked}, opt)...)
	}
	for _, pr := range opened {
		co.extras[pr.Key()] = true
	}
	if len(opened) > 0 {
		items = append(items, inbox.Classify(&gh.Inbox{Viewer: viewer, Teams: co.inbox.Teams, Watched: co.watched(), PRs: opened}, opt)...)
	}
	return items
}

// watched is the repos in watch_repos, whose every open PR is in the inbox.
// co.mu is held.
func (co *Core) watched() map[string]bool {
	out := map[string]bool{}
	for _, r := range co.cfg.WatchRepos {
		out[r] = true
	}
	return out
}

// changed lists the PRs that need you (or are yours) and are new, moved
// section, or were pushed to while addressed. A Slack share isn't one: Slack
// already told you.
func changed(items []inbox.Item, prev map[string]store.PRState) []inbox.Item {
	var out []inbox.Item
	for _, it := range items {
		if !it.Bucket.NeedsMe() && it.Bucket != inbox.Mine || it.Bucket == inbox.Shared {
			continue
		}
		p, seen := prev[it.PR.Key()]
		if !seen || p.Bucket != int(it.Bucket) || p.Reason != it.Reason ||
			(it.Bucket == inbox.Addressed && p.HeadOid != it.PR.HeadRefOid) {
			out = append(out, it)
		}
	}
	return out
}

func states(items []inbox.Item) []store.PRState {
	out := make([]store.PRState, 0, len(items))
	for _, it := range items {
		out = append(out, store.PRState{
			Key: it.PR.Key(), Bucket: int(it.Bucket), Reason: it.Reason, HeadOid: it.PR.HeadRefOid,
		})
	}
	return out
}

func heads(items []inbox.Item) map[string]string {
	out := map[string]string{}
	for _, it := range items {
		out[it.PR.Key()] = it.PR.HeadRefOid
	}
	return out
}

// notify sends a desktop notification per change, or one summary when there
// are more than a few (the first sync ever, or catching up after a while).
func notify(changes []PR, timeout time.Duration) {
	changes = slices.DeleteFunc(slices.Clone(changes), func(it PR) bool {
		return it.Bucket == Mine && it.SlackReactions == "" && it.Why != WhyNewFeedback && it.Why != WhyReadyToMerge
	})
	if len(changes) > 3 {
		need := 0
		for _, it := range changes {
			if it.Bucket.NeedsMe() {
				need++
			}
		}
		platform.Notify("prowl", fmt.Sprintf("%d updates, %d PRs need you", len(changes), need), timeout)
		return
	}
	for _, it := range changes {
		title := fmt.Sprintf("%s: %s#%d", it.Bucket, it.RepoName, it.Number)
		platform.Notify(title, fmt.Sprintf("%s — %s\n%s", it.Author, it.Title, it.Reason), timeout)
	}
}

// PruneClosed deletes the review history, worktrees and refs of PRs that
// GitHub says are merged or closed. A PR missing from the inbox isn't enough:
// it may be in a repo only peeked at, so each is asked about. Run calls it
// after a sync, so a sync never waits for it.
func (co *Core) PruneClosed(ctx context.Context) {
	keys, err := co.st.ReviewedPRs()
	if err != nil {
		return
	}
	co.mu.Lock()
	open := heads(co.inbox.Items)
	co.mu.Unlock()
	co.pruneShares(ctx, open)
	for _, key := range keys {
		if _, ok := open[key]; ok {
			continue
		}
		repo, n, err := parseKey(key)
		if err != nil {
			continue
		}
		if pr, err := co.gh.PR(ctx, repo, n); err == nil && pr.State != "OPEN" {
			logErr("delete reviews of "+key, co.st.DeleteReviews(key))
			agent.RemoveReview(co.Config(), repo, n)
		}
	}
}

// PruneOrphans removes review worktrees and refs/prowl/* refs left for PRs
// prowl has no review of, in your checkouts and its own clones. A remote may
// spell the repo in other case than GitHub does, so keys match without case.
func (co *Core) PruneOrphans() {
	agent.PruneOrphans(co.Config(), func(repo string, n int) bool {
		keys, err := co.st.ReviewedPRs()
		want := gh.PRKey(repo, n)
		return err != nil || slices.ContainsFunc(keys, func(k string) bool { return strings.EqualFold(k, want) })
	})
}

// RefreshPR re-fetches one PR after you acted on it, so its section updates
// in about a second rather than at the next sync, which also lags behind
// GitHub by a few seconds. A merged or closed PR leaves the inbox.
func (co *Core) RefreshPR(ctx context.Context, key string) error {
	repo, n, err := parseKey(key)
	if err != nil {
		return fmt.Errorf("refresh: %w", err)
	}
	pr, err := co.gh.PR(ctx, repo, n)
	if err != nil {
		return fmt.Errorf("refresh %s: %w", key, err)
	}
	co.mu.Lock()
	defer co.mu.Unlock()
	i := slices.IndexFunc(co.inbox.Items, func(it inbox.Item) bool { return it.PR.Key() == key })
	switch {
	case i < 0:
	case pr.State != "OPEN":
		co.inbox.Items = slices.Delete(co.inbox.Items, i, i+1)
	default:
		co.inbox.Items[i] = co.reclassify(*pr)
	}
	return nil
}

// reclassify is the inbox item for one PR as it is now. co.mu is held.
func (co *Core) reclassify(pr gh.PR) inbox.Item {
	watched := co.watched()
	if co.peeked[pr.Key()] {
		watched[pr.Repository.NameWithOwner] = true
	}
	in := &gh.Inbox{Viewer: co.inbox.Viewer, Teams: co.inbox.Teams, Watched: watched, PRs: []gh.PR{pr}}
	return inbox.Classify(in, co.options(co.shared, co.reactions, co.slackLinks))[0]
}

// A prowl watch says it runs every watchBeat, and counts as running for
// watchFresh after it last did, so a restart into an update keeps its claim.
const (
	watchBeat  = 10 * time.Second
	watchFresh = 30 * time.Second
)

// Watching makes this process `prowl watch`, which is favored for the
// background work (see Run). It says it runs, then waits until it holds the
// role: a UI that has it hands it over between syncs. Then it brings the
// installed service up to date with this prowl, which an update may have
// changed. waiting, when not nil,
// is called once if it has to wait. It returns ctx's error if ctx ends first.
func (co *Core) Watching(ctx context.Context, waiting func()) error {
	if err := os.MkdirAll(config.DataDir(), 0o700); err != nil {
		return fmt.Errorf("watch: %w", err)
	}
	co.mu.Lock()
	co.watch, co.restarting = true, false
	co.mu.Unlock()
	for told := false; ; told = true {
		if err := co.st.SetWatcher(os.Getpid(), time.Now()); err != nil {
			return fmt.Errorf("watch: %w", err)
		}
		l, err := platform.TryLock(watchLock())
		if err == nil {
			co.mu.Lock()
			co.role, co.beat = l, time.Now()
			co.mu.Unlock()
			co.refreshService()
			return nil
		}
		if !errors.Is(err, platform.ErrLocked) {
			return fmt.Errorf("watch: %w", err)
		}
		if !told && waiting != nil {
			waiting()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// refreshService brings the installed service up to date with this prowl,
// when it runs this prowl and is as prowl last wrote it.
func (co *Core) refreshService() {
	exe, last := LaunchPath(), co.st.ServiceSum()
	sum, done, err := platform.RefreshService(exe, last)
	if sum != last {
		logErr("remember the background service", co.st.SetServiceSum(sum))
	}
	switch {
	case errors.Is(err, platform.ErrOtherProwl):
		slog.Info("the background service runs another prowl; prowl service install points it at this one", "exe", exe)
	case errors.Is(err, platform.ErrEdited):
		slog.Info("the background service was edited since prowl wrote it, so prowl leaves it; prowl service install writes it again", "exe", exe)
	case err != nil:
		logErr("refresh the background service", err)
	case done:
		slog.Info("refreshed the background service", "exe", exe)
	}
}

// StopWatching gives the role up and says this prowl watch no longer runs,
// so a UI takes the background work on at once.
func (co *Core) StopWatching() {
	co.releaseRole()
	logErr("clear watcher", co.st.SetWatcher(0, time.Time{}))
}

// Restarting gives the role up for a restart into an updated prowl, still
// saying this prowl watch runs, so no UI takes the work on in between. It
// says so again once a sync in progress let it give the role up, so the
// time the restart has to start counts from then.
func (co *Core) Restarting() {
	co.mu.Lock()
	co.restarting = true
	co.mu.Unlock()
	logErr("record watcher", co.st.SetWatcher(os.Getpid(), time.Now()))
	co.releaseRole()
	logErr("record watcher", co.st.SetWatcher(os.Getpid(), time.Now()))
}

// Started waits for the prowl watch a restart started to say it runs, after
// since, and reports whether it did. It gives up a beat before this
// watcher's own record goes stale, so no UI takes the role while it takes
// it back. Only Windows starts a new process to restart; elsewhere prowl
// replaces itself. The first time one doesn't start, it sends a desktop
// notification.
func (co *Core) Started(ctx context.Context, since time.Time) bool {
	deadline := since.Add(watchFresh - watchBeat)
	for {
		if pid, at := co.st.Watcher(); pid != 0 && pid != os.Getpid() && !at.Before(since.Truncate(time.Second)) {
			return true
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(250 * time.Millisecond):
		}
	}
	co.mu.Lock()
	told := co.restartFailed
	co.restartFailed = true
	co.mu.Unlock()
	slog.Warn("the updated prowl didn't start; this one keeps running")
	if !told {
		platform.Notify("prowl", "The updated prowl watch didn't start, so the old one keeps running. prowl logs says why.", co.Config().NotifyTimeout.Duration)
	}
	return false
}

// WatchRunning reports whether another process is `prowl watch`.
func (co *Core) WatchRunning() bool {
	co.mu.Lock()
	watch := co.watch
	co.mu.Unlock()
	pid, at := co.st.Watcher()
	return !watch && pid != 0 && time.Since(at) < watchFresh
}

// claimRole keeps the role where it belongs, once a second from Run. prowl
// watch says it still runs. A UI takes the role when no prowl watch runs and
// no other process has it, syncing at once if it fell behind without it, and
// hands it over when a prowl watch starts.
func (co *Core) claimRole() {
	co.mu.Lock()
	watch, held, beat, restarting := co.watch, co.role != nil, co.beat, co.restarting
	co.mu.Unlock()
	switch {
	case watch:
		if !restarting && time.Since(beat) >= watchBeat {
			logErr("record watcher", co.st.SetWatcher(os.Getpid(), time.Now()))
			co.mu.Lock()
			co.beat = time.Now()
			co.mu.Unlock()
		}
	case held:
		if co.WatchRunning() {
			co.releaseRole()
			slog.Info("handed the background work to prowl watch")
		}
	case !co.WatchRunning():
		logErr("make the data dir", os.MkdirAll(config.DataDir(), 0o700))
		l, err := platform.TryLock(watchLock())
		if err != nil {
			if !errors.Is(err, platform.ErrLocked) {
				logErr("take the background work", err)
			}
			return
		}
		co.mu.Lock()
		co.role = l
		behind := co.behind
		co.mu.Unlock()
		slog.Info("doing the background work")
		if behind {
			select {
			case co.syncWake <- struct{}{}:
			default:
			}
		}
	}
}

// releaseRole gives the role up between syncs and passes over the Slack
// emoji, never during one.
func (co *Core) releaseRole() {
	co.syncing.Lock()
	defer co.syncing.Unlock()
	co.reacting.Lock()
	defer co.reacting.Unlock()
	co.mu.Lock()
	defer co.mu.Unlock()
	if co.role != nil {
		co.role.Unlock()
		co.role = nil
	}
}

// holdsRole reports whether this process does the background work.
func (co *Core) holdsRole() bool {
	co.mu.Lock()
	defer co.mu.Unlock()
	return co.role != nil
}

func watchLock() string { return filepath.Join(config.DataDir(), "watch.lock") }

// Config is the config core works with.
func (co *Core) Config() config.Config {
	co.mu.Lock()
	defer co.mu.Unlock()
	return co.cfg
}

// WatchRepo adds repo (owner/name) to watch_repos, or removes it, and saves the
// config. The next Refresh fetches every open PR in a watched repo.
func (co *Core) WatchRepo(repo string, on bool) error {
	_, err := co.UpdateConfig(func(c *config.Config) error {
		c.WatchRepos = slices.DeleteFunc(c.WatchRepos, func(r string) bool { return r == repo })
		if on {
			c.WatchRepos = append(c.WatchRepos, repo)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("watch %s: %w", repo, err)
	}
	return nil
}

// Snooze hides a PR for d, or until its author pushes.
func (co *Core) Snooze(key string, d time.Duration) error {
	co.mu.Lock()
	defer co.mu.Unlock()
	it, ok := co.item(key)
	if !ok {
		return fmt.Errorf("snooze %s: not in the inbox", key)
	}
	if err := co.st.Snooze(key, it.PR.HeadRefOid, d); err != nil {
		return err
	}
	if co.inbox.Snoozed == nil {
		co.inbox.Snoozed = map[string]time.Time{}
	}
	co.inbox.Snoozed[key] = time.Now().Add(d)
	return nil
}

// Unsnooze brings a snoozed PR back.
func (co *Core) Unsnooze(key string) error {
	co.mu.Lock()
	defer co.mu.Unlock()
	if err := co.st.Unsnooze(key); err != nil {
		return err
	}
	delete(co.inbox.Snoozed, key)
	return nil
}

// MarkViewed records that you are looking at a PR and returns when you
// last did (zero if never), so a UI can fold what you have already read.
func (co *Core) MarkViewed(key string) (time.Time, error) {
	return co.st.MarkViewed(key)
}

// RequestReviews asks people and teams to review a PR, or to review it
// again. Each name is a login or org/team.
func (co *Core) RequestReviews(ctx context.Context, key string, names []string) error {
	repo, n, err := parseKey(key)
	if err != nil {
		return fmt.Errorf("request reviews: %w", err)
	}
	var logins, teams []string
	for _, name := range names {
		name = strings.TrimPrefix(strings.TrimSpace(name), "@")
		switch _, team, ok := strings.Cut(name, "/"); {
		case name == "":
		case ok:
			teams = append(teams, team)
		default:
			logins = append(logins, name)
		}
	}
	if len(logins)+len(teams) == 0 {
		return fmt.Errorf("request reviews on %s: name someone", key)
	}
	return co.gh.RequestReviewers(ctx, repo, n, logins, teams)
}

// Candidate is someone who can be asked to review: a login, or org/team for
// a team.
type Candidate struct {
	Login string
	Name  string
	Team  bool
}

// ReviewCandidates lists who can be asked to review the PR: people who can
// be assigned in its repo, then its org's teams. It asks GitHub once per repo
// per session.
func (co *Core) ReviewCandidates(ctx context.Context, key string) ([]Candidate, error) {
	repo, _, err := parseKey(key)
	if err != nil {
		return nil, fmt.Errorf("reviewers: %w", err)
	}
	co.mu.Lock()
	cached, ok := co.candidates[repo]
	co.mu.Unlock()
	if ok {
		return cached, nil
	}
	found, err := co.gh.ReviewCandidates(ctx, repo)
	if err != nil {
		return nil, err
	}
	out := candidates(found)
	co.mu.Lock()
	if co.candidates == nil {
		co.candidates = map[string][]Candidate{}
	}
	co.candidates[repo] = out
	co.mu.Unlock()
	return out, nil
}

// SuggestedReviewers are the people GitHub suggests for the PR, from the code
// owners and recent authors of the files it changes.
func (co *Core) SuggestedReviewers(ctx context.Context, key string) ([]Candidate, error) {
	repo, n, err := parseKey(key)
	if err != nil {
		return nil, fmt.Errorf("suggested reviewers: %w", err)
	}
	found, err := co.gh.SuggestedReviewers(ctx, repo, n)
	return candidates(found), err
}

func candidates(found []gh.Candidate) []Candidate {
	var out []Candidate
	for _, c := range found {
		out = append(out, Candidate(c))
	}
	return out
}

// Claim requests you as a reviewer on GitHub, for a PR shared without
// asking you (a link in Slack, say).
func (co *Core) Claim(ctx context.Context, key string) error {
	repo, n, err := parseKey(key)
	if err != nil {
		return fmt.Errorf("claim: %w", err)
	}
	co.mu.Lock()
	me := co.inbox.Viewer
	co.mu.Unlock()
	return co.gh.RequestReviewers(ctx, repo, n, []string{me}, nil)
}

// parseKey splits a PR key (owner/name#number).
func parseKey(key string) (repo string, n int, err error) {
	repo, num, _ := strings.Cut(key, "#")
	if n, err = strconv.Atoi(num); err != nil {
		return "", 0, fmt.Errorf("bad PR key %q: %w", key, err)
	}
	return repo, n, nil
}

// logErr logs what failed when prowl carries on without it.
func logErr(what string, err error) {
	if err != nil {
		slog.Warn(what+" failed", "err", err)
	}
}

// item is the inbox item for key. co.mu is held.
func (co *Core) item(key string) (inbox.Item, bool) {
	i := slices.IndexFunc(co.inbox.Items, func(it inbox.Item) bool { return it.PR.Key() == key })
	if i < 0 {
		return inbox.Item{}, false
	}
	return co.inbox.Items[i], true
}

// Diff fetches a PR's diff, or with sinceReview only what changed since
// your last review.
func (co *Core) Diff(ctx context.Context, key string, sinceReview bool) (string, error) {
	if l, err := co.local(key); err == nil {
		return localDiff(l), nil
	}
	co.mu.Lock()
	it, ok := co.item(key)
	co.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("diff %s: not in the inbox", key)
	}
	pr := it.PR
	var diff string
	var err error
	if sinceReview {
		diff, err = co.gh.CompareDiff(ctx, pr.Repository.NameWithOwner, it.LastReviewedOid, pr.HeadRefOid)
	} else {
		diff, err = co.gh.PRDiff(ctx, pr.Repository.NameWithOwner, pr.Number)
	}
	return diff, err
}

// checkLogLines is how much of a failed job's log CheckLog returns.
const checkLogLines = 40

// CheckLog is the end of a failed GitHub Actions check's log, and the step
// that failed, for a check from Detail with a JobID.
func (co *Core) CheckLog(ctx context.Context, key string, jobID int64) (step string, lines []string, err error) {
	repo, _, err := parseKey(key)
	if err != nil {
		return "", nil, fmt.Errorf("check log: %w", err)
	}
	return co.gh.JobLogTail(ctx, repo, jobID, checkLogLines)
}

// SetFileViewed ticks or clears GitHub's "Viewed" box on a file of a PR.
func (co *Core) SetFileViewed(ctx context.Context, key, path string, viewed bool) error {
	co.mu.Lock()
	it, ok := co.item(key)
	co.mu.Unlock()
	if !ok {
		return fmt.Errorf("mark %s viewed: %s is not in the inbox", path, key)
	}
	return co.gh.SetFileViewed(ctx, it.PR.ID, path, viewed)
}

// Reply answers a review thread.
func (co *Core) Reply(ctx context.Context, threadID, body string) error {
	return co.gh.ReplyToThread(ctx, threadID, body)
}

// Resolve resolves a review thread, or reopens it.
func (co *Core) Resolve(ctx context.Context, threadID string, resolved bool) error {
	return co.gh.ResolveThread(ctx, threadID, resolved)
}

// OrgMembers lists every member (login) of your orgs, e.g. to pick an author
// to peek at. A failing org is skipped.
func (co *Core) OrgMembers(ctx context.Context) []string {
	var all []string
	for _, org := range co.Config().Orgs {
		if people, err := co.gh.OrgMembers(ctx, org); err == nil {
			for _, p := range people {
				all = append(all, p.Login)
			}
		}
	}
	return all
}

// Milestone is a milestone by its title, across the repos that have one by
// that name. Due is the earliest of their due dates, zero when none has one.
type Milestone struct {
	Title string
	Due   time.Time
}

// OrgMilestones lists the open milestones in your orgs' repos, one for each
// title in any case. A failing org is skipped.
func (co *Core) OrgMilestones(ctx context.Context) []Milestone {
	byTitle := map[string]*Milestone{}
	var out []*Milestone
	for _, org := range co.Config().Orgs {
		found, err := co.gh.OrgMilestones(ctx, org)
		if err != nil {
			continue
		}
		for _, f := range found {
			k := strings.ToLower(f.Title)
			m := byTitle[k]
			if m == nil {
				m = &Milestone{Title: f.Title}
				byTitle[k] = m
				out = append(out, m)
			}
			if f.DueOn != nil && (m.Due.IsZero() || f.DueOn.Before(m.Due)) {
				m.Due = *f.DueOn
			}
		}
	}
	all := make([]Milestone, len(out))
	for i, m := range out {
		all[i] = *m
	}
	return all
}

// OrgRepos lists every repo (owner/name) in your orgs, e.g. to pick one to
// peek at. A failing org is skipped.
func (co *Core) OrgRepos(ctx context.Context) []string {
	var all []string
	for _, org := range co.Config().Orgs {
		if repos, err := co.gh.OrgRepos(ctx, org); err == nil {
			all = append(all, repos...)
		}
	}
	return all
}
