package agent_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tmstorm/prowl/internal/agent"
	"github.com/tmstorm/prowl/internal/config"
)

const review = `{"summary":"ok","verdict":"comment","findings":[{"severity":"nit","path":"a.go","line":3,"title":"t","body":"b","rule":""}],"note":"I could not check the repo settings.","guidelines_read":["AGENTS.md"],"skills_used":[]}`

// fakeBin puts an executable script named name first on PATH. The script
// records its arguments and stdin next to itself.
func fakeBin(t *testing.T, name, script string) string {
	t.Helper()
	dir := t.TempDir()
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$(dirname \"$0\")/args\"\ncat > \"$(dirname \"$0\")/stdin\"\n" + script
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func read(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

func backend(t *testing.T, name string, configure ...func(*config.Config)) agent.Backend {
	t.Helper()
	cfg := config.Default()
	for _, f := range configure {
		f(&cfg)
	}
	be, err := agent.For(cfg, name)
	if err != nil {
		t.Fatal(err)
	}
	return be
}

const codexFeatures = `
if [ "$1" = features ]; then
  [ "$*" = "features list -c features.plugins=false -c features.apps=false" ] || exit 1
  echo 'apps stable false'
  echo 'plugins stable false'
  exit 0
fi
`

func TestCodexCancelsFeatureCheck(t *testing.T) {
	fakeBin(t, "codex", `sleep 10 & wait`)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := backend(t, "codex").Review(ctx, agent.Turn{Dir: t.TempDir()})
	if err == nil || ctx.Err() == nil || time.Since(start) > 7*time.Second {
		t.Fatalf("expected cancellation without waiting for the child, got %v after %s", err, time.Since(start))
	}
}

func TestCodexRefusesUnconfirmedIsolation(t *testing.T) {
	for _, output := range []string{"apps stable true false\nplugins stable false", "apps stable true\napps stable false\nplugins stable false", "apps stable true\nplugins stable false", "apps stable false\nplugins stable true", "apps stable false", ""} {
		t.Run(output, func(t *testing.T) {
			dir := fakeBin(t, "codex", `echo '`+output+`'`)
			_, _, err := backend(t, "codex").Review(t.Context(), agent.Turn{Dir: t.TempDir()})
			args := read(filepath.Join(dir, "args"))
			if err == nil || !strings.Contains(err.Error(), "refusing review") || !strings.HasPrefix(args, "features\nlist\n") {
				t.Fatalf("want refusal before exec, got %v with %q", err, args)
			}
		})
	}
}

// Codex: JSONL events, the review from the final agent message, the thread
// ID as the session, read-only sandbox, and resume by ID.
func TestCodexReview(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte("[mcp_servers.docs]\ncommand = \"docs-server\"\n[mcp_servers.prowl]\ncommand = \"prowl\"\nargs = [\"mcp\"]\n"), 0o600)
	dir := fakeBin(t, "codex", codexFeatures+`
echo '{"type":"thread.started","thread_id":"th-1"}'
echo '{"type":"item.started","item":{"type":"command_execution","command":"bash -lc '"'"'git diff origin/main...HEAD'"'"'"}}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"`+strings.ReplaceAll(review, `"`, `\"`)+`"}}'
echo '{"type":"turn.completed"}'
`)
	be := backend(t, "codex")
	var acts []string
	res, sid, err := be.Review(t.Context(), agent.Turn{Dir: t.TempDir(), Prompt: "review it", Model: "gpt-x", System: `say "hi"`,
		Activity: func(s string) { acts = append(acts, s) }})
	if err != nil {
		t.Fatal(err)
	}
	if sid != "th-1" || len(res.Findings) != 1 || res.Findings[0].Path != "a.go" {
		t.Fatalf("got session %q, review %+v", sid, res)
	}
	args := read(filepath.Join(dir, "args"))
	for _, want := range []string{"exec", "--json", "--output-schema", `sandbox_mode="read-only"`, "-m\ngpt-x", "\n-\n", `developer_instructions="say \"hi\""`} {
		if !strings.Contains(args, want) {
			t.Errorf("codex args missing %q:\n%s", want, args)
		}
	}
	if read(filepath.Join(dir, "stdin")) != "review it" {
		t.Error("prompt not sent on stdin")
	}
	if len(acts) == 0 || acts[0] != "running git diff origin/main...HEAD" {
		t.Errorf("activity = %q", acts)
	}
	if strings.Contains(args, "mcp_servers.prowl.command") || !strings.Contains(args, "mcp_servers.docs.enabled=false") || !strings.Contains(args, "mcp_servers.prowl.enabled=false") {
		t.Errorf("a review without tools loads no MCP server, yours included:\n%s", args)
	}
	if _, _, err := be.Review(t.Context(), agent.Turn{Dir: t.TempDir(), Prompt: "verify", Session: "th-1",
		ToolServer: []string{"/bin/prowl", "agent-tools", "o/api", `C:\wt`}}); err != nil {
		t.Fatal(err)
	}
	resume := read(filepath.Join(dir, "args"))
	chat := strings.Join(be.Chat(agent.Turn{Session: "th-1"}).Args, "\n")
	for _, flag := range []string{"features.plugins=false", "features.apps=false"} {
		if !strings.Contains(args, "-c\n"+flag+"\n") || !strings.Contains(resume, "-c\n"+flag+"\n") {
			t.Errorf("missing %q on review or verification", flag)
		}
		if strings.Contains(chat, flag) {
			t.Errorf("interactive chat got the review setting %q", flag)
		}
	}
	if !strings.HasPrefix(resume, "exec\nresume\n") || !strings.Contains(resume, "\nth-1\n-\n") {
		t.Errorf("resume args wrong:\n%s", resume)
	}
	if !strings.Contains(resume, `mcp_servers.prowl.args=["agent-tools","o/api","C:\\wt"]`) || !strings.Contains(resume, `mcp_servers.prowl.tools.run.approval_mode="approve"`) || !strings.Contains(resume, "mcp_servers.prowl.tool_timeout_sec=660") ||
		strings.Contains(resume, "mcp_servers.prowl.enabled=false") || !strings.Contains(resume, "mcp_servers.prowl.enabled=true") {
		t.Errorf("the tool server and its approved run tool should reach codex:\n%s", resume)
	}
}

// A failed Codex turn reports its error instead of an empty review.
func TestCodexError(t *testing.T) {
	fakeBin(t, "codex", codexFeatures+`
echo '{"type":"thread.started","thread_id":"th-2"}'
echo '{"type":"turn.failed","error":{"message":"401 Unauthorized"}}'
exit 1
`)
	_, _, err := backend(t, "codex").Review(t.Context(), agent.Turn{Dir: t.TempDir(), Prompt: "x"})
	if err == nil || !strings.Contains(err.Error(), "401 Unauthorized") {
		t.Fatalf("want the turn's error, got %v", err)
	}
}

// Claude: stream-json with structured_output, model from init, resume flag.
func TestClaudeReview(t *testing.T) {
	dir := fakeBin(t, "claude", `
echo '{"type":"system","subtype":"init","model":"claude-test-1"}'
echo '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"a.go"}}]}}'
echo '{"type":"result","session_id":"s-1","structured_output":`+review+`}'
`)
	var model string
	res, sid, err := backend(t, "claude").Review(t.Context(), agent.Turn{Dir: t.TempDir(), Prompt: "p", Session: "s-0", System: "sys", SetModel: func(m string) { model = m }})
	if err != nil {
		t.Fatal(err)
	}
	if sid != "s-1" || model != "claude-test-1" || len(res.Findings) != 1 {
		t.Fatalf("sid %q model %q review %+v", sid, model, res)
	}
	if args := read(filepath.Join(dir, "args")); !strings.Contains(args, "--resume\ns-0") || !strings.Contains(args, "ScheduleWakeup,CronCreate") || !strings.Contains(args, "--append-system-prompt\nsys\n") {
		t.Errorf("claude args:\n%s", args)
	}
}

// A turn after the review, such as a background subagent reporting back, ends
// with a result that has no structured output. The review submitted before it
// stands.
func TestClaudeReviewKeepsReviewAfterLaterTurn(t *testing.T) {
	fakeBin(t, "claude", `
echo '{"type":"result","session_id":"s-1","structured_output":`+review+`}'
echo '{"type":"result","session_id":"s-1","result":"Done, the review is in."}'
`)
	res, _, err := backend(t, "claude").Review(t.Context(), agent.Turn{Dir: t.TempDir(), Prompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Findings) != 1 {
		t.Fatalf("review %+v", res)
	}
}

// Command: any program, prompt on stdin, JSON on stdout (fenced is fine),
// PROWL_REVIEW naming the PR, and its login through status_command.
func TestCommandAgent(t *testing.T) {
	be := backend(t, "command", func(c *config.Config) {
		c.Agent.Command = "cat > prompt; echo \"$PROWL_REVIEW\" > review; echo 'Here you go:'; echo '```json'; echo '" + review + "'; echo '```'"
		c.Agent.StatusCommand = `echo '{"loggedIn":true,"account":"me","expiresAt":"2030-01-01T00:00:00Z"}'`
		c.Agent.LoginCommand = "true"
	})
	dir := t.TempDir()
	res, sid, err := be.Review(t.Context(), agent.Turn{Key: "o/api#7", Dir: dir, Prompt: "p", System: "sys"})
	if err != nil || sid != "" || len(res.Findings) != 1 {
		t.Fatalf("sid %q review %+v err %v", sid, res, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "review")); string(b) != "o/api#7\n" {
		t.Errorf("PROWL_REVIEW: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "prompt")); !strings.HasPrefix(string(b), "sys\n\np\n") {
		t.Errorf("the system text should come first: %q", b)
	}
	if a := be.Auth(); !a.LoggedIn || a.Account != "me" || a.Expires.Year() != 2030 || be.Login() == nil {
		t.Fatalf("auth %+v", a)
	}
	if err := backend(t, "command").Check(); err == nil {
		t.Error("an empty command must be reported")
	}
	if a := backend(t, "command", func(c *config.Config) { c.Agent.StatusCommand = "exit 1" }).Auth(); !a.Known || a.LoggedIn {
		t.Fatalf("exit 1 means logged out: %+v", a)
	}
}

func TestFor(t *testing.T) {
	for _, n := range agent.Names() {
		if be := backend(t, n); be.Name() != n {
			t.Fatalf("For(%q) = %s", n, be.Name())
		}
	}
	if be := backend(t, ""); be.Name() != "claude" {
		t.Error("the default agent is claude")
	}
	if _, err := agent.For(config.Default(), "nope"); err == nil {
		t.Error("unknown agents must be an error")
	}
}

func TestAuthStatus(t *testing.T) {
	fakeBin(t, "claude", `echo '{"loggedIn":true,"email":"a@b.c","orgName":"Org","loginExpiresAt":"2030-01-02T03:04:05.000Z"}'`)
	if a := backend(t, "claude").Auth(); !a.Known || !a.LoggedIn || a.Account != "a@b.c (Org)" || a.Expires.Year() != 2030 {
		t.Fatalf("claude auth = %+v", a)
	}
	fakeBin(t, "claude", `echo '{"loggedIn":false}'; exit 1`)
	if a := backend(t, "claude").Auth(); !a.Known || a.LoggedIn {
		t.Fatalf("logged-out claude = %+v", a)
	}
	fakeBin(t, "codex", `echo 'Not logged in'; exit 1`)
	if a := backend(t, "codex").Auth(); !a.Known || a.LoggedIn {
		t.Fatalf("logged-out codex = %+v", a)
	}
	fakeBin(t, "codex", `echo 'Logged in using ChatGPT'`)
	if a := backend(t, "codex").Auth(); !a.LoggedIn || a.Account != "ChatGPT" {
		t.Fatalf("codex = %+v", a)
	}
}

// Codex's models come from its own catalog, minus the ones it hides.
func TestCodexModels(t *testing.T) {
	fakeBin(t, "codex", `echo '{"models":[{"slug":"gpt-a","visibility":"list"},{"slug":"hidden","visibility":"hide"},{"slug":"gpt-b","visibility":"list"}]}'`)
	if got := strings.Join(backend(t, "codex").Models(), ","); got != ",gpt-a,gpt-b" {
		t.Fatalf("models = %q", got)
	}
	fakeBin(t, "codex", `exit 1`)
	if got := backend(t, "codex").Models(); len(got) != 1 || got[0] != "" {
		t.Fatalf("a failing catalog should leave only the default, got %q", got)
	}
}

// prowl's own Claude session markers never leak into the agents it starts.
func TestCleanEnv(t *testing.T) {
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_CHILD_SESSION", "1")
	t.Setenv("CLAUDE_CODE_MESSAGING_X", "1")
	t.Setenv("KEEP_ME", "1")
	env := strings.Join(agent.CleanEnv(), "\n")
	if strings.Contains(env, "CLAUDECODE=") || strings.Contains(env, "CLAUDE_CODE_CHILD_SESSION=") || strings.Contains(env, "CLAUDE_CODE_MESSAGING_X=") || !strings.Contains(env, "KEEP_ME=1") {
		t.Fatalf("env:\n%s", env)
	}
}

// A claude that doesn't answer /usage in time reads as unknown usage, and
// doesn't hold up the review.
func TestUsageTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the agent is a shell script")
	}
	fakeBin(t, "claude", "sleep 60\n")
	agent.SetUsageTimeout(t, 200*time.Millisecond)
	start := time.Now()
	if u := backend(t, "claude").Usage(t.Context()); u != (agent.Usage{}) || time.Since(start) > 10*time.Second {
		t.Fatalf("usage %+v after %s", u, time.Since(start))
	}
}

// A change counts as sensitive by its path: auth, permissions, secrets, CI,
// releases or an API description. Words inside other words don't count.
func TestSensitive(t *testing.T) {
	for files, want := range map[string]string{
		"internal/domain/auth/handler.go":        "internal/domain/auth/handler.go",
		"web/src/Login.tsx":                      "web/src/Login.tsx",
		"internal/platform/permissions/check.go": "internal/platform/permissions/check.go",
		".github/workflows/ci.yml":               ".github/workflows/ci.yml",
		"api/openapi.yaml":                       "api/openapi.yaml",
		"proto/user.proto":                       "proto/user.proto",
		"docs/README.md internal/cart/total.go":  "",
		"internal/author/name.go":                "",
		"web/src/useAuth.ts":                     "web/src/useAuth.ts",
		"web/src/LoginForm.tsx":                  "web/src/LoginForm.tsx",
		"internal/AuthorList.go":                 "",
		"pkg/JWTAuth.go":                         "pkg/JWTAuth.go",
		"internal/oauth2/client.go":              "internal/oauth2/client.go",
		"middleware/authenticate.go":             "middleware/authenticate.go",
		"api/authorizer.go":                      "api/authorizer.go",
		"web/SignIn.tsx":                         "web/SignIn.tsx",
		"handlers/sign_up.go":                    "handlers/sign_up.go",
		"design/SignPost.tsx":                    "",
	} {
		if got := agent.Sensitive(strings.Fields(files)); got != want {
			t.Errorf("Sensitive(%s) = %q, want %q", files, got, want)
		}
	}
}
