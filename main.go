package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/glamour"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/term"

	"github.com/tmstorm/prowl/docs"
	"github.com/tmstorm/prowl/internal/agent"
	"github.com/tmstorm/prowl/internal/config"
	"github.com/tmstorm/prowl/internal/core"
	"github.com/tmstorm/prowl/internal/gh"
	"github.com/tmstorm/prowl/internal/logs"
	"github.com/tmstorm/prowl/internal/platform"
	"github.com/tmstorm/prowl/internal/skill"
	"github.com/tmstorm/prowl/internal/slack"
	"github.com/tmstorm/prowl/internal/store"
	"github.com/tmstorm/prowl/internal/tui"
)

const usage = `prowl — PR review queue

usage:
  prowl                 open the TUI
  prowl watch           send desktop notifications as PRs need you
  prowl service install | uninstall
                        run prowl watch at login
  prowl list [--json]   print what needs you
  prowl review [--detach] [--agent NAME[:PROFILE]]
                        review the branch checked out here; exits 2 on a must-fix
  prowl findings [PR] [--all] [--prompt] [--json] [--agent NAME[:PROFILE]]
                        print a PR's AI review findings, and on your own PR
                        what reviewers left on GitHub
  prowl dismiss N --reason TEXT [PR]
                        leave out finding N so the next review doesn't raise
                        it again; only you can dismiss a must-fix
  prowl skill install [--agent claude|codex] [DIR] | print | refresh
                        the prowl-findings skill for your coding agent
  prowl edits [--since 30d] [--repo NAME]
                        how you edited AI reviews before posting them
  prowl slack [--off]   sign in to Slack, or out
  prowl logs [--since 1h] [--run ID] [--path]
                        what prowl did and what went wrong
  prowl docs [TOPIC | PAGE SECTION]
                        read these docs
  prowl man DIR         write the man pages under DIR
  prowl schema          the JSON Schema a command reviewer's review matches
  prowl version         print the version, and the newer release when one is out
  prowl update          install the newest release
  prowl uninstall [--purge] [--yes]
                        remove what prowl put on this machine

prowl docs cli explains every command.
`

func main() {
	err := run(os.Args[1:])
	var code exitCode
	switch {
	case errors.As(err, &code):
		os.Exit(int(code))
	case err != nil:
		fmt.Fprintln(os.Stderr, "prowl:", err)
		os.Exit(1)
	}
}

// exitCode ends prowl with that status and no message, e.g. 2 for a review
// with must-fix findings.
type exitCode int

func (c exitCode) Error() string { return fmt.Sprintf("exit status %d", int(c)) }

func run(args []string) (err error) {
	if runtime.GOOS == "windows" {
		_ = os.Remove(core.OldBinary(core.Executable()))
	}
	ctx := context.Background()
	cmd, rest := "", []string(nil)
	if len(args) > 0 {
		cmd, rest = args[0], args[1:]
	}
	switch {
	case cmd == "-h" || cmd == "--help" || cmd == "help":
		fmt.Print(usage)
		return nil
	case slices.Contains(rest, "-h") || slices.Contains(rest, "--help"):
		return commandHelp(cmd)
	case cmd == "docs":
		return showDocs(args[1:])
	case cmd == "logs":
		return showLogs(rest)
	case cmd == "man":
		if len(rest) != 1 {
			return errors.New("usage: prowl man DIR")
		}
		return docs.WriteMan(rest[0], core.BuildVersion())
	}
	logs.Open(cmp.Or(cmd, "tui"))
	if cmd == "" || cmd == "watch" {
		slog.Info("started", "version", core.BuildVersion())
	}
	defer func() {
		var code exitCode
		if err != nil && !errors.As(err, &code) {
			slog.Error("failed", "cmd", cmp.Or(cmd, "tui"), "err", err)
		}
	}()
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	st, err := store.Open(config.DataDir())
	if err != nil {
		return err
	}
	defer st.Close()
	refreshOnce(st)

	switch cmd {
	case "agent-run":
		if len(args) < 2 {
			return fmt.Errorf("agent-run needs a job")
		}
		job, err := agent.ReadJob(args[1])
		if err != nil {
			return err
		}
		c, _ := gh.New()
		return agent.Run(ctx, cfg, st, c, job)
	case "agent-tools":
		if len(args) < 3 {
			return fmt.Errorf("agent-tools needs a repo and a directory")
		}
		s, err := agent.ToolServer(cfg, args[1], args[2], slices.Contains(args[3:], "--local"), slices.Contains(args[3:], "--chat"))
		if err != nil {
			return err
		}
		return s.Run(ctx, &mcp.StdioTransport{})
	case "version", "--version":
		fmt.Println("prowl", core.BuildVersion())
		if c, err := gh.New(); err == nil {
			co := core.New(cfg, c, st)
			_ = co.CheckRelease(ctx, false)
			if r := co.Release(core.Executable()); r.Newer() && !r.Installed {
				fmt.Println(tui.UpdateNote(cfg, r, fmt.Sprintf("prowl %s is out: %s", r.Latest, cmp.Or(r.Command, "prowl update"))))
			}
		}
		return nil
	case "findings":
		return findings(cfg, st, args[1:])
	case "dismiss":
		return dismiss(st, args[1:])
	case "service":
		return service(core.New(cfg, nil, st), args[1:])
	case "slack":
		return connectSlack(ctx, core.New(cfg, nil, st), args[1:])
	case "uninstall":
		return uninstall(cfg, st, args[1:])
	case "edits":
		return edits(cfg, st, args[1:])
	case "schema":
		fmt.Println(agent.Schema(cfg.Agent.Severities()))
		return nil
	case "skill":
		sub := ""
		if len(args) > 1 {
			sub = args[1]
		}
		switch sub {
		case "install":
			fs := flagSet("skill install")
			who := fs.String("agent", "claude", "")
			dirs, err := parseFlags(fs, args[2:])
			if err != nil {
				return err
			}
			if *who != "claude" && *who != "codex" {
				return fmt.Errorf("--agent must be claude or codex")
			}
			dir := skill.Dir(*who)
			if len(dirs) > 0 {
				if dir, err = filepath.Abs(dirs[0]); err != nil {
					return err
				}
			}
			path, err := skill.Install(dir)
			if err != nil {
				return err
			}
			if err := st.AddSkillDir(dir); err != nil {
				return err
			}
			fmt.Println("installed", path)
			fmt.Println(`In a checkout, ask your agent something like "fix the prowl review findings".`)
			return nil
		case "print":
			_, err := os.Stdout.Write(skill.Content)
			return err
		case "refresh":
			changed, err := refreshSkills(st)
			for _, dir := range changed {
				fmt.Println("left the prowl-findings skill in", dir, "as it is: you changed it")
			}
			return err
		}
		return fmt.Errorf("usage: prowl skill install [--agent claude|codex] [DIR] | prowl skill print | prowl skill refresh")
	}

	c, err := gh.New()
	if err != nil && cmd == "" && isTerminal() {
		c, err = loginGitHub(err)
	}
	if err != nil {
		return noGitHub()
	}
	switch cmd {
	case "review":
		return review(ctx, cfg, c, st, args[1:])
	case "update":
		return update(ctx, core.New(cfg, c, st))
	case "":
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		co := withSlack(core.New(cfg, c, st))
		co.Run(ctx)
		final, err := tea.NewProgram(tui.New(co), progOpts(cfg)...).Run()
		if m, ok := final.(*tui.Model); ok && err == nil && m.Restart() {
			stop()
			return platform.Reopen(core.LaunchPath())
		}
		return err
	case "watch":
		return watch(ctx, cfg, c, st)
	case "list":
		return list(ctx, cfg, c, st, args[1:], os.Stdout)
	default:
		fmt.Print(usage)
		return fmt.Errorf("unknown command %q", cmd)
	}
}

// refreshOnce refreshes the skills on the first run of each version,
// however prowl was updated: the prowl that ran an update is the older one,
// with the older skill. It logs rather than prints, as prowl list --json
// may be what runs first.
func refreshOnce(st *store.Store) {
	if !st.FirstTime("skills " + core.BuildVersion()) {
		return
	}
	changed, err := refreshSkills(st)
	if err != nil {
		slog.Warn("refresh the prowl-findings skills failed", "err", err)
	}
	for _, dir := range changed {
		slog.Info("left the prowl-findings skill as it is: you changed it", "dir", dir)
	}
}

// refreshSkills writes this prowl's skill over each one an earlier prowl
// wrote, and returns the dirs holding one you changed.
func refreshSkills(st *store.Store) ([]string, error) {
	recorded, err := st.SkillDirs()
	if err != nil {
		return nil, err
	}
	return skill.Refresh(skill.Dirs(recorded))
}

// listedPR is one line of prowl list, and one object of prowl list --json.
type listedPR struct {
	Bucket string    `json:"bucket"`
	PR     string    `json:"pr"`
	Title  string    `json:"title"`
	Author string    `json:"author"`
	Reason string    `json:"reason"`
	URL    string    `json:"url"`
	Since  time.Time `json:"since"`
}

// list prints the PRs that need you, snoozed ones left out, as lines or as a
// JSON array for status bars.
func list(ctx context.Context, cfg config.Config, c *gh.Client, st *store.Store, args []string, w io.Writer) error {
	fs := flagSet("list")
	asJSON := fs.Bool("json", false, "")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	co := withSlack(core.New(cfg, c, st))
	if _, err := co.Refresh(ctx); err != nil {
		return err
	}
	in := co.Inbox()
	prs := []listedPR{}
	for _, it := range in.Items {
		if _, snoozed := in.Snoozed[it.Key]; !it.Bucket.NeedsMe() || snoozed {
			continue
		}
		prs = append(prs, listedPR{it.Bucket.String(), it.Key, it.Title, it.Author, it.Reason, it.URL, it.Since})
	}
	if *asJSON {
		return json.NewEncoder(w).Encode(prs)
	}
	for _, p := range prs {
		fmt.Fprintf(w, "%-14s %-28s %s (%s) — %s\n", p.Bucket, p.PR, p.Title, p.Author, p.Reason)
	}
	return nil
}

// restartEnv marks a prowl watch that a restart into an update started as
// a new process, which only Windows does: elsewhere it replaces itself.
const restartEnv = "PROWL_RESTARTED"

func watch(ctx context.Context, cfg config.Config, c *gh.Client, st *store.Store) error {
	co := withSlack(core.New(cfg, c, st))
	stamp := func() string { return time.Now().Format(time.TimeOnly) }
	waiting := func() { fmt.Println(stamp(), "waiting for the prowl doing the background work to hand it over") }
	start, cancel := context.WithCancel(ctx)
	defer cancel()
	first := waiting
	if os.Getenv(restartEnv) != "" {
		first = func() {
			fmt.Println(stamp(), "the prowl this one updates took the background work back, and tries again later")
			cancel()
		}
	}
	_ = os.Unsetenv(restartEnv)
	if err := co.Watching(start, first); err != nil {
		if start.Err() != nil {
			return nil
		}
		return err
	}
	restarted := false
	defer func() {
		if !restarted {
			co.StopWatching()
		}
	}()
	co.Run(ctx)
	synced := func(changes []core.PR, err error) {
		if err != nil {
			fmt.Fprintln(os.Stderr, stamp(), "refresh failed:", err)
			return
		}
		fmt.Printf("%s synced %d PRs, %d changes\n", stamp(), len(co.Inbox().Items), len(changes))
		if err := co.SlackErr(); err != nil {
			fmt.Fprintln(os.Stderr, stamp(), "slack:", err)
		}
	}
	synced(co.Refresh(ctx))
	if runtime.GOOS == "windows" {
		_ = os.Remove(core.OldBinary(core.Executable()))
	}
	for {
		var e core.Event
		select {
		case <-ctx.Done():
			return nil
		case e = <-co.Events():
		}
		switch e.Kind {
		case core.InboxChanged:
			synced(e.Changes, e.Err)
		case core.ConfigChanged:
			if e.Err != nil {
				fmt.Fprintln(os.Stderr, stamp(), "config:", e.Err)
			} else {
				fmt.Println(stamp(), "reloaded", config.Path())
			}
		case core.Replaced:
			fmt.Println(stamp(), "prowl was updated; restarting")
			co.Restarting()
			at := time.Now()
			if ctx.Err() != nil {
				return nil
			}
			restarted = true
			if runtime.GOOS == "windows" {
				_ = os.Setenv(restartEnv, "1")
			}
			err := platform.Restart(core.LaunchPath())
			_ = os.Unsetenv(restartEnv)
			if err == nil && co.Started(ctx, at) {
				return nil
			}
			if err == nil {
				err = errors.New("the updated prowl didn't start; see prowl logs")
			}
			fmt.Fprintln(os.Stderr, stamp(), "restart failed:", err)
			restarted = false
			late, cancel := context.WithCancel(ctx)
			taken := false
			err = co.Watching(late, func() { taken = true; cancel() })
			cancel()
			switch {
			case ctx.Err() != nil:
				return nil
			case taken:
				fmt.Println(stamp(), "the updated prowl started after all")
				restarted = true
				return nil
			case err != nil:
				return err
			}
		}
	}
}

func progOpts(cfg config.Config) []tea.ProgramOption {
	opts := []tea.ProgramOption{tea.WithAltScreen(), tea.WithOutput(platform.Terminal)}
	if cfg.Mouse {
		opts = append(opts, tea.WithMouseCellMotion())
	}
	return opts
}

// edits prints how you edited agent drafts before posting them.
func edits(cfg config.Config, st *store.Store, args []string) error {
	since := 30 * 24 * time.Hour
	fs := flagSet("edits")
	fs.Func("since", "", func(s string) (err error) {
		since, err = parseAge(s)
		return err
	})
	repo := fs.String("repo", "", "")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	posts, err := st.Posts(time.Now().Add(-since))
	if err != nil {
		return err
	}
	if *repo != "" {
		posts = slices.DeleteFunc(posts, func(p store.Post) bool {
			r, _, _ := strings.Cut(p.Key, "#")
			return r != *repo && !strings.HasSuffix(r, "/"+*repo)
		})
	}
	if len(posts) == 0 {
		return errors.New("no posted AI reviews in that time; post one from prowl")
	}
	fmt.Print(agent.EditsMarkdown(posts))
	return nil
}

// parseAge reads a duration that may also be in days ("30d").
func parseAge(s string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil {
			return 0, errors.New("want e.g. 30d or 12h")
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, errors.New("want e.g. 30d or 12h")
	}
	return d, nil
}

// findings prints a PR's AI review findings from the local store. On your
// own PR it also reads what reviewers left on GitHub, so you or your agent
// can work through it: --json prints that part as JSON. The store part works
// offline; reading GitHub needs the network, and without it prowl says so
// and prints the rest.
func findings(cfg config.Config, st *store.Store, args []string) error {
	fs := flagSet("findings")
	all := fs.Bool("all", false, "")
	asPrompt := fs.Bool("prompt", false, "")
	asJSON := fs.Bool("json", false, "")
	only := fs.String("agent", "", "")
	targets, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	target := ""
	if len(targets) > 0 {
		target = targets[0]
	}
	key, aiKey, head, err := reviewKeys(st, target)
	if err != nil {
		return err
	}
	var mine *core.AuthorReview
	var ghErr error
	if !strings.HasPrefix(key, "local:") {
		if mine, ghErr = githubReviews(cfg, key, *all); ghErr != nil {
			fmt.Fprintf(os.Stderr, "couldn't read the reviews of %s on GitHub: %v\n", key, ghErr)
		}
	}
	reviews, notes, err := core.ReviewsOf(st, aiKey)
	if err != nil {
		return err
	}
	var cur []*core.Review
	for _, r := range core.Current(reviews) {
		if *only != "" && r.Agent != *only && r.Reviewer() != *only {
			continue
		}
		if r.Status == core.ReviewRunning {
			fmt.Fprintf(os.Stderr, "the %s review of %s is still running; leaving it out\n", agent.Title(r.Agent), aiKey)
			continue
		}
		cur = append(cur, r)
	}
	if *asJSON {
		if ghErr != nil {
			return fmt.Errorf("couldn't read the reviews of %s on GitHub: %w", key, ghErr)
		}
		if mine == nil {
			return fmt.Errorf("--json prints the reviews on your own PR, and %s isn't yours", key)
		}
		b, err := json.MarshalIndent(mine, "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil
	}
	var md string
	if len(cur) > 0 {
		md = core.FindingsMarkdown(cur, notes, aiKey, head, *all)
	}
	if mine != nil && (len(mine.Verdicts) > 0 || len(mine.Items) > 0) {
		md = strings.TrimSpace(md+"\n\n"+core.AuthorMarkdown(mine)) + "\n"
	}
	if md == "" {
		if strings.HasPrefix(aiKey, "local:") {
			return fmt.Errorf("no finished review of %s yet; run prowl review", strings.TrimPrefix(aiKey, "local:"))
		}
		return fmt.Errorf("no finished review for %s yet; open it in prowl and run an AI review", key)
	}
	if *asPrompt {
		fmt.Print(core.HandoffPrompt(md))
		return nil
	}
	printMarkdown(md)
	return nil
}

// reviewKeys resolves target ("" is the branch checked out here) to its PR
// and the key its AI reviews are stored under: the branch's local review
// while it has no PR, or its PR has no AI review yet. head is the PR's head
// commit, "" for a local review.
func reviewKeys(st *store.Store, target string) (key, aiKey, head string, err error) {
	key, head, err = resolvePR(target)
	aiKey = key
	if target == "" {
		if local, lerr := core.LocalKey("."); lerr == nil {
			if runs, _ := st.Runs(key); err != nil || len(runs) == 0 {
				aiKey, head = local, ""
				if err != nil {
					key, err = local, nil
				}
			}
		}
	}
	return key, aiKey, head, err
}

// dismiss leaves out one finding of the current reviews, with a reason, so
// the next review doesn't raise it again. Only you can dismiss a must-fix:
// prowl takes a terminal on stdin to mean you, since a coding agent's shell
// has none.
func dismiss(st *store.Store, args []string) error {
	fs := flagSet("dismiss")
	reason := fs.String("reason", "", "")
	rest, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	const usage = "usage: prowl dismiss N --reason TEXT [PR]"
	if len(rest) == 0 || len(rest) > 2 || strings.TrimSpace(*reason) == "" {
		return errors.New(usage)
	}
	n, err := strconv.Atoi(rest[0])
	if err != nil {
		return fmt.Errorf("%s: N is the finding's number in prowl findings", usage)
	}
	target := ""
	if len(rest) == 2 {
		target = rest[1]
	}
	_, aiKey, _, err := reviewKeys(st, target)
	if err != nil {
		return err
	}
	f, err := core.Dismiss(st, aiKey, n, strings.TrimSpace(*reason), term.IsTerminal(int(os.Stdin.Fd())))
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "dismissed %d. %s: %s\n", n, f.Severity, f.Title)
	return nil
}

// githubReviews reads what reviewers left on the PR key on GitHub, or nil
// when the PR isn't yours.
func githubReviews(cfg config.Config, key string, all bool) (*core.AuthorReview, error) {
	c, err := gh.New()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return core.ReviewsOnGitHub(ctx, c, cfg, key, all)
}

// commandHelp prints a command's section of the prowl command's docs.
func commandHelp(cmd string) error {
	s, err := docs.Section("cli", "prowl "+cmd)
	if err != nil {
		fmt.Print(usage)
		return fmt.Errorf("unknown command %q", cmd)
	}
	printMarkdown(s + "\n")
	return nil
}

// showLogs prints the end of prowl's log, or the lines of the last
// --since, or one run's lines and its own output.
func showLogs(args []string) error {
	fs := flagSet("logs")
	var since time.Duration
	fs.Func("since", "", func(v string) (err error) {
		since, err = parseAge(v)
		return err
	})
	runID := fs.Int64("run", 0, "")
	path := fs.Bool("path", false, "")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	if *path {
		fmt.Println(logs.Dir())
		return nil
	}
	var lines []string
	for _, f := range []string{logs.Path() + ".1", logs.Path()} {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		lines = append(lines, strings.Split(strings.TrimRight(string(b), "\n"), "\n")...)
	}
	switch {
	case *runID != 0:
		lines = slices.DeleteFunc(lines, func(l string) bool { return !strings.Contains(l+" ", fmt.Sprintf(" run=%d ", *runID)) })
	case since > 0:
		from := time.Now().Add(-since)
		lines = slices.DeleteFunc(lines, func(l string) bool {
			v, _, _ := strings.Cut(strings.TrimPrefix(l, "time="), " ")
			t, err := time.ParseInLocation("2006-01-02T15:04:05", v, time.Local)
			return err != nil || t.Before(from)
		})
	default:
		lines = lines[max(0, len(lines)-100):]
	}
	if len(lines) == 0 && *runID == 0 {
		fmt.Println("nothing logged yet; the log is " + logs.Path())
	}
	for _, l := range lines {
		fmt.Println(l)
	}
	if *runID != 0 {
		b, err := os.ReadFile(logs.RunPath(strconv.FormatInt(*runID, 10)))
		if err != nil {
			return fmt.Errorf("no output kept for run %d", *runID)
		}
		fmt.Printf("\n--- what run %d printed ---\n%s", *runID, b)
	}
	return nil
}

// showDocs lists the docs pages, or prints what a topic leads to, or a
// page's section. A topic with no tag lists the sections that mention it.
func showDocs(args []string) error {
	if len(args) == 0 {
		for _, p := range docs.All() {
			fmt.Printf("%-12s %s\n", p.Name, p.Title)
		}
		fmt.Println("\nprowl docs TOPIC prints a page, a section, a key or a setting, e.g. prowl docs stale_after.")
		return nil
	}
	if len(args) > 1 {
		if s, err := docs.Section(args[0], strings.Join(args[1:], " ")); err == nil {
			printMarkdown(s + "\n")
			return nil
		}
	}
	topic := strings.Join(args, " ")
	if md := docs.Topic(topic); md != "" {
		printMarkdown(md + "\n")
		return nil
	}
	var sections []string
	for _, h := range docs.Search(topic) {
		if s := "prowl docs " + h.Page + " " + docs.Anchor(h.Heading); !slices.Contains(sections, s) {
			sections = append(sections, s)
		}
	}
	if len(sections) == 0 {
		return fmt.Errorf("nothing in the docs about %q: `prowl docs` lists the pages", topic)
	}
	fmt.Printf("%q isn't a topic. These sections mention it:\n\n  %s\n", topic, strings.Join(sections, "\n  "))
	return nil
}

// printMarkdown prints md, rendered when stdout is a terminal.
func printMarkdown(md string) {
	if fd := int(os.Stdout.Fd()); term.IsTerminal(fd) {
		w, _, _ := term.GetSize(fd)
		if r, err := glamour.NewTermRenderer(glamour.WithAutoStyle(), glamour.WithWordWrap(min(max(w-4, 40), 100))); err == nil {
			if out, err := r.Render(md); err == nil {
				md = out
			}
		}
	}
	fmt.Print(md)
}

// update installs the newest release over this prowl, or says which command
// does when a package manager owns it.
func update(ctx context.Context, co *core.Core) error {
	exe := core.Executable()
	if err := co.CheckRelease(ctx, true); err != nil {
		return err
	}
	r := co.Release(exe)
	switch {
	case r.Running == "":
		return fmt.Errorf("this prowl (%s) was built from source; update it with git pull and go build", core.BuildVersion())
	case r.Installed:
		fmt.Println(tui.UpdateNote(co.Config(), r, fmt.Sprintf("prowl %s is installed; restart prowl to run it", r.Latest)))
		return nil
	case !r.Newer():
		fmt.Println(tui.UpdateNote(co.Config(), core.Release{}, fmt.Sprintf("prowl %s is the newest release", r.Running)))
		return nil
	case r.Command != "":
		fmt.Println(tui.UpdateNote(co.Config(), r, fmt.Sprintf("prowl %s is out; this prowl is updated with: %s", r.Latest, r.Command)))
		return nil
	}
	stop := showProgress(co, time.Now(), func(time.Time) string { return co.Updating() })
	_, err := co.Upgrade(ctx, exe)
	stop()
	if err != nil {
		return err
	}
	r = co.Release(exe)
	w := 100
	if tw, _, err := term.GetSize(int(os.Stdout.Fd())); err == nil {
		w = min(tw, w)
	}
	fmt.Println(tui.Installed(co.Config(), r, exe, co.WatchRunning(), w))
	return nil
}

// resolvePR turns "", "123" or "owner/repo#123" into a PR key, using gh in the
// current directory to fill in what's missing. It also returns the PR's
// current head commit when gh was consulted.
func resolvePR(target string) (key, head string, err error) {
	if strings.HasPrefix(target, "local:") || strings.Contains(target, "#") && strings.Contains(target, "/") {
		return target, "", nil
	}
	ghArgs := []string{"pr", "view", "--json", "number,url,headRefOid"}
	if target != "" {
		ghArgs = []string{"pr", "view", target, "--json", "number,url,headRefOid"}
	}
	out, err := exec.Command("gh", ghArgs...).Output()
	if err != nil {
		return "", "", fmt.Errorf("couldn't find a PR for %q here (gh pr view failed); pass owner/repo#N", target)
	}
	var pr struct {
		Number     int    `json:"number"`
		URL        string `json:"url"`
		HeadRefOid string `json:"headRefOid"`
	}
	if err := json.Unmarshal(out, &pr); err != nil {
		return "", "", err
	}

	parts := strings.Split(strings.TrimPrefix(pr.URL, "https://github.com/"), "/")
	if len(parts) < 2 {
		return "", "", fmt.Errorf("unexpected PR URL %s", pr.URL)
	}
	return gh.PRKey(parts[0]+"/"+parts[1], pr.Number), pr.HeadRefOid, nil
}

func isTerminal() bool {
	st, err := os.Stdin.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// loginGitHub offers `gh auth login` when prowl has no GitHub access.
func loginGitHub(cause error) (*gh.Client, error) {
	if _, err := exec.LookPath("gh"); err != nil {
		return nil, cause
	}
	fmt.Println("prowl reads GitHub through the GitHub CLI, which isn't logged in.")
	fmt.Print("Log in now with `gh auth login`? [Y/n] ")
	var answer string
	_, _ = fmt.Scanln(&answer)
	if a := strings.ToLower(strings.TrimSpace(answer)); a != "" && a != "y" && a != "yes" {
		return nil, cause
	}
	login := exec.Command("gh", "auth", "login")
	login.Stdin, login.Stdout, login.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := login.Run(); err != nil {
		return nil, fmt.Errorf("gh auth login: %w", err)
	}
	return gh.New()
}

// noGitHub says what prowl needs to reach GitHub: the GitHub CLI installed,
// or logged in.
func noGitHub() error {
	if _, err := exec.LookPath("gh"); err != nil {
		return fmt.Errorf("the GitHub CLI isn't installed: get it from https://cli.github.com, then run `gh auth login`")
	}
	return fmt.Errorf("the GitHub CLI isn't logged in: run `gh auth login`")
}

// review runs a local review of the branch checked out in the current
// directory and prints its findings.
func review(ctx context.Context, cfg config.Config, c *gh.Client, st *store.Store, args []string) error {
	fs := flagSet("review")
	detach := fs.Bool("detach", false, "")
	reviewer := fs.String("agent", "", "")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	co := core.New(cfg, c, st)
	reviewers := []string{*reviewer}
	if *reviewer == "" && cfg.Agent.AutoAdversarial {
		sensitive, err := core.SensitiveChange(dir)
		if err != nil {
			return err
		}
		if sensitive != "" {
			adversarial, _ := cfg.Agent.Profile("adversarial")
			reviewers = append(reviewers, cfg.Agent.ProfileReviewers(adversarial)...)
			fmt.Fprintf(os.Stderr, "%s touches auth, permissions, secrets, CI, releases or an API description, so the adversarial profile reviews too\n", sensitive)
		}
	}
	if *detach {
		key, err := co.ReviewLocal(ctx, dir, reviewers[0], false)
		if errors.Is(err, core.ErrNothingToReview) {
			fmt.Fprintln(os.Stderr, err)
			return nil
		}
		if err != nil {
			return err
		}
		for _, r := range reviewers[1:] {
			if _, err := co.ReviewLocal(ctx, dir, r, false); err != nil {
				fmt.Fprintf(os.Stderr, "the %s review didn't start: %v\n", core.ReviewerTitle(r), err)
			}
		}
		fmt.Fprintf(os.Stderr, "reviewing %s in the background; it shows under Mine in prowl\n", strings.TrimPrefix(key, "local:"))
		return nil
	}
	key, err := core.LocalKey(dir)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer cancel()
	start := time.Now()
	stop := showProgress(co, start, func(now time.Time) string {
		runs, _ := st.Runs(key)
		if i := slices.IndexFunc(runs, func(r *store.Run) bool { return r.Status == string(core.ReviewRunning) }); i >= 0 {
			return tui.Progress(&core.Review{Activity: runs[i].Activity, ActivityAt: runs[i].ActivityAt}, now, cfg.Playful)
		}
		return ""
	})
	reviewed, err := reviewAll(ctx, co, dir, reviewers)
	stop()
	if errors.Is(err, core.ErrNothingToReview) {
		fmt.Fprintln(os.Stderr, err)
		return nil
	}
	if err != nil {
		return err
	}
	if err := findings(cfg, st, []string{reviewed}); err != nil {
		return err
	}
	total, mustFix := 0, 0
	for _, r := range core.Current(co.Runs()[reviewed]) {
		total += len(r.Findings)
		mustFix += r.MustFix()
	}
	noun := "findings"
	if total == 1 {
		noun = "finding"
	}
	fmt.Fprintf(os.Stderr, "done in %s · %d %s, %d must-fix\n", time.Since(start).Round(time.Second), total, noun, mustFix)
	if d := dismissed(st, reviewed); len(d) > 0 {
		fmt.Fprintf(os.Stderr, "dismissed before, so the review was told not to raise again: %s\n", strings.Join(d, "; "))
	}
	if tip := perfTip(cfg, co, key); tip != "" {
		fmt.Fprintln(os.Stderr, tip)
	}
	if mustFix > 0 {
		return exitCode(2)
	}
	return nil
}

// reviewAll reviews the branch checked out in dir with each reviewer at
// once and waits for them all. It returns the review's key and why the first
// reviewer failed, which cancels the others: their findings would never be
// printed. Another reviewer failing is only a warning, so the first one's
// findings and exit status still stand.
func reviewAll(ctx context.Context, co *core.Core, dir string, reviewers []string) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	keys := make([]string, len(reviewers))
	errs := make([]error, len(reviewers))
	var wg sync.WaitGroup
	for i, r := range reviewers {
		wg.Go(func() {
			keys[i], errs[i] = co.ReviewLocal(ctx, dir, r, true)
			if i == 0 && errs[i] != nil {
				cancel()
			}
		})
	}
	wg.Wait()
	if errs[0] != nil {
		return keys[0], errs[0]
	}
	for i, err := range errs[1:] {
		if err != nil && !errors.Is(err, core.ErrNothingToReview) {
			fmt.Fprintf(os.Stderr, "the %s review failed: %v\n", core.ReviewerTitle(reviewers[i+1]), err)
		}
	}
	return keys[0], errs[0]
}

// dismissed lists the findings of key's reviews dismissed with prowl
// dismiss, each with why. Runs are newest first, and the newest run that has
// a finding decides, so one you included again isn't listed.
func dismissed(st *store.Store, key string) []string {
	runs, _ := st.Runs(key)
	var out []string
	seen := map[string]bool{}
	for _, r := range runs {
		for _, f := range r.Findings {
			k := f.Path + "|" + f.Title
			if seen[k] {
				continue
			}
			seen[k] = true
			if f.Excluded && f.Dismissed != "" {
				out = append(out, fmt.Sprintf("%q (%s)", f.Title, f.Dismissed))
			}
		}
	}
	return out
}

// perfTip tells you once per repo, after a review of it, that prowl can
// measure its benchmarks, unless perf already runs on it. Agents that use
// only the CLI see it too.
func perfTip(cfg config.Config, co *core.Core, key string) string {
	repo, _, _ := strings.Cut(strings.TrimPrefix(key, "local:"), "@")
	if slices.ContainsFunc(cfg.Agent.ExtensionsFor(repo, false), func(e config.Extension) bool { return e.Name == "perf" }) ||
		!co.FirstTime("perf tip "+repo) {
		return ""
	}
	return fmt.Sprintf("tip: prowl can measure %s's benchmarks on the base and the head of each review and report regressions; see prowl docs performance review", repo)
}

// showProgress keeps one line on stderr saying what prowl is doing, from
// step ("" shows nothing), redrawn until stop is called: led by the blinking
// owl, or a plain spinner with the owl turned off. When stderr isn't a
// terminal (a hook, a log) it prints a line per step instead, with no
// control characters.
func showProgress(co *core.Core, start time.Time, step func(now time.Time) string) (stop func()) {
	fd := int(os.Stderr.Fd())
	live := term.IsTerminal(fd)
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		tick := time.NewTicker(200 * time.Millisecond)
		defer tick.Stop()
		shown, lastStep := 0, ""
		for frame := 1; ; frame++ {
			select {
			case <-done:
				if shown > 0 {
					fmt.Fprint(os.Stderr, "\r"+strings.Repeat(" ", shown)+"\r")
				}
				return
			case <-tick.C:
			}
			now := time.Now()
			progress := step(now)
			if progress == "" {
				continue
			}
			if !live {
				if step, _, _ := strings.Cut(progress, ": "); step != lastStep {
					lastStep = step
					fmt.Fprintln(os.Stderr, step)
				}
				continue
			}
			mark := `|/-\`[frame%4 : frame%4+1]
			if co.Config().Playful {
				mark = "(o,o)"
				if frame%15 == 0 {
					mark = "(-,-)"
				}
			}
			line := fmt.Sprintf("%s %s · %s", mark, now.Sub(start).Round(time.Second), progress)
			if w, _, err := term.GetSize(fd); err == nil && w > 1 && utf8.RuneCountInString(line) >= w {
				line = string([]rune(line)[:w-2]) + "…"
			}
			n := utf8.RuneCountInString(line)
			fmt.Fprint(os.Stderr, "\r"+line+strings.Repeat(" ", max(shown-n, 0)))
			shown = n
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// uninstall removes what prowl put on this machine, after asking.
func uninstall(cfg config.Config, st *store.Store, args []string) error {
	var purge, yes bool
	fs := flagSet("uninstall")
	fs.BoolVar(&purge, "purge", false, "")
	fs.BoolVar(&yes, "yes", false, "")
	fs.BoolVar(&yes, "y", false, "")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	skillDirs, err := st.SkillDirs()
	if err != nil {
		return err
	}
	f := core.FindFootprint(cfg, core.Executable(), skillDirs, purge)
	if !yes && !term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Print(tui.Uninstalling(cfg, f, false))
		return errors.New("run prowl uninstall in a terminal to confirm, or pass --yes")
	}
	fmt.Print(tui.Uninstalling(cfg, f, !yes))
	if !f.Service && len(f.Checkouts)+len(f.Skills)+len(f.Dirs) == 0 && f.Binary == "" {
		return nil
	}
	if !yes {
		var answer string
		_, _ = fmt.Scanln(&answer)
		if answer != "y" && answer != "Y" && answer != "yes" {
			fmt.Println("nothing removed")
			return nil
		}
	}
	slackToken := st.SlackSignedIn()
	_ = st.Close()
	if err := core.Uninstall(f); err != nil {
		return err
	}
	if purge && slackToken {
		if err := slack.DeleteToken(); err != nil {
			fmt.Fprintln(os.Stderr, "prowl:", err)
		}
	}
	fmt.Println("prowl is uninstalled")
	return nil
}

// withSlack has co read the PR links shared in Slack, when you're signed in.
func withSlack(co *core.Core) *core.Core {
	_ = co.LoadSlack()
	return co
}

// connectSlack signs in to the team's Slack app, or shows how to make one.
func connectSlack(ctx context.Context, co *core.Core, args []string) error {
	fs := flagSet("slack")
	off := fs.Bool("off", false, "")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	if *off {
		if err := co.SignOutSlack(); err != nil {
			return err
		}
		fmt.Println("signed out of Slack")
		return nil
	}
	token := ""
	if co.Config().SlackClientID == "" {
		fmt.Print("prowl needs a Slack app to sign in to. Your team needs only one: if someone\n" +
			"already made it, enter its client ID. Otherwise create it at\n" +
			"https://api.slack.com/apps?new_app=1 (From a manifest) with this manifest,\n" +
			"then enter its client ID (Basic Information, App Credentials):\n\n" + slack.Manifest() + "\n" +
			"Client ID, or a user token (xoxp-...) from an app of your own: ")
		answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil {
			return fmt.Errorf("read the client ID: %w", err)
		}
		answer = strings.TrimSpace(answer)
		switch {
		case strings.HasPrefix(answer, "xoxp-"):
			token = answer
		case !config.IsSlackClientID(answer):
			return fmt.Errorf("%q isn't a client ID: it's two numbers joined by a dot, under Basic Information, App Credentials", answer)
		default:
			if _, err := co.UpdateConfig(func(c *config.Config) error { c.SlackClientID = answer; return nil }); err != nil {
				return err
			}
		}
	}
	who, err := co.SignInSlack(ctx, token, func(url string) error {
		fmt.Printf("Signing in through the Slack app %s. If Slack says the app is wrong, change it under Slack, Client ID in prowl's options.\n", co.Config().SlackClientID)
		fmt.Println("Opening Slack in your browser to sign in. If it doesn't open, go to:\n" + url)
		_ = platform.Open(url)
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Println("signed in to Slack as", who)
	fmt.Println("Next, in prowl's options, under Slack: pick the channels to watch, and match\nyour teammates to their Slack users under Slack names.")
	return nil
}

// service installs or removes `prowl watch` as a login service.
func service(co *core.Core, args []string) error {
	if len(args) != 1 || args[0] != "install" && args[0] != "uninstall" {
		return fmt.Errorf("usage: prowl service install | uninstall")
	}
	what, err := co.SetService(args[0] == "install")
	if err != nil {
		return err
	}
	if args[0] == "uninstall" {
		fmt.Println("prowl watch no longer runs at login")
		return nil
	}
	fmt.Println("prowl watch runs at login and is running now:", what)
	return nil
}

func flagSet(cmd string) *flag.FlagSet {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parseFlags parses args with fs, flags before or after the arguments, and
// returns the arguments. A flag's value follows it, or an =.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var rest []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return rest, nil
		}
		rest = append(rest, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// parseNoArgs parses the flags of a command that takes no arguments.
func parseNoArgs(fs *flag.FlagSet, args []string) error {
	rest, err := parseFlags(fs, args)
	if err == nil && len(rest) > 0 {
		err = fmt.Errorf("unexpected argument %q", rest[0])
	}
	return err
}
