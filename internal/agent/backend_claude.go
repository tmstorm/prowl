package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tmstorm/prowl/internal/platform"
)

// claudeBackend runs Claude Code (`claude -p`).
type claudeBackend struct{}

func (claudeBackend) Name() string     { return "claude" }
func (claudeBackend) Resumes() bool    { return true }
func (claudeBackend) ChatQuit() string { return "/exit" }

// Models are Claude Code's model aliases, which always point at the latest
// model of each family. Claude Code has no command that lists models.
func (claudeBackend) Models() []string { return []string{"", "opus", "fable", "sonnet", "haiku"} }

func (claudeBackend) Check() error {
	return needBinary("claude", "https://claude.com/claude-code")
}

func (claudeBackend) SkillDirs() []string {
	base := os.Getenv("CLAUDE_CONFIG_DIR")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".claude")
	}
	return []string{filepath.Join(base, "skills")}
}

// Usage reads `claude -p /usage`, which Claude Code answers itself without a
// model request. It prints text for people, so wording it doesn't recognize,
// or no answer within usageTimeout, reads as unknown rather than failing the
// review.
func (claudeBackend) Usage(ctx context.Context) Usage {
	ctx, cancel := context.WithTimeout(ctx, usageTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "claude", "-p", "/usage", "--no-session-persistence", "--setting-sources", claudeSettings, "--strict-mcp-config")
	platform.KillGroup(cmd)
	cmd.Env = CleanEnv()
	out, _ := cmd.Output()
	return Usage{Session: percent(claudeSessionUsage, out), Week: percent(claudeWeekUsage, out)}
}

// usageTimeout is how long Usage waits for Claude Code. A var so tests can
// shorten it.
var usageTimeout = 10 * time.Second

var (
	claudeSessionUsage = regexp.MustCompile(`(?m)^Current session: (\d+(?:\.\d+)?)% used`)
	claudeWeekUsage    = regexp.MustCompile(`(?m)^Current week(?: \(all models\))?: (\d+(?:\.\d+)?)% used`)
)

func percent(re *regexp.Regexp, out []byte) float64 {
	m := re.FindSubmatch(out)
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseFloat(string(m[1]), 64)
	return n
}

func (claudeBackend) Chat(t Turn) *exec.Cmd {
	args := []string{"--resume", t.Session, "--setting-sources", claudeSettings}
	if len(t.ToolServer) > 0 {
		args = append(args, "--mcp-config", claudeMCPConfig(t.ToolServer), "--allowedTools", "mcp__prowl__run,mcp__prowl__docs")
	}
	cmd := exec.Command("claude", args...)
	cmd.Dir = t.Dir
	cmd.Env = t.env()
	return cmd
}

// Read-only: the review can look at anything in the worktree and run git and
// gh read commands, but not change files or reach the web. git's --output
// would write a file, so it is denied anywhere in those commands. Only your own
// Claude settings load: a PR's .claude/settings.json could otherwise add
// hooks and permissions that run on your machine during the review. No MCP
// server loads either, so a tool your settings allow can't act on what a PR
// says while nobody is watching. Nobody resumes an unattended review either,
// so it can't schedule its own wakeup, which would hold the run open until it
// fires.
const (
	claudeSettings   = "user"
	claudeAllowed    = "Read,Grep,Glob,Skill,Bash(git diff:*),Bash(git log:*),Bash(git show:*),Bash(git blame:*),Bash(git range-diff:*),Bash(git status:*),Bash(git ls-files:*),Bash(git merge-base:*),Bash(gh pr view:*),Bash(gh pr diff:*),Bash(gh pr checks:*),Bash(gh repo view:*),Bash(gh release view:*)"
	claudeDisallowed = "Edit,Write,NotebookEdit,WebFetch,WebSearch,ScheduleWakeup,CronCreate," +
		"Bash(git diff *--output*),Bash(git log *--output*),Bash(git show *--output*),Bash(git range-diff *--output*)"
)

// claudeMCPConfig is the --mcp-config that gives Claude prowl's tool server.
func claudeMCPConfig(toolServer []string) string {
	servers, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"prowl": map[string]any{"command": toolServer[0], "args": toolServer[1:]}}})
	return string(servers)
}

// Review runs one `claude -p` turn. The prompt goes on stdin: --allowedTools
// and friends are variadic and would swallow a positional prompt. A background
// subagent reporting back starts another turn, and that turn's result carries
// no structured output, so the last review submitted is the one kept.
func (claudeBackend) Review(ctx context.Context, t Turn) (*result, string, error) {
	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--setting-sources", claudeSettings,
		"--strict-mcp-config", "--json-schema", t.Schema,
		"--disallowedTools", claudeDisallowed,
	}
	if t.System != "" {
		args = append(args, "--append-system-prompt", t.System)
	}
	allowed := claudeAllowed
	if len(t.ToolServer) > 0 {
		args = append(args, "--mcp-config", claudeMCPConfig(t.ToolServer))
		allowed += ",mcp__prowl__run"
	}
	args = append(args, "--allowedTools", allowed)
	if t.Model != "" {
		args = append(args, "--model", t.Model)
	}
	for _, d := range t.ContextDirs {
		args = append(args, "--add-dir", d)
	}
	if t.Session != "" {
		args = append(args, "--resume", t.Session)
	}
	var res *result
	var sessionID, errMsg string
	err := stream(ctx, t, "claude", args, func(line []byte) {
		var ev struct {
			Type      string `json:"type"`
			Subtype   string `json:"subtype"`
			SessionID string `json:"session_id"`
			IsError   bool   `json:"is_error"`
			Result    string `json:"result"`
			Message   struct {
				Content []struct {
					Type  string          `json:"type"`
					Name  string          `json:"name"`
					Input json.RawMessage `json:"input"`
				} `json:"content"`
			} `json:"message"`
			StructuredOutput *result `json:"structured_output"`
			Model            string  `json:"model"`
			RateLimit        struct {
				Windows struct {
					FiveHour struct {
						Utilization float64 `json:"utilization"`
					} `json:"five_hour"`
					SevenDay struct {
						Utilization float64 `json:"utilization"`
					} `json:"seven_day"`
				} `json:"unifiedWindows"`
			} `json:"rate_limit_info"`
		}
		if json.Unmarshal(line, &ev) != nil {
			return
		}
		switch ev.Type {
		case "system":
			if ev.Subtype == "init" {
				t.setModel(ev.Model)
			}
		case "rate_limit_event":
			w := ev.RateLimit.Windows
			t.setUsage(Usage{Session: 100 * w.FiveHour.Utilization, Week: 100 * w.SevenDay.Utilization})
		case "assistant":
			for _, c := range ev.Message.Content {
				if c.Type == "tool_use" {
					t.activity(describeClaudeTool(c.Name, c.Input))
				}
			}
		case "result":
			sessionID = ev.SessionID
			if ev.StructuredOutput != nil {
				res = ev.StructuredOutput
			}
			if ev.IsError {
				errMsg = ev.Subtype + ": " + ev.Result
			}
		}
	})
	if err != nil && res == nil {
		return nil, sessionID, fmt.Errorf("claude exited: %v %s", err, errMsg)
	}
	if res == nil {
		return nil, sessionID, fmt.Errorf("no structured review returned %s", errMsg)
	}
	return res, sessionID, nil
}

func describeClaudeTool(name string, input json.RawMessage) string {
	var in map[string]any
	_ = json.Unmarshal(input, &in)
	s := func(k string) string { v, _ := in[k].(string); return v }
	switch name {
	case "Read":
		return "reading " + s("file_path")
	case "Grep":
		return "searching " + s("pattern")
	case "Glob":
		return "listing " + s("pattern")
	case "Bash":
		return "running " + oneLine(s("command"), 60)
	case "Skill":
		return "using skill " + s("skill")
	case "StructuredOutput":
		return "writing review"
	}
	return name
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len([]rune(s)) > n {
		return string([]rune(s)[:n]) + "…"
	}
	return s
}

// sessionMarkers are set by a running Claude Code session for its own child
// processes. A review or chat started by prowl is its own session, so it must
// not inherit them (CLAUDE_CODE_CHILD_SESSION, for one, turns off transcript
// saving, which breaks resume and chat).
var sessionMarkers = []string{"CLAUDECODE", "CLAUDE_CODE_CHILD_SESSION", "CLAUDE_CODE_SESSION_ID",
	"CLAUDE_CODE_SESSION_ATTENDED", "CLAUDE_CODE_MESSAGING_", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_CODE_EXECPATH",
	"CLAUDE_PID", "CLAUDE_EFFORT"}

// CleanEnv is the environment for launching an agent from prowl, without
// the markers of any agent session prowl itself was started from.
func CleanEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		skip := false
		for _, mk := range sessionMarkers {
			if name == mk || strings.HasSuffix(mk, "_") && strings.HasPrefix(name, mk) {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, kv)
		}
	}
	return out
}
