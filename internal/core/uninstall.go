package core

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/tmstorm/prowl/docs"
	"github.com/tmstorm/prowl/internal/agent"
	"github.com/tmstorm/prowl/internal/config"
	"github.com/tmstorm/prowl/internal/platform"
	"github.com/tmstorm/prowl/internal/skill"
)

// Footprint is what prowl put on this machine, for `prowl uninstall`.
type Footprint struct {
	Service   bool     // prowl watch runs at login
	Checkouts []string // your checkouts holding prowl's review worktrees or refs
	Skills    []string // prowl-findings skills as a prowl release wrote them
	Man       []string // the man pages the install script put in ManDir
	Kept      []string // prowl-findings skills you changed, which stay
	Binary    string   // the prowl binary, when prowl may remove it
	Command   string   // what removes prowl when something else owns it
	Dirs      []string // the config and data dirs, with purge
	Images    []string // the agent's run images, which stay: you may use them elsewhere
}

// FindFootprint lists what uninstalling the prowl at exe removes, skillDirs
// being where `prowl skill install` wrote the skill. purge adds the config
// and data dirs; without it they stay for a reinstall.
func FindFootprint(cfg config.Config, exe string, skillDirs []string, purge bool) Footprint {
	f := Footprint{Service: platform.ServiceInstalled(), Checkouts: agent.Checkouts(cfg.ExpandedRepoRoots())}
	f.Skills, f.Kept = skill.Found(skill.Dirs(skillDirs))
	if dir := ManDir(); dir != "" {
		f.Man = slices.DeleteFunc(docs.ManPaths(dir), func(p string) bool { return !exists(p) })
	}
	switch o := owner(exe); o {
	case "":
		f.Binary = exe
	case "readonly":
		f.Command = "remove " + exe + " by hand"
	default:
		f.Command = map[string]string{"brew": "brew uninstall prowl", "scoop": "scoop uninstall prowl", "aur": "sudo pacman -R prowl-bin"}[o]
	}
	if purge {
		f.Dirs = []string{config.Dir(), config.DataDir()}
	}
	f.Images = slices.Compact(slices.Sorted(maps.Values(cfg.Agent.RunImages)))
	return f
}

// Uninstall removes everything in f, the binary last, and returns what it
// couldn't remove. When anything else fails the binary stays, so `prowl
// uninstall` can run again to finish.
func Uninstall(f Footprint) error {
	var errs []error
	if f.Service {
		errs = append(errs, platform.UninstallService())
	}
	for _, dir := range f.Checkouts {
		errs = append(errs, agent.CleanCheckout(dir))
	}
	for _, dir := range f.Skills {
		errs = append(errs, skill.Remove(dir))
	}
	for _, page := range f.Man {
		if err := os.Remove(page); err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", page, err))
		}
	}
	for _, dir := range f.Dirs {
		if err := platform.RemoveAll(dir); err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", dir, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w\nprowl stays so prowl uninstall can finish", err)
	}
	if f.Binary != "" {
		return platform.RemoveBinary(f.Binary)
	}
	return nil
}
