# Configuration

`lgta init` asks for your forge, the agents and their tokens, and writes a profile, by default
`~/.config/lgta/personal.toml`. All agents that you pick review every change, and the first one is the judge. lgta keeps
the tokens that you paste. For a Claude or ChatGPT subscription, it signs you in. You can have
[several profiles](#several-profiles), for example one for work. For a GitHub account and a Claude subscription, the
file is:

```toml
# lgta may review every repository that the token reaches. To limit that, add repositories = ["owner/*"].
[forges.github]
type = "github"
token_file = "personal-github-token"

# "lgta login claude" creates the token, which is valid for a year. The model can be any that "claude --model" takes.
[reviewers.claude]
agent = "claude"
auth = "subscription"
token_file = "personal-claude-token"
model = "opus"
effort = "high"

# The reviewers of a change that does not name others. The judge checks their findings.
[review]
reviewers = ["claude"]
judge = "claude"
```

## Tokens and keys

You can go on editing the profile. It never holds a secret, because coding agents read it. Each token has one of these:

| Setting         | Where the token is                                           |
| --------------- | ------------------------------------------------------------ |
| `token_file`    | In the file with this name in `~/.local/share/lgta/auth`     |
| `token_env`     | In the variable with this name                               |
| `token_command` | This command prints it, for example `pass show github-token` |

`init` uses `token_file`. For another source, or a second forge, edit the profile.

With an API key, use `auth = "api-key"` with `key_file`, `key_env` or `key_command`. To save a token or key, or to
replace one, name its file: `lgta token personal-github-token`. `lgta doctor` lists the files that are missing.

To sign in to a Claude subscription later, run `lgta login claude`. It runs `claude setup-token` in a container and
keeps the token, which is valid for a year. Then sign in again. You do not need Claude Code on your computer.

lgta refuses a file that other users of the computer can read. The files are not encrypted, so tell your coding agents
not to open that directory. In Claude Code, `"deny": ["Read(~/.local/share/lgta/auth/**)"]` under `permissions` in
`~/.claude/settings.json` does that for its tool for reading files. If `XDG_DATA_HOME` is set, the directory is
`$XDG_DATA_HOME/lgta/auth`, and the rule has to name that one, such as `Read(//data/lgta/auth/**)`.

## Check the setup

`model` and `effort` go to the agent as they are. After a change, check the setup:

```bash
lgta doctor
```

It says what to do about each problem, and ends with exit code 1 if there is one. What a token may do is checked in the
repositories that `repositories` names without a `*` or `!`, and in the one of the current directory. For another one,
add its address: `lgta doctor https://github.com/owner/name`. `--json` prints the checks for a program.

## Permissions of a token

A few things that `init` does not say:

- The link to create a token fills in the permissions. For GitHub, choose your repositories under "Repository access".
- A fine-grained GitHub token covers one owner. Add a `[forges.<name>]` section for each. A classic token needs the
  scope `repo`.
- Access to "Issues" is optional. It lets the reviewers read the issues that a pull request links to.
- Write access to "Commit statuses" is optional. It lets lgta show on the pull request that a review is running or
  finished, and keeps two machines from reviewing the same change at the same time.
- Write access to "Contents" is optional. GitHub wants it from a fine-grained token before lgta can resolve the threads
  of findings that are fixed or settled by a reply. It also lets whoever has the token push code. Without it, lgta leaves
  these threads open.
- To only print reviews, read access is enough, or on GitLab the scopes `read_api` and `read_repository`.
- A fine-grained GitLab token also needs the permissions to read and create commit statuses, and your account at least
  the Developer role in the project. A GitLab of your own has to be version 17.0 or later.

## Subscription or API key

A subscription is for reviews of your own changes. For public repositories, use an API key. Claude Code can use paid
credits when your plan is used up. lgta stops a review as soon as that happens, but the first answer is still charged.
[Turn credits off](https://claude.ai/settings/usage) to prevent that.

The code under review can mislead an agent into revealing its token or API key in a finding. For changes by people you
do not trust, use an API key with a spending limit, and `--dry-run`, which posts nothing.

## pi

[pi](https://pi.dev) runs models of many providers with an API key, such as DeepSeek, OpenRouter, Mistral or xAI:

```toml
[reviewers.deepseek]
agent = "pi"
auth = "api-key"
key_file = "personal-deepseek-key"
model = "deepseek/deepseek-flash"
effort = "high"
```

- `model` is the provider and the exact name of its model. For OpenRouter that is, for example,
  `openrouter/deepseek/deepseek-v4.1-flash`.
- `effort` is `off`, `minimal`, `low`, `medium`, `high`, `xhigh` or `max`. Most models have only some of them.
- Azure, Bedrock, Cloudflare and Vertex AI do not work, because they need more than a key.

## Codex

With a ChatGPT subscription, sign in once:

```bash
lgta login codex
```

It shows a link and a code. If ChatGPT does not accept the code, turn on device code login in its security settings, or
ask the admin of your workspace to allow it. lgta keeps the login in `~/.local/share/lgta/auth/codex` for its own
reviews. The login of a Codex that you use yourself is neither read nor changed. With
[several profiles](#several-profiles), name the one to sign in for: `lgta login codex --profile personal`. Then add a
reviewer:

```toml
[reviewers.codex]
agent = "codex"
auth = "subscription"
model = "gpt-6.2-sol"
effort = "medium"
```

If you have bought ChatGPT credits, Codex may use them once your plan is used up. lgta does not notice that.

With an API key, use `auth = "api-key"` and `key_file = "personal-codex-key"`. No sign-in is needed. Codex does not
report what a review costs, so `max_usd_per_day` cannot count it. A review with it says so.

Reviewers of the same profile share its ChatGPT login and take turns. The login is readable to the agent, which reads
the code under review. OpenAI asks not to use a ChatGPT login in automation for public repositories, so use an API key
for those.

## Several reviewers

Give each reviewer a `use_for` line, so that you and your coding agent know when to pick it. `lgta reviewers` lists the
reviewers of all profiles, and with the address of a repository or change, those for a review there. `focus` tells the
reviewer itself what to look for.

```toml
[reviewers.security]
agent = "claude"
auth = "subscription"
token_file = "personal-claude-token"
model = "opus"
effort = "xhigh"
focus = "security: input handling, permissions, secrets, dependencies"
use_for = "changes to login, permissions, user input or dependencies"
```

With `local_only = true`, a reviewer reviews only local branches: `lgta review --base` can use it, and a review of a pull
request or merge request that names it fails. It cannot be a default reviewer or the judge, because those are for pull
requests too.

The examples below have all reviewers of a profile. Only the `[forges.<name>]` sections are left out.

**Two subscriptions, no API costs.** Codex needs `lgta login codex` once.

```toml
[reviewers.claude]
agent = "claude"
auth = "subscription"
token_file = "personal-claude-token"
model = "opus"
effort = "high"

[reviewers.codex]
agent = "codex"
auth = "subscription"
model = "gpt-6.2-sol"
effort = "medium"

[review]
reviewers = ["claude", "codex"]
judge = "claude"
```

**One subscription, three depths.** `claude` runs by default. `--with claude-deep` picks another one, and so does the
line `lgta: reviewers=claude-deep` in the description of a change.

```toml
[reviewers.claude-quick]
agent = "claude"
auth = "subscription"
token_file = "personal-claude-token"
model = "haiku"
effort = "low"
use_for = "documentation, renames, version bumps"

[reviewers.claude]
agent = "claude"
auth = "subscription"
token_file = "personal-claude-token"
model = "sonnet"
effort = "medium"

[reviewers.claude-deep]
agent = "claude"
auth = "subscription"
token_file = "personal-claude-token"
model = "opus"
effort = "max"
use_for = "security, concurrency, data migrations, public APIs"

[review]
reviewers = ["claude"]
judge = "claude"
```

**API keys only, low cost.** For public repositories, or without a subscription.

```toml
[reviewers.deepseek]
agent = "pi"
auth = "api-key"
key_file = "personal-openrouter-key"
model = "openrouter/deepseek/deepseek-v4.1-flash"
effort = "high"

[reviewers.haiku]
agent = "claude"
auth = "api-key"
key_file = "personal-claude-key"
model = "haiku"
effort = "medium"

[review]
reviewers = ["deepseek", "haiku"]
judge = "haiku"
max_usd_per_day = 5
```

## Limit the repositories

lgta may review every repository that the token reaches. To limit that, name the repositories in the profile:

```toml
[forges.github]
type = "github"
token_file = "personal-github-token"
repositories = ["owner/name", "other-owner/*"]
```

A `!` leaves repositories out:

| `repositories`               | What lgta may review                   |
| ---------------------------- | -------------------------------------- |
| `["owner/*"]`                | Only the repositories of `owner`       |
| `["!owner/*"]`               | All except those of `owner`            |
| `["owner/*", "!owner/name"]` | Those of `owner`, but not `owner/name` |

The order does not matter: what one entry leaves out stays out. On GitLab, `group/*` does not cover the subgroups of the
group, but `!group/*` leaves them out too.

In any other repository, `lgta review` stops before a reviewer sees the code, and the exit code is 2. For a branch that
you pushed to a fork, the repository with the pull request counts. If you have [several profiles](#several-profiles) for
its server, one has to cover the fork too, or you pass the address of the pull request.

`lgta review --base` goes by the remotes of the clone. If one of them is left out, it stops too, also in a fork. It
cannot tell where a clone belongs that has no remote, or one that is not on a forge in any profile, such as a local path
or an alias from `~/.ssh/config`. To review such a clone, name the profile:
`lgta review --base origin/main --profile personal`.

## Several profiles

A profile is a file in `~/.config/lgta` that ends in `.toml`. Each has its own forges, reviewers, judge and limits. With
one for work, the code of your employer gets only to the subscription of your employer. This is `personal.toml`:

```toml
[forges.github]
type = "github"
token_file = "personal-github-token"

[reviewers.claude]
agent = "claude"
auth = "subscription"
token_file = "personal-claude-token"
model = "opus"
effort = "high"

[reviewers.codex]
agent = "codex"
auth = "subscription"
model = "gpt-6.2-sol"
effort = "medium"

[review]
reviewers = ["claude", "codex"]
judge = "claude"
```

And this is `work.toml`:

```toml
[forges.gitlab]
type = "gitlab"
token_file = "work-gitlab-token"

[reviewers.claude]
agent = "claude"
auth = "subscription"
token_file = "work-claude-token"
model = "opus"
effort = "high"

[review]
reviewers = ["claude"]
judge = "claude"
```

- To add a profile, run `lgta init` again. It asks for the name, or takes it from `lgta init --profile work`. It never
  changes the profiles that you have. If another one uses the same server, it asks which repositories belong to the new
  one, and says what to change in the other.
- No name is special. It can have letters, digits, `-` and `_`.
- For a profile elsewhere, pass its path: `--profile ./work.toml`. Its name ends with a code, such as `work-1a2b3c4d`,
  so that it shares neither the Codex login nor the spending limit of another `work.toml`. Symbolic links do not change
  the name, but a link in `~/.config/lgta` has its own.
- Each profile has token files of its own. `init` names them after the profile, such as `work-gitlab-token` and
  `work-claude-token`.
- Each profile with a Codex subscription needs a sign-in of its own, such as `lgta login codex --profile work`. Two
  profiles can use the same ChatGPT account, with a sign-in for each. One profile can have only one account.
- After you rename a profile, sign in to Codex again, because the login belongs to the name.

lgta finds the profile for a review by itself, and the review says which one it uses:

| Command                      | The profile that it uses                              |
| ---------------------------- | ----------------------------------------------------- |
| `lgta review <url>`          | The one with a forge for the repository of the change |
| `lgta review`                | The same, for the remote of the current branch        |
| `lgta review --base`         | The one with a forge for the remotes of the clone     |
| Any command with `--profile` | The named one: `--profile work`, or a path            |

When it is not clear which one that is, no review starts, and the exit code is 2:

- **Several profiles have the repository.** This happens when both have a forge on the same server. Give both
  [`repositories`](#limit-the-repositories), for example `["!work/*"]` in one and `["work/*"]` in the other.
- **The remotes of a clone belong to several profiles, or one is not on a forge in any of them.** Add `--profile` if the
  reviewers of one profile may see the code.
- **The pull request is in a repository of another profile than your fork.** Pass the address of the pull request.
- **Several profiles have a forge on the server of your fork, but none covers the fork.** Pass the address of the pull
  request.
- **One of the profiles is broken.** The repository could belong to that one. With `--profile`, only the named one is
  read.

Even with `--profile`, a repository that `repositories` leaves out is not reviewed. Neither `--with` nor the description
of a change can pick a reviewer of another profile.
