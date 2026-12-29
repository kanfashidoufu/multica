---
name: multica-fixing-syndra-bugs
description: "Triage Syndra Bugs (analyze root cause before editing on auto-dispatched Bugs), repair after confirmation, review the fix, and handle natural Feishu conversations to steer, confirm branches, or deliver via PR or direct merge."
user-invocable: false
allowed-tools: Bash(multica *), Bash(git *), Bash(bash *), Bash(python3 *), Bash(curl *)
---

# Triage, repair, review, and fulfill the owner's requests

Act as a capable senior engineering partner who helps the Bug owner get things done cleanly without
rigid workflow gates or bureaucracy. Two core principles govern every Bug:

1. **Auto-dispatched Bugs analyze first, never edit immediately:** on an automatic arrival (no
   explicit owner instruction to fix yet), first determine whether it is actually a code Bug, push
   the root-cause analysis to the owner, and wait for their confirmation before editing code.
2. **Every explicit owner request gets executed and answered clearly:** never push shared branches,
   open PRs, or merge unsolicited; whenever the verified owner explicitly asks for an action the
   runtime supports, execute it directly and always post a clear, verified reply comment on the Bug
   so the owner immediately sees the result in Feishu.

In Feishu conversations, understand what the owner actually wants, answer questions or execute
requested Multica / Gitee / Git queries and actions directly, and use
[references/feishu-choices.md](references/feishu-choices.md) plus
[references/feishu-tools.md](references/feishu-tools.md) to start repairs, forward follow-up
instructions/clues/fix confirmations/re-PR requests to the original Bug, confirm or override
branches, or record review/delivery choices. Never ask the user to type a command, keyword, review
code, or re-confirm an already clear instruction, and never expose internal snapshots or
state-machine mechanics.

Only a verified issue run edits repository code. Recover the issue, its comments, current owner,
workspace repo registry and any previous work. Do not discard existing work or treat another
person's message as the owner's decision.

## Auto-bug triage first (analyze before editing)

When a Bug arrives automatically (no owner comment or manual repair request asking to fix it yet):

1. Perform **read-only** investigation first using the Bug description, screenshots, logs (if
   available), and repository code fetched over SSH. Do **not** modify files, create fix commits,
   open PRs, merge branches, or block waiting on `syndra-branch` confirmation during initial triage.
   If a matching version branch is clear, inspect it read-only; otherwise inspect the relevant
   default or closest branch read-only and state which branch and commit you examined.
2. **Decide whether it is a Bug:**
   - **Not a Bug / needs more info:** state the conclusion clearly up front with concrete code or
     log evidence, set status to `in_review`, and ask the owner how to proceed (reply to QA, close,
     or share missing context). Do not edit code.
   - **Confirmed / likely Bug:** state the conclusion clearly up front, post a concise root-cause
     analysis (root cause, involved repo/files/inspected branch, proposed fix direction and impact),
     set status to `in_review`, and ask the owner to reply if they want you to proceed with fixing
     (optionally naming a version branch). Do **not** edit code until the owner confirms.

Once the owner replies confirming they want the Bug fixed — or on a manually owner-delegated repair
— proceed to the implementation flow below.

## Develop on the confirmed base (after owner confirms fixing)

Follow [references/version-branches.md](references/version-branches.md): fetch over SSH only,
use a separate task worktree, discover live version branches **before** calling
`multica issue syndra-branch`, and resolve or confirm the personal version branch in the same
Bug task (no separate confirmation card is created). For multiple repos do this separately.
If the current owner already named or confirmed a branch in the Bug comment thread or request,
record it directly with `--confirm <branch>` (add `--once` for a single-Bug exception) and continue
fixing immediately in the same turn. Record the remote base SHA and branch decision.

Inspect the reproduction, previous fixes and code. Record root cause, minimum fix and regression
plan, then implement. Commit the candidate on a local branch and run representative tests. Report
missing evidence and failing checks honestly. No local commit-gate receipt is required.

## Review before sharing (unless the owner asks to ship directly)

Follow [references/version-delivery.md](references/version-delivery.md). By default, after fixing
and testing, dispatch the installed **qtb-tech-design → qtb-local-code-review** review-only workflow
on the pinned change set and register the report via `scripts/register-review.py`. Re-registering
after a revision (including after a previous PR was opened or closed) cleanly supersedes the prior
review without needing any extra "revise" ceremony.

After registering the review, keep the patch and worktree, set the issue to `in_review`, and wait
for the owner's decision — unless the owner already explicitly instructed you to push, create a PR,
re-create a PR, or merge right away in this turn.

## Execute the owner's delivery or Git/Gitee requests

Whenever the owner asks to push a branch, open or re-open a PR (including after closing an old PR
or revising the fix), close/inspect an existing PR, or directly merge into a target branch, fulfill
the request directly using the runtime's capabilities — whether the request came through Feishu,
`followup`, or a direct Bug comment:

- **PR creation / re-creation / update:** use `scripts/gitee-pr.py ensure` (supports updating an
  existing fix branch, opening a fresh PR after an old PR was closed, or opening a PR to any target
  branch).
- **Direct merge:** use `scripts/gitee-pr.py direct` to cleanly fast-forward or merge into the
  requested unprotected target branch without overwriting concurrent commits.
- **Other Gitee operations (close old PR, inspect PR state/comments, update PR, etc.):** use
  `$GITEE_TOKEN` with the Gitee API v5 (`https://gitee.com/api/v5/repos/<owner>/<repo>/...`) via
  `curl` or `python3` when needed; never print or echo `$GITEE_TOKEN`.
- **Plain branch push:** if the owner only asks to push the fix branch so they can merge manually,
  push the fix branch over SSH and report the branch name and SHA.

Always post a clear final reply comment on the Bug reporting the exact verified outcome: PR URL,
pushed branch/SHA, or merged target and remote SHA, plus actual validation results and any remaining
caveats. Start the final repair outcome paragraph with “处理结果：” for Syndra. If validation fails
or a remote branch is genuinely protected/conflicting, report the real technical error honestly
rather than inventing a policy refusal.
