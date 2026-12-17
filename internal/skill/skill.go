// Package skill ships prowl's prowl-findings skill, which lets the coding
// agent in a checkout (Claude Code, Codex) act on prowl's review findings.
package skill

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

//go:embed SKILL.md
var Content []byte

// shipped is the sha256 of each SKILL.md a prowl release wrote, so prowl
// tells a skill an older prowl wrote from one you changed. When SKILL.md
// changes, add its hash.
var shipped = []string{
	"e69629bfe82ad7cace20d843e49be6ae6b37b1fea3eb8fd868dc2256aa8759db", // v0.1.0
	"7b1289036a00d5902a99e3cf2ba907b66d5edf56045ad1e0fab92f8fd7aa7b32", // v0.7.0
	"0f7609a6a80625e909e0ac1c179216d5bb48aa4d0af2ea051082e73d536dd1bc", // v0.13.0
}

const Name = "prowl-findings"

// Dir is where the skill goes for an agent: Claude Code's user skills by
// default, or Codex's with agent "codex".
func Dir(agent string) string {
	home, _ := os.UserHomeDir()
	if agent == "codex" {
		base := os.Getenv("CODEX_HOME")
		if base == "" {
			base = filepath.Join(home, ".codex")
		}
		return filepath.Join(base, "skills", Name)
	}
	base := os.Getenv("CLAUDE_CONFIG_DIR")
	if base == "" {
		base = filepath.Join(home, ".claude")
	}
	return filepath.Join(base, "skills", Name)
}

// Install writes the skill into dir and returns the path.
func Install(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("install: %w", err)
	}
	path := filepath.Join(dir, "SKILL.md")
	return path, os.WriteFile(path, Content, 0o644)
}

// Dirs is the agents' default skill dirs, then the dirs `prowl skill
// install` recorded, each once.
func Dirs(recorded []string) []string {
	dirs := []string{Dir("claude"), Dir("codex")}
	for _, dir := range recorded {
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// Found is the dirs holding the skill: ours, as a prowl release wrote it,
// which `prowl uninstall` removes, or changed, by you, which it leaves.
func Found(dirs []string) (ours, changed []string) {
	for _, dir := range dirs {
		b, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
		if err != nil {
			continue
		}
		sum := sha256.Sum256(b)
		if slices.Contains(shipped, hex.EncodeToString(sum[:])) {
			ours = append(ours, dir)
		} else {
			changed = append(changed, dir)
		}
	}
	return ours, changed
}

// Refresh writes this prowl's skill over each one in dirs an older prowl
// wrote, going on past a dir it can't write. It leaves the ones you changed
// and returns them.
func Refresh(dirs []string) (changed []string, err error) {
	ours, changed := Found(dirs)
	var errs []error
	for _, dir := range ours {
		_, err := Install(dir)
		errs = append(errs, err)
	}
	return changed, errors.Join(errs...)
}

// Remove deletes the skill from dir, and dir when nothing else is in it.
func Remove(dir string) error {
	if err := os.Remove(filepath.Join(dir, "SKILL.md")); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove skill: %w", err)
	}
	_ = os.Remove(dir)
	return nil
}
