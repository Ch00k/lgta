# Security

The code under review is untrusted: it can carry instructions for the agents. This is what lgta does about that, and
what remains.

## What remains

- An agent can read its own token, API key or login, and could reveal it in a finding. For changes by people you do not
  trust, use an API key with a spending limit, and `--dry-run`, which posts nothing.
- An agent can send data to its model's own API with somebody else's key, or hide it in a request there.
- Inside the encrypted connection, the proxy cannot see which site a request names. A CDN that lets a request name
  another site than the connection does would pass it on.
- The proxy trusts the name lookup of the computer, and with TLS 1.3 it cannot see the certificate of the server.
  Someone who controls that lookup could receive what a misled agent sends.
- Nothing limits the processors that a container uses. The directory with the login of Codex has no size limit, so a
  misled agent can fill the disk until its time limit.
- The files with tokens are [not encrypted](configuration.md#tokens-and-keys).

## Containers

- Each agent runs in a disposable container with a read-only checkout and one credential. It never gets the token of
  your forge.
- A container runs with your user ID, because it has to read the checkout. When that is root, it runs as `nobody`. With
  rootless Docker, it runs as the container's root, which is your own account outside.
- With `userns-remap` or Docker's SELinux support, containers cannot read the checkout, so lgta stops and says so.
- A container ends by itself shortly after its time limit, also when lgta crashes.
- An answer of more than 4 MB is refused.

## The checkout

- `CLAUDE.md`, `AGENTS.md` and other instruction files are those of the target branch. A changed one is visible only in
  the diff.
- When such a file imports one that the change edits, such as `@docs/style.md`, the import is left without its `@`, so
  the agent does not load it as an instruction.
- The repository's own agent settings, hooks and MCP servers are not loaded.
- A symbolic link that can lead out of the checkout becomes a plain file with the link's target as its content.

## Network

- The container of an agent has no network, not even to the computer it runs on. Connections go through a proxy in a
  container of its own, which never gets a credential.
- The proxy lets the agent reach only the servers of its model, such as `api.anthropic.com`, on port 443. It checks the
  server name in the TLS connection too, and refuses an encrypted one. When an agent tries another server, lgta names
  that in its output.
- An agent never runs without its proxy.
- A computer that has internet access only through a proxy is not supported.
