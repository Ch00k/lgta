# lgta

Short for "Looks Good To Agent".

A command line tool that reviews your GitHub pull requests and GitLab merge requests on your own computer. Several AI
agents review each change, one of them checks and merges their findings, and you get a single review. It runs Claude
Code, Codex and pi, so it can use the subscriptions you already pay for.

**Alpha.** The configuration and the commands can change at any time.

## Install

You need Linux or macOS, git 2.43 or later, and Docker. Agents run in containers. lgta builds their image when it first
needs it, during `lgta init` or the first review. That takes a few minutes and about 2 GB of disk space.

```bash
curl -fsSL https://raw.githubusercontent.com/Ch00k/lgta/main/install.sh | sh
```

Later, `lgta update` installs the newest release. To build lgta yourself, see [Development](docs/development.md).

## Quick start

1. Set up lgta. It asks for your forge, the agents and their tokens:

   ```bash
   lgta init
   ```

2. Check the setup:

   ```bash
   lgta doctor
   ```

3. Review the pull request of the current branch, and post the review. `--dry-run` only prints it:

   ```bash
   lgta review
   ```

4. Teach your coding agents to have their changes reviewed:

   ```bash
   lgta skill install
   ```

The code under review can mislead an agent into revealing its token or API key. Before you review changes by people you
do not trust, read [Security](docs/security.md).

## Documentation

- [Configuration](docs/configuration.md): profiles, tokens, agents, several reviewers
- [Reviews](docs/reviews.md): options, follow-up reviews, commit status, exit codes, coding agents
- [History, log and updates](docs/history.md)
- [Security](docs/security.md): how agents are isolated, and what remains
- [Development](docs/development.md)

## Licence

[MIT](LICENSE)
