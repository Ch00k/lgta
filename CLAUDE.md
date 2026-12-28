# lgta

A command line tool that reviews pull requests and merge requests with several AI agents. What users read is in
`README.md` and `docs/`. Releases and the signing key: `docs/development.md`.

**Stage:** alpha (0.0.x). No backward compatibility and no migrations of the configuration before 0.1.0. Only the
database is upgraded, see `internal/store`.

## Commands

`make build` (gives `bin/lgta`), `make test`, `make test-integration` (Docker or network, build tag `integration`),
`make lint`, `make fmt`.

Integration tests without their token are skipped. The variables are `LGTA_CLAUDE_CODE_OAUTH_TOKEN`, `LGTA_GITHUB_TOKEN`
and `LGTA_GITLAB_TOKEN`, which come from direnv (`direnv exec . make test-integration`), and `DEEPSEEK_API_KEY`, which
`pi auth print-api-key --provider deepseek` prints. The tests with that one cost about 0.01 USD.

`make test TEST_FLAGS=-race` needs a C compiler and cgo. CI runs it that way.

## Packages

- `internal/cli`: commands, output, exit codes. Wrap an error in `misuseError` when the user fixes it on the command
  line or in the configuration. `document.go` is the JSON of `review` and `show`: every key is always there, with null
  for what is not known. `init` never changes a profile or a token that is there.
- `internal/config`: the profiles (`.toml` files), their validation, and secrets. Rules for settings go into
  `Forge.Check` and `Reviewer.Check`, which `init` uses too. Every command has to go through `Files`, and a found change
  through `Files.CheckChange`: code must never get to the reviewers of another profile. Only `Name` may name a profile,
  because its login, usage and limits go by that. The documentation and error messages show `example.toml` too.
- `internal/forge`: changes, the `Forge` interface, URLs. Imports no other package of lgta. `github` and `gitlab` below
  it implement the interface. Every text of a model that goes to a forge goes through its Markdown functions
  (`ReplaceText`, `CodeBlock`, `Close`, `Cut`). Only `certainCode` decides what is code there; never let a Markdown
  parser do it.
- `internal/control`: the `lgta:` lines in descriptions and comments.
- `internal/gitrepo`: cached clones, diffs, what is new since an earlier revision, checkouts. Its tests run with a git
  configuration that breaks everything it can, see `TestMain`.
- `internal/agent`: the `Agent` interface, findings and their JSON schema. Imports no other package of lgta. `claude`,
  `codex` and `pi` below it run the agents. Their `testdata` has runs of the pinned version, so record them again when
  that changes. Those of Codex are written after its source, not recorded.
- `internal/agents`: sets up the agent for a reviewer in the profile.
- `internal/container`: builds the image and runs one disposable container per task. The `Dockerfile` says next to each
  pinned version what else a newer one needs. Call `Runner.Prepare` before starting a time limit, because the build
  takes minutes. A task reaches only its `Task.Hosts`, through a proxy container (`proxy.mjs`).
- `internal/review`: the pipeline: limits, splitting, prompts (`reviewer.md`, `judge.md`), reviewers, the judge,
  printing and posting. After a change of a prompt, review pull request 3 of the sandbox with the built binary and
  `--dry-run`.
- `internal/coordinate`: one change the whole way: control lines, the lock on this machine, the claim through the commit
  status, posting, the last status.
- `internal/store`: the SQLite database. For every change of `schema.sql`, add a step at the end of `steps` in
  `steps.go`, whose comment has the rules, and a test that the statements of the version before still work. Never edit a
  committed step, nor `testdata/version5.sql`.
- `internal/display` and `internal/logfile`: the progress of a review on the terminal, and the log of all reviews. What
  goes to `Pipeline.Progress` is in both, what goes to `Pipeline.Log` only in the log.
- `internal/skill`: `SKILL.md`, which teaches coding agents to use lgta. `TestSkillCommands` checks that its commands
  and flags exist. After a change of the command line, check yourself what it says about them.
- `internal/update`: installs the newest release. The address and the public key are in the source, and only tests link
  others: never read them from the environment or the configuration. Every release runs `version` and
  `skill install --only-update` of later ones, so keep these working. `lgta update` and `install.sh` rely on the file
  names in `.goreleaser.yaml`.

## Rules

- Never print, log or commit a secret, and never put one in a command argument, an image or a file. Only files in
  `config.AuthDir` may have one, and only the user may have access to them. Errors name the setting, not its value.
- The code under review is hostile. So is everything an agent returns. Keep `docs/security.md` correct.
- Errors say what to do next. Results go to stdout, everything else to stderr.
- Tests never touch the real configuration, cache, logins, database or home directory. To try the binary, set
  `XDG_DATA_HOME`, `XDG_STATE_HOME` and `XDG_CACHE_HOME`, but behind `direnv exec . env`, because direnv itself needs
  the real `XDG_DATA_HOME`. `lgta skill install` needs a temporary `HOME`.

## Sandbox

Tests with a real forge write only to `github.com/Ch00k/lgta-sandbox` and `gitlab.com/Ch00k/lgta-sandbox`. Pull request
3 and merge request 5 there are fixtures with planted defects and instructions for the reviewer. Leave them open and
post nothing on them. The tokens can also reach the user's real changes elsewhere: never print their titles or
addresses, and never write to them.
