# History, log and updates

## Look back

```bash
lgta list                                       # the changes, with the latest review of each on this machine
lgta show https://github.com/owner/name/pull/1  # the last review of a change
lgta usage --since 7d                           # tokens and cost by profile and reviewer; also --since 2026-12-24
```

- `show` prints the findings with who found them, the address and ID of the thread in which to answer each, who has
  answered, and whether it is resolved. Unresolved findings of earlier reviews follow, with a note when the last review
  found them fixed or settled by an answer. Without a review, the exit code is 1.
- `show` also says how many of the rounds are used, such as "Round 2 of 3", and after a follow-up review, since which
  review it covers what is new.
- `show` also works in a repository that `repositories` leaves out. If several profiles have a forge on its server then,
  name one with `--profile`.
- `show` also works for a review that another machine posted. What the judge dropped and what the review cost are known
  only on the machine that ran it.
- `list` does not ask GitHub or GitLab. It has only the reviews of this machine, and a state is the one that lgta saw
  last. The number of allowed rounds is that of the profile, also for a change with `lgta: once`. It is unknown when no
  profile or several have the repository.
- `usage` covers 30 days unless `--since` says otherwise. For a subscription, it shows what the same use would cost at
  API prices. With `--profile work`, it covers only that profile. After you rename a profile, its earlier reviews stay
  under the old name, which `--profile` takes too. For reviews from before lgta kept the name, it is unknown.
- All three print JSON with `--json`.

Every review that ran is kept in `~/.local/share/lgta/lgta.db`, also dry runs and failed ones. A new version of lgta
upgrades that file when it first uses it. An older lgta then refuses the file: run `lgta update`, and do not delete the
file.

To compare reviewers and settings later, the file also has what no command shows:

- the effort and the focus of the reviewer in each run, and the exact model that the agent reported. Codex does not
  report it, and pi only names the requested model with some providers.
- the version of lgta
- the lines that the change adds and removes, and those that the reviewers got. In a review of what is new, the
  latter count from the last review, but a file counts as a whole if lgta cannot tell what is new in it. Files that lgta
  leaves out do not count.
- the findings below `min_severity`

The cache in `~/.cache/lgta` has a clone of each repository. A review removes the clones that no review has used for 30
days. If no lgta runs, you can delete the whole cache: the next review clones again.

## The log

`~/.local/state/lgta/lgta.log` has what all reviews on this machine do, while they do it:

```bash
tail -F ~/.local/state/lgta/lgta.log                     # everything
tail -F ~/.local/state/lgta/lgta.log | grep -v ' DEBUG '  # without the steps of the agents
grep 'owner/name#1 ' ~/.local/state/lgta/lgta.log        # one pull request
```

- `INFO` lines are the profile that a review uses, its progress, the findings, and what the judge dropped and why.
- `DEBUG` lines are what each agent does: the files it reads, its searches and commands, what it says, and what it finds
  before the judge checks it. Agents can quote code there.
- `ERROR` lines say why a review failed.

Only you can read the file. At 10 MB it becomes `lgta.log.1`, in place of the one before.

## Update

```bash
lgta update
```

This installs the newest release from GitHub in place of the lgta that you run. It checks that the release is signed by
lgta's author and newer than yours, and changes nothing otherwise.

- A review that is running goes on with the old version.
- The next review may build a new image for the agents. Docker keeps the layers of the old one in its build cache.
  `docker builder prune` frees them, together with those of your other builds.
- If you may not replace the file of lgta, the command says how to run it with `sudo`. Run `lgta skill install`
  afterwards if you use the skill.
- If Homebrew, npm, the package manager of your system or `go install` installed lgta, update it there.
- An lgta that you built yourself is replaced only if you ran `make build` on the unchanged code of a release.
  Otherwise, build it again.
