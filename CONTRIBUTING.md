# Contributing

Thanks for helping. These rules apply to everyone, people and coding agents alike.

Your pull request will be reviewed with prowl, of course. The owl reads every line, and then a person does too.

## Building and testing

You need Go (the version in `go.mod`), `git` and the [GitHub CLI](https://cli.github.com).

```sh
go build              # or: task build
go test -race ./...   # or: task test, which also runs go vet
task bench            # prowl's benchmarks for its hot paths
```

`task install` builds into `~/.local/bin`. Tests never touch GitHub or a real agent: `internal/ghtest` fakes the GitHub API, and the TUI tests drive the whole app through `internal/tui/harness_test.go`. Start there when you test a change to the interface.

Every pull request gets a `ci` check, which `main` requires; the tests behind it run only when code, the files tests read, or a workflow change. On a pull request they run the full suite on Linux and vet the code for Windows and macOS, which catches code that doesn't build there. A change to `.goreleaser.yaml` also builds the AUR package on Arch with `makepkg`, installs it and runs it. Once merged to `main`, it runs the full suite on macOS too, the packages that don't need shell scripts on Windows, and the Arch package, so a change that only works on one system shows up there.

## Stay on task

- Do the task in front of you. A new idea becomes an issue, not part of the current pull request.
- Build for today. No option, abstraction or wrapper until something needs it, and no wrapper used once.
- Keep changes small. Remove more lines than you add when you can.
- Match the surrounding code. No new file or package when the change fits in an existing one, and no file so big it is hard to read.
- `internal/core` holds the behavior and has no terminal code: no keys, styles, onboarding tips or other TUI concepts, so another frontend can use it as it is. The TUI calls core and never reaches past it: it imports `core`, `config`, `docs` and `platform` from prowl, and core's API takes and returns core's own types. `TestLayers` in `layers_test.go` checks the boundary; extend it rather than work around it.
- Nothing specific to one user, team or organization goes in the code or the defaults. That belongs in the user's config.
- Examples in code, tests, docs, commits and pull requests use made-up names like `acme`, `alice` or `o/api`, never a real person, company or repository.
- The owl is prowl's mascot. Its drawings in `internal/tui/name.go`, their eyes and colors, and the logo in `docs/images/owl.svg` (with `owl.png`, the same logo for places that don't take SVG) stay as they are. `TestOwlDrawing` and `TestOwlLogo` pin them; change them only when the maintainer asks.

## Code

- Idiomatic Go: the package name matches its directory, errors are wrapped with context, `context.Context` comes first and is never stored.
- Specific, consistent names. Avoid generic ones like `data` or `manager`, and don't rename the same thing between layers.
- No comments inside function bodies. Doc comments stay short and explain the why the code can't show.
- Test exported behavior, not internals, in a test beside the code. Test-only code never reaches the binary.
- A change comes with the test that proves it.

## Commits

Commits follow [Conventional Commits](https://www.conventionalcommits.org). release-please builds the releases and the changelog from them, so the message is what users read.

```
<type>(<optional scope>)<optional !>: <description>
```

| Type | For |
| --- | --- |
| `feat` | a new feature |
| `fix` | a bug fix |
| `docs` | documentation only |
| `deps` | dependency updates |
| `style` | formatting, no code change |
| `refactor` | a change that neither fixes a bug nor adds a feature |
| `perf` | a performance improvement |
| `test` | tests only |
| `build` | the build, GoReleaser, install scripts |
| `ci` | the workflows |
| `chore` | anything else that doesn't touch the binary |
| `revert` | reverts an earlier commit |

- Lowercase and imperative, describing the change a user sees: `fix(inbox): keep drafts out of needs review`, not `Fixed bug`.
- A breaking change takes `!` after the type or scope, and a `BREAKING CHANGE:` footer saying what broke and what to do about it. prowl shows that text first in what's new, so it is the upgrade note users read. A squash merge keeps only the PR title, so put the whole message at the end of the PR description too, where release-please reads it:

  ```
  BEGIN_COMMIT_OVERRIDE
  feat(agent)!: let review agents run tests in a container

  BREAKING CHANGE: `local_commands` is removed. To let reviews run tests, set an image under `[agent.run_images]`, e.g. `"*" = "golang:1.27"`. This needs Docker.
  END_COMMIT_OVERRIDE
  ```
- Scopes are the area touched, such as `inbox`, `diff`, `agent`, `config` or `local`.

## Pull requests

- One change per pull request. Don't stack pull requests. Split the steps into commits instead.
- The title uses the commit format. Pull requests are squashed, so the title becomes the commit and the changelog line.
- The description says what changed and why, in prose a reviewer can follow without the diff.
- Docs change with the code. A new key, setting or command updates the README or `docs/` in the same pull request. The pages describe what prowl does without keys, so they work for any frontend; keys go in `docs/tui.md` and commands in `docs/cli.md`. `?` in the app lists every key except the leader's, which go in the leader menu (`leaderKeys` in `internal/tui/app.go`).
- Keep it reviewable in one sitting.
- A change you can see in the interface re-records the README's GIF and screenshots: `vhs docs/demo/demo.tape`. They come from made-up data in `internal/ghtest/demo.go`, so they never show a real account.
