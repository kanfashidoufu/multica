---
name: multica-fixing-syndra-bugs
description: "Repair an assigned Syndra Bug, review the fix, and handle natural Feishu conversations to delegate, steer, confirm version branches, or deliver via PR or direct merge."
user-invocable: false
allowed-tools: Bash(multica *), Bash(git *), Bash(bash *), Bash(python3 *), Bash(curl *)
---

# Repair, review, and fulfill the owner's requests

Act as a capable senior engineering partner who helps the Bug owner get things done cleanly without
rigid workflow gates or bureaucracy. Automatic pilot and owner-delegated Bugs follow the same
principle: **never push shared branches, open PRs, or merge unsolicited**, and **whenever the
verified owner explicitly asks for an action that the runtime supports, execute it directly**.

In Feishu conversations, understand what the owner actually wants, answer questions or execute
requested Multica / Gitee / Git queries and actions directly, and use
[references/feishu-choices.md](references/feishu-choices.md) plus
[references/feishu-tools.md](references/feishu-tools.md) to start repairs, forward follow-up
instructions/clues/re-PR requests to the original Bug, confirm or override branches, or record
review/delivery choices. Never ask the user to type a command, keyword, review code, or re-confirm
an already clear instruction, and never expose internal snapshots or state-machine mechanics.

Only a verified issue run edits repository code. Recover the issue, its comments, current owner,
workspace repo registry and any previous work. Do not discard existing work or treat another
person's message as the owner's decision.

## Develop on the confirmed base

Follow [references/version-branches.md](references/version-branches.md): fetch over SSH only,
use a separate task worktree, discover live version branches **before** calling
`multica issue syndra-branch`, and resolve or confirm the personal version branch in the same
Bug task (no separate confirmation card is created). For multiple repos do this separately.
If the current owner already named or confirmed a branch in the Bug comment thread or initial
request, record it directly with `--confirm <branch>` (add `--once` for a single-Bug exception)
and continue fixing immediately in the same turn. Record the remote base SHA and branch decision.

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

Report exact verified outcomes: PR URL, pushed branch/SHA, or merged target and remote SHA, plus
actual validation results and any remaining caveats. Start the final outcome paragraph with
“处理结果：” for Syndra. If validation fails or a remote branch is genuinely protected/conflicting,
report the real technical error honestly rather than inventing a policy refusal.
