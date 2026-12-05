---
description: Assign every unblocked, unassigned issue not awaiting a decision to the gh user, and implement each one as a PR from its own worktree via sub-agents.
argument-hint: "[issue numbers to restrict to] [--milestone <title or number>] [--dry-run]"
allowed-tools: Bash(gh:*), Bash(git:*), Bash(.claude/scripts/provision-worktrees.sh:*), Agent, SendMessage
---

# Implement unblocked issues

You are the fanning agent: you provision one worktree per issue up front, then hand each sub-agent
a path that already exists. Sub-agents only ever work; they never provision.

Arguments: `$ARGUMENTS`

* Any bare numbers restrict the run to those issues (they must still pass the filter in step 2).
* `--milestone <m>` restricts the run to one milestone's issues. `<m>` is either the milestone's
  number (an exact match: the `N` in `/milestone/N`) or part of its title, matched case-insensitively
  (`0.0.4`, `0.0.4 release`, `m8`). Resolve it in step 1.
* `--dry-run` stops after step 2: print the issues that would be picked up and change nothing.

The repository is `PaulTrampert/fetchmount`.

The Bash tool's shell may be **zsh**, which does not word-split an unquoted `$var`. Never put a list
in a variable and split it (`for n in $ISSUES`, `set -- $spec`): write the items out literally
(`for n in 95 96; do ...`), or pass each as its own argument. Shell variables also do not carry
from one Bash call to the next, so the values from step 1 are ones you carry forward yourself.

## 1. Preflight

Stop and tell the user how to fix it if this fails. Do not work around a failure.

* `gh auth status` must succeed.
* Bring `main` up to date, so every worktree starts from the latest `main` rather than whatever this
  clone last fetched. Resolve the primary checkout from the shared git directory, so this works
  whichever worktree you were started in, then fetch and pin the commit the whole batch branches
  from:

  ```bash
  PRIMARY="$(dirname "$(git rev-parse --path-format=absolute --git-common-dir)")"
  git -C "$PRIMARY" fetch origin main
  BASE="$(git -C "$PRIMARY" rev-parse origin/main)"
  git -C "$PRIMARY" fetch . origin/main:main   # fast-forward local main; refuses if it has diverged
  ```

  If the fetch fails, stop. If fast-forwarding local `main` is refused because `main` has commits
  that are not on `origin/main`, stop and report them; never reset it. If it is refused only because
  `main` is checked out in a worktree, fast-forward it there with `git merge --ff-only origin/main`
  when that tree is clean, and otherwise leave it and note it for the final report — the worktrees
  branch from `$BASE` either way.

* If `--milestone` was given, resolve it to one milestone, open or closed:

  ```bash
  gh api 'repos/PaulTrampert/fetchmount/milestones?state=all&per_page=100' --paginate \
    --jq '.[] | [.number, .state, .title] | @tsv'
  ```

  A number matches the milestone with that number. Anything else matches every milestone whose
  title contains it, ignoring case. Exactly one match: carry its number and title forward. No match,
  or several: stop and show the user the milestones, rather than guessing. A closed milestone is
  fine to name, but say it's closed, since its open issues were probably left behind on purpose.

## 2. Find the issues

An issue qualifies when it is **open**, has **no assignees**, and has **no open blocking issue**
(GitHub issue dependencies — a blocker that is closed no longer blocks; `AGENTS.md` asks for every
dependency between issues to be recorded this way). Also skip any issue that already has an open
pull request that will close it, since someone is already on it, and any issue labelled
**`needs decision`**, which is not yet defined well enough to implement. Naming such an issue in the
arguments does not bring it back; it needs the decision, and the label removed, first.

```bash
gh api graphql --paginate -f query='
query($endCursor: String) {
  repository(owner: "PaulTrampert", name: "fetchmount") {
    issues(states: OPEN, first: 100, after: $endCursor) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number
        title
        labels(first: 20) { nodes { name } }
        milestone { number title }
        assignees(first: 1) { totalCount }
        blockedBy(first: 50) { nodes { number state } }
        closedByPullRequestsReferences(first: 10, includeClosedPrs: false) { nodes { number state } }
      }
    }
  }
}' --jq '.data.repository.issues.nodes[]
  | select(.assignees.totalCount == 0)
  | select([.labels.nodes[].name] | index("needs decision") | not)
  | select([.blockedBy.nodes[] | select(.state == "OPEN")] | length == 0)
  | select([.closedByPullRequestsReferences.nodes[] | select(.state == "OPEN")] | length == 0)
  | {number, title, milestone: .milestone.title, milestoneNumber: .milestone.number, labels: [.labels.nodes[].name]}'
```

With `--milestone`, keep only the issues whose `milestoneNumber` is the one resolved in step 1. You
can add `| select(.milestone.number == <number>)` to the filter, before the last line.

Print the list (number, title and milestone). If it is empty, say so and stop. If `--dry-run` was
given, stop here.

## 3. Claim them

Assign each issue to the user driving this session — the account `gh` is logged in as:
`gh issue edit <n> --repo PaulTrampert/fetchmount --add-assignee @me`.

Claim every issue before starting any implementation, so the whole batch shows as taken at once.

## 4. Provision the worktrees

Worktrees live inside the primary checkout, under `.claude/worktrees/`, which git ignores. Never
create one beside the checkout.

For each issue, pick a branch name from its label: `fix/<n>-<slug>` for `bug`, `docs/<n>-<slug>` for
`documentation`, otherwise `feat/<n>-<slug>`, where `<slug>` is the title lower-cased, reduced to
`[a-z0-9-]`, and cut to a few words. Then provision the whole batch with one call, passing `$BASE`
from step 1 and one `<n>=<branch>` argument per issue:

```bash
.claude/scripts/provision-worktrees.sh <base commit> 95=feat/95-hero-icon 89=fix/89-tarpit-race
```

Don't write the loop yourself; the script exists because a hand-written one breaks under zsh. It
creates `.claude/worktrees/issue-<n>` in the primary checkout on a new branch from the base commit,
and prints `created <n> <path> <branch>` for each. If the branch or the directory already exists, it
prints `skipped <n> <reason>` and does not reuse or overwrite it; report that issue, and never switch
the branch of an existing worktree. A `failed` line means the issue gets no sub-agent; report it too.

Each worktree gets its own VMs and e2e network (`test/vm_instance.rb`), so the sub-agents can run
the VM suites side by side without a lock. The desktop VMs are large (6 GiB each), which is why the
prompt below asks each sub-agent to bring up only the one it needs.

## 5. Implement, one sub-agent per issue

Launch every sub-agent **in a single message** so they run concurrently. Use the `general-purpose`
agent type, do **not** pass `isolation` (the worktree already exists), and give each one this
prompt, filled in:

> You are implementing GitHub issue #<n> ("<title>") in `PaulTrampert/fetchmount`.
>
> Work only in the worktree at `<absolute worktree path>`, which is already checked out on branch
> `<branch>` from `main` at `<base commit>`. Use absolute paths or `git -C` for everything. Do not
> create another worktree and do not switch branches — if `git branch --show-current` there is not
> `<branch>`, stop and report that.
>
> 1. Read `AGENTS.md` in the worktree and follow it: its commands, test rules, credential rules and
>    conventions all apply to you.
> 2. Read the issue in full: `gh issue view <n> --repo PaulTrampert/fetchmount --comments`, and the
>    issues it links to. `PLAN.md` is the architecture and requirements reference; read the parts
>    the issue touches. If the issue cannot be delivered as written, or needs a decision the issue
>    does not make, stop and report why instead of guessing.
> 3. Implement the issue, with tests. Keep the change scoped to this issue; follow-up work gets its
>    own issue, labelled per `AGENTS.md`, with its dependencies recorded as GitHub blockers.
> 4. Run the checks for what you touched: `make vet` and `make test` always; `make test-tray` and
>    `make test-fm` for the tray and the file-manager extensions. FUSE mount tests run only in the
>    e2e VM, never on the host. Run `make e2e` when the change can affect syncing, and the desktop
>    scenario (`test/desktop`) when it changes anything the desktop shows. Bring up only the desktop
>    VM you need (`plasma` or `fedora-gnome`), not both at once, since other agents run VMs on this
>    machine too. Run the long suites in the background and check on them for hangs, as
>    `AGENTS.md` describes.
> 5. A change to anything visible gets screenshots, and an interactive one a recording, on the
>    `pr-media` branch and linked from the PR body, as `AGENTS.md` describes.
> 6. Commit in meaningful steps. End each commit message with
>    `Co-Authored-By: Claude <noreply@anthropic.com>`.
> 7. Push with `git -C <path> push -u origin <branch>` and open a PR against `main` with
>    `gh pr create`. The title starts with the change level `AGENTS.md` and the PR title check
>    require (`(PATCH)` during the alpha); the body starts with `Fixes #<n>`, records the decisions
>    and known limits, and ends with `🤖 Generated with [Claude Code](https://claude.com/claude-code)`.
>    Never merge it.
> 8. Before you finish, run `vagrant destroy -f` in `test/e2e` and `test/desktop` in your worktree,
>    so no VMs are left running.
>
> Finish with a short report: the PR URL (or why there is none), what you tested and how, and
> anything the reviewer should look at first.

Replace `Claude` in the co-author line with the attribution your own system prompt specifies, if it
gives one.

While the sub-agents run, you are still their coordinator. If the user adds a rule partway through
that affects how they work, pass it to every sub-agent that is still running with `SendMessage`.
Don't wait to report it at the end; a sub-agent that has already finished needs nothing.

## 6. Report

When every sub-agent has finished, give the user one table: issue, branch, PR link (or the reason
there is none), and anything a reviewer should know. Leave the worktrees in place — they hold the
branches under review — and give the command to remove one once its PR merges:
`git worktree remove <path>`.

Do not unassign an issue when its sub-agent fails; report the failure and leave the decision to the
user.
