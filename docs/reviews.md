# Reviews

```bash
lgta review https://github.com/owner/name/pull/1  # a pull request
lgta review                                       # the open pull request of the current branch
lgta review --base origin/main                    # the commits of the current branch, without a pull request
```

The review is printed, and posted on the pull request or merge request from your account:

- Each finding is a comment on its lines, with its severity, such as `[MAJOR]`, and who found it. A small fix comes as a
  suggestion that you can apply. GitHub has no threads for findings outside the diff, so these are in the summary there.
- The summary counts the findings. It also lists findings of earlier reviews, those that are still open and those that
  are fixed or settled, and what was not reviewed. It ends with "Reviewed by lgta" and a link to lgta.

## Follow-up reviews

When a review finds that a finding of lgta is fixed in the code, or that a reply in its thread settles it, it resolves
the thread. A thread with a new comment or one of somebody outside the project stays open. When no other review follows,
as after the last round, nothing checks a fix or a reply, and lgta leaves the thread open. A coding agent with the
[skill](#coding-agents) then closes it.

A new review does not repeat what an open thread already says. If a finding is intended, reply in its thread with the
reason, and later reviews leave it out. Only replies by members of the project and by you count. A resolved thread
without such a reply settles a finding only until its code changes. A defect that is still there is then reported again.

After the first review, only what is new since the last one is reviewed, also after a rebase or a squash. If a rebase
leaves nothing new, no reviewer runs, and only the commit status says so, or a short comment if the token may not write
statuses. Files in which the rebase had a conflict are reviewed as a whole. A review also checks which earlier findings
are fixed.

A change gets 3 reviews, and the summary of the last one says so. After that, `lgta review` stops with exit code 3.
`rounds = 5` under `[review]` allows more. Reviews with `--dry-run` or `--base` do not count, and neither does one that
has nothing to review.

A comment on the change with only `lgta: review` starts the count again, for the next `lgta review`. With
`lgta: review full`, that review covers everything. Only comments from your own account count.

## Options

On a terminal, a line for each reviewer and the judge shows its state, time and tokens. Elsewhere there is a line when
something changes, and one every 3 minutes otherwise. All of that goes to stderr, only the review to stdout.

- `--full` reviews everything, also what an earlier review covered. It counts as a review too. Without it, when nothing
  is new since the last review, that one is printed again.
- `--dry-run` prints the review and posts nothing. A closed or merged change needs it.
- `--with sonnet,opus` picks other reviewers from the profile than the ones in `review.reviewers`.
- `--base` leaves out uncommitted changes, and says so if there are any. It also prints what the judge dropped, because
  `lgta show` cannot do that without a pull request.
- `--json` prints the review for a program, in the same form as `lgta show <url> --json`. Every key is always there, and
  null means that there is no value or that it is not known.
- `min_severity = "major"` under `[review]` leaves out minor findings.
- `reviewer_timeout = "20m"` under `[review]` limits how long a reviewer may take.
- `focus = "security"` in a reviewer's section tells it what to look for. Pick such a reviewer with `--with` or in
  `review.reviewers`. It always runs together with one that has no focus, so that nothing else is missed.

## What is reviewed

A file `REVIEW.md` in the root of the target branch tells the reviewers what matters in your project.

These files are not reviewed, but the review lists them:

- files that `.gitattributes` marks as `linguist-generated` or `linguist-vendored`;
- lock files such as `package-lock.json`, `yarn.lock`, `go.sum` and `Cargo.lock`. The reviewers know only which of them
  changed, so nobody notices when one has been tampered with. To have one reviewed, add a line such as
  `package-lock.json linguist-generated=false` to `.gitattributes`;
- binary files.

`.gitattributes` counts as it is in the target branch.

A large change is split into parts, and every reviewer reviews every part. Then the `judge`, one of the reviewers in the
profile, checks each finding against the code with its own model and effort. For others than those of a reviewer that
you have, add a `[reviewers.<name>]` section and name it as the `judge`. The judge merges findings about the same defect
and drops wrong ones. `--json` and `lgta show` tell what it dropped and why. The review fails when the judge fails, or
when no reviewer without a focus finishes one of the parts. The findings so far are still printed, marked as unchecked,
and the exit code is 1.

## Usage limits

Before a review starts, lgta asks each subscription how much of it is used. `max_5_hour_percent = 80` under `[review]`
skips the reviewers whose 5-hour limit is used to 80% or more, and `max_weekly_percent = 80` does the same for the
weekly limit. Reviewers whose login is rejected are skipped too. If that leaves no judge, or no reviewer without a
focus, the review stops and says why, and when the limit resets.

`max_usd_per_day = 20` under `[review]` limits what the reviewers on API keys cost from midnight to midnight. Each
profile has its own limit, and only its own reviews count. Once that is spent, they are skipped in the same way. It is
checked before each review, so a review that has started can go over it.

## Lines in the description

In the description of a change that you opened, each on a line of its own:

- `lgta: reviewers=sonnet,opus` picks the reviewers. `--with` counts more.
- `lgta: once` allows one review instead of 3.
- `lgta: skip` tells coding agents not to start a review, unless you ask for one. `lgta review` still works.

To hide such a line from readers, put it alone in an HTML comment on a line of its own: `<!-- lgta: skip -->`. If a pull
request template contains one as an example, it takes effect.

## Commit status

If the token may write commit statuses, the change shows one called `lgta`:

| Status                            | Meaning                                                                                                                                                |
| --------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Pending                           | A review is running                                                                                                                                    |
| Success                           | The review is finished. The status counts the findings and links to the review                                                                         |
| Failure                           | The review failed, or the description names a reviewer that does not exist                                                                             |
| Error (GitHub), canceled (GitLab) | There is no review, because it was stopped, a usage limit was reached, a login or API key was rejected, or the AI model was unavailable. Start another |

Findings never make it red. After a rebase that leaves nothing to review, the new revision gets "Nothing new to review",
with the number of findings that are still open.

Only one lgta at a time reviews a change. A second one, also on another machine, waits and then shows that review. With
`--full` it then starts its own. After a crash, the same machine can start again at once, and another one after 3 hours.

Without the permission, two machines can review the same change at the same time. The first to finish posts its review,
and the other one only prints its own.

## Right after a push

Right after `git push`, `lgta review` waits up to a minute until the pull request or merge request shows the push. If
the token cannot read the fork with the branch, it says so, and can review the revision before the push.

## Exit codes

| Code | Meaning                                                                         |
| ---- | ------------------------------------------------------------------------------- |
| 0    | Done, also when the review has findings                                         |
| 1    | Something failed                                                                |
| 2    | The command line or the configuration is wrong, or lgta may not review the code |
| 3    | No review, because the change has had all of them                               |
| 130  | Interrupted                                                                     |

## Coding agents

```bash
lgta skill install
```

This teaches the coding agents on your machine to have their changes reviewed: to pick reviewers, start the review, fix
the findings or answer them, close the threads at the end, and tell you what is left. `lgta update` also updates the
skill. After any other update of lgta, run the command again.

| Agent       | Where the skill goes    |
| ----------- | ----------------------- |
| Claude Code | `~/.claude/skills/lgta` |
| Codex, pi   | `~/.agents/skills/lgta` |

A skill of the same name that is not from lgta is left alone. `lgta` has to be in a directory of your `PATH`, and the
agent needs `gh` or `glab` to answer findings and to close threads.

Coding agents start reviews in every repository that lgta may review and that you can push to. They pick from what
`lgta reviewers <url>` lists for the repository. A judge that is not one of the default reviewers is listed only if it
has a `use_for`.
