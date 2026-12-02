package skill_test

import (
	"github.com/tmstorm/prowl/internal/skill"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestSkillFrontmatterAndInstall(t *testing.T) {
	s := string(skill.Content)
	if !strings.HasPrefix(s, "---\nname: "+skill.Name+"\ndescription: ") {
		t.Fatalf("SKILL.md frontmatter must start with name %q and a description", skill.Name)
	}
	for _, must := range []string{"prowl findings", "Do not commit, push, or post", "changes requested on my PR", "never dropped", "thread ID"} {
		if !strings.Contains(s, must) {
			t.Errorf("skill lost %q", must)
		}
	}
	dir := t.TempDir()
	path, err := skill.Install(filepath.Join(dir, skill.Name))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != s {
		t.Fatal("installed skill differs from the embedded one")
	}
}

// An update rewrites a skill an older prowl wrote and leaves one you
// changed, in the agents' dirs and in a dir you installed it to. The skill
// this prowl writes counts as an older prowl's to the next one.
func TestRefresh(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	old, err := os.ReadFile(filepath.Join("testdata", "SKILL-v0.1.0.md"))
	if err != nil {
		t.Fatal(err)
	}
	custom := filepath.Join(t.TempDir(), skill.Name)
	write := func(dir string, b []byte) {
		t.Helper()
		_ = os.MkdirAll(dir, 0o755)
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(skill.Dir("claude"), old)
	write(skill.Dir("codex"), []byte("my own version"))
	write(custom, old)

	dirs := skill.Dirs([]string{skill.Dir("claude"), custom})
	if want := []string{skill.Dir("claude"), skill.Dir("codex"), custom}; !slices.Equal(dirs, want) {
		t.Fatalf("dirs: %v", dirs)
	}
	changed, err := skill.Refresh(dirs)
	if err != nil || !slices.Equal(changed, []string{skill.Dir("codex")}) {
		t.Fatalf("changed: %v, %v", changed, err)
	}
	for _, dir := range []string{skill.Dir("claude"), custom} {
		if b, _ := os.ReadFile(filepath.Join(dir, "SKILL.md")); string(b) != string(skill.Content) {
			t.Errorf("%s wasn't refreshed", dir)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(skill.Dir("codex"), "SKILL.md")); string(b) != "my own version" {
		t.Error("the changed skill was overwritten")
	}
	if ours, _ := skill.Found(dirs); len(ours) != 2 {
		t.Errorf("add SKILL.md's sha256 to shipped in skill.go: this prowl's skill isn't listed (%v)", ours)
	}
}

// A dir prowl can't write doesn't stop it refreshing the ones after it.
func TestRefreshGoesOn(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a file the test can't write")
	}
	old, err := os.ReadFile(filepath.Join("testdata", "SKILL-v0.1.0.md"))
	if err != nil {
		t.Fatal(err)
	}
	stuck, next := t.TempDir(), t.TempDir()
	for _, dir := range []string{stuck, next} {
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), old, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Chmod(filepath.Join(stuck, "SKILL.md"), 0o444)
	if _, err := skill.Refresh([]string{stuck, next}); err == nil {
		t.Error("the dir it couldn't write wasn't reported")
	}
	if b, _ := os.ReadFile(filepath.Join(next, "SKILL.md")); string(b) != string(skill.Content) {
		t.Error("the dir after the one it couldn't write wasn't refreshed")
	}
}
