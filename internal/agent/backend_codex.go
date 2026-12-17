package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/tmstorm/prowl/internal/platform"
)

// codexBackend runs OpenAI's Codex CLI (`codex exec`).
type codexBackend struct{}

func (codexBackend) Name() string     { return "codex" }
func (codexBackend) Resumes() bool    { return true }
func (codexBackend) ChatQuit() string { return "/quit" }

// Usage is unknown: prowl doesn't read Codex's limits yet.
func (codexBackend) Usage(context.Context) Usage { return Usage{} }

// Models are the models Codex offers in its own picker, from its catalog.
func (codexBackend) Models() []string {
	out, err := exec.Command("codex", "debug", "models").Output()
	var cat struct {
		Models []struct {
			Slug       string `json:"slug"`
			Visibility string `json:"visibility"`
		} `json:"models"`
	}
	models := []string{""}
	if err != nil || json.Unmarshal(out, &cat) != nil {
		return models
	}
	for _, m := range cat.Models {
		if m.Visibility == "list" {
			models = append(models, m.Slug)
		}
	}
	return models
}

func (codexBackend) Check() error {
	return needBinary("codex", "https://github.com/openai/codex")
}

func codexHome() string {
	if d := os.Getenv("CODEX_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}

func (codexBackend) SkillDirs() []string {
	home, _ := os.UserHomeDir()
	return []string{filepath.Join(codexHome(), "skills"), filepath.Join(home, ".agents", "skills")}
}

func (codexBackend) Chat(t Turn) *exec.Cmd {
	args := []string{"resume"}
	if t.Model != "" {
		args = append(args, "-m", t.Model)
	}
	if len(t.ToolServer) > 0 {
		args = append(args, codexToolServer(t.ToolServer)...)
	}
	cmd := exec.Command("codex", append(args, t.Session)...)
	cmd.Dir = t.Dir
	cmd.Env = t.env()
	return cmd
}

// codexModel is the model Codex uses when none is given: the one in its
// config, if set.
func codexModel() string {
	var c struct {
		Model string `toml:"model"`
	}
	_, _ = toml.DecodeFile(filepath.Join(codexHome(), "config.toml"), &c)
	return c.Model
}

// codexServersOff is the -c flags that turn off the MCP servers in your Codex
// config for a review, as --strict-mcp-config does for Claude. Codex merges
// -c into the config, so mcp_servers={} would keep them. keep is a server the
// review sets up itself.
func codexServersOff(keep string) []string {
	var c struct {
		MCPServers map[string]toml.Primitive `toml:"mcp_servers"`
	}
	_, _ = toml.DecodeFile(filepath.Join(codexHome(), "config.toml"), &c)
	var args []string
	for _, name := range slices.Sorted(maps.Keys(c.MCPServers)) {
		if name == keep {
			continue
		}
		args = append(args, "-c", "mcp_servers."+name+".enabled=false")
	}
	return args
}

// codexToolServer is the -c flags that give Codex prowl's tool server. Its run
// tool is approved up front: each run is shut in its container, and a review
// can't ask anyone. Its timeout outlasts runTimeout, so prowl's own ends a run.
func codexToolServer(toolServer []string) []string {
	args := make([]string, len(toolServer)-1)
	for i, a := range toolServer[1:] {
		args[i] = strconv.Quote(a)
	}
	return []string{"-c", "mcp_servers.prowl.enabled=true", "-c", "mcp_servers.prowl.command=" + strconv.Quote(toolServer[0]),
		"-c", "mcp_servers.prowl.args=[" + strings.Join(args, ",") + "]",
		"-c", `mcp_servers.prowl.tools.run.approval_mode="approve"`,
		"-c", `mcp_servers.prowl.tools.docs.approval_mode="approve"`,
		"-c", "mcp_servers.prowl.tool_timeout_sec=" + strconv.Itoa(int(runTimeout.Seconds())+60)}
}

// Review runs one `codex exec` turn in the read-only sandbox, never asking
// for approval. The sandbox has no network, which is why prowl puts the PR's
// history in the prompt.
func (codexBackend) Review(ctx context.Context, t Turn) (*result, string, error) {
	isolation := []string{"-c", "features.plugins=false", "-c", "features.apps=false"}
	check := exec.CommandContext(ctx, "codex", append([]string{"features", "list"}, isolation...)...)
	platform.KillGroup(check)
	check.Dir, check.Env = t.Dir, t.env()
	out, err := check.Output()
	if err != nil {
		return nil, "", fmt.Errorf("%w: codex features list: %w", errIsolation, err)
	}
	disabled := make(map[string]bool)
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) == 0 || (fields[0] != "plugins" && fields[0] != "apps") {
			continue
		}
		if len(fields) != 3 || fields[2] != "false" {
			return nil, "", fmt.Errorf("%w: codex did not disable %s", errIsolation, fields[0])
		}
		disabled[fields[0]] = true
	}
	for _, name := range []string{"plugins", "apps"} {
		if !disabled[name] {
			return nil, "", fmt.Errorf("%w: codex features list omitted %s", errIsolation, name)
		}
	}

	tmp, err := os.MkdirTemp("", "prowl-codex-")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(tmp)
	schemaPath, lastPath := filepath.Join(tmp, "schema.json"), filepath.Join(tmp, "last.json")
	if err := os.WriteFile(schemaPath, []byte(t.Schema), 0o600); err != nil {
		return nil, "", err
	}

	args := []string{"exec"}
	if t.Session != "" {
		args = append(args, "resume")
	}
	args = append(args, "--json", "--output-schema", schemaPath, "-o", lastPath,
		"-c", `sandbox_mode="read-only"`, "-c", `approval_policy="never"`)
	args = append(args, isolation...)
	if len(t.ToolServer) > 0 {
		args = append(args, codexServersOff("prowl")...)
		args = append(args, codexToolServer(t.ToolServer)...)
	} else {
		args = append(args, codexServersOff("")...)
	}
	if t.System != "" {
		args = append(args, "-c", "developer_instructions="+strconv.Quote(t.System))
	}
	model := t.Model
	if model != "" {
		args = append(args, "-m", model)
	} else {
		model = codexModel()
	}
	if t.Session != "" {
		args = append(args, t.Session)
	}
	args = append(args, "-")
	t.setModel(model)

	var sessionID, last, errMsg string
	waitErr := stream(ctx, t, "codex", args, func(line []byte) {
		var ev struct {
			Type     string `json:"type"`
			ThreadID string `json:"thread_id"`
			Message  string `json:"message"`
			Error    struct {
				Message string `json:"message"`
			} `json:"error"`
			Item struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Command string `json:"command"`
				Server  string `json:"server"`
				Tool    string `json:"tool"`
				Query   string `json:"query"`
			} `json:"item"`
		}
		if json.Unmarshal(line, &ev) != nil {
			return
		}
		switch ev.Type {
		case "thread.started":
			sessionID = ev.ThreadID
		case "item.started":
			switch ev.Item.Type {
			case "command_execution":
				t.activity("running " + oneLine(stripShell(ev.Item.Command), 60))
			case "mcp_tool_call":
				t.activity("using " + ev.Item.Server + " " + ev.Item.Tool)
			case "web_search":
				t.activity("searching " + oneLine(ev.Item.Query, 60))
			}
		case "item.completed":
			switch ev.Item.Type {
			case "agent_message":
				last = ev.Item.Text
			case "reasoning":
				t.activity("thinking")
			}
		case "turn.failed":
			errMsg = ev.Error.Message
		case "error":
			errMsg = ev.Message
		}
	})
	if b, err := os.ReadFile(lastPath); err == nil && len(strings.TrimSpace(string(b))) > 0 {
		last = string(b)
	}
	if t.Session != "" && sessionID == "" {
		sessionID = t.Session
	}
	if last == "" {
		if errMsg == "" && waitErr != nil {
			errMsg = waitErr.Error()
		}
		return nil, sessionID, fmt.Errorf("codex returned no review: %s", errMsg)
	}
	res, err := parseResult(last)
	if err != nil {
		return nil, sessionID, fmt.Errorf("codex: %w", err)
	}
	return res, sessionID, nil
}

// stripShell shows the command inside a `bash -lc '…'` wrapper.
func stripShell(cmd string) string {
	for _, p := range []string{"bash -lc ", "/bin/bash -lc ", "sh -c ", "zsh -lc "} {
		if rest, ok := strings.CutPrefix(cmd, p); ok {
			return strings.Trim(rest, `'"`)
		}
	}
	return cmd
}

// parseResult reads a review from an agent's final message: plain JSON, or
// JSON in a code fence or after some prose.
func parseResult(s string) (*result, error) {
	s = strings.TrimSpace(s)
	var r result
	if json.Unmarshal([]byte(s), &r) == nil {
		return &r, nil
	}
	if i, j := strings.Index(s, "{"), strings.LastIndex(s, "}"); i >= 0 && j > i {
		if err := json.Unmarshal([]byte(s[i:j+1]), &r); err == nil {
			return &r, nil
		}
	}
	return nil, fmt.Errorf("the final message is not a review in prowl's JSON format: %s", oneLine(s, 200))
}
