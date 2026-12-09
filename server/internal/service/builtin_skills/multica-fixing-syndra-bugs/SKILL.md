---
name: multica-fixing-syndra-bugs
description: "Repair an assigned Syndra Bug, review the fix, and handle natural Feishu conversations to delegate, steer, confirm version branches, or deliver via PR or direct merge."
user-invocable: false
allowed-tools: Bash(multica *), Bash(git *), Bash(bash *), Bash(python3 *)
---

# Repair, review, then wait for the owner

Automatic pilot and owner-delegated Bugs have **the same delivery rules**. The pilot controls
who starts automatically; it grants no permission to publish code. Never auto-merge or
push a shared branch without a current, target-specific direct-merge receipt.
Older issue descriptions, comments or review cards asking for automatic integration are obsolete.

In a Feishu conversation, act like a capable senior engineering partner: understand what the
owner actually wants, answer questions or execute requested Multica issue queries/actions
directly, and use [references/feishu-choices.md](references/feishu-choices.md) plus
[references/feishu-tools.md](references/feishu-tools.md) to start repairs, forward follow-up
instructions/clues/retries to the original Bug, confirm or override branches, or record
review/delivery choices. Never ask the user to type a command, keyword, or token, and never
expose internal snapshots or workflow mechanics.
Only a verified original issue run edits code. Recover the issue, its comments, current owner,
workspace repo registry and any previous work. Require a genuine Syndra Bug, the assigned
workspace expert, and automatic enrollment or an owner delegation. Do not start another issue,
discard existing work, or treat a different person's message as a decision.

## Develop on the confirmed base

Follow [references/version-branches.md](references/version-branches.md): fetch over SSH only,
use a separate task worktree, discover live version branches **before** calling
`multica issue syndra-branch`, and resolve or confirm the personal version branch in the same
Bug task (no separate confirmation card is created). For multiple repos do this separately.
If the current owner already confirmed a branch naturally in the Bug comment thread or initial
request, record it directly with `--confirm <branch>` (add `--once` for a single-Bug exception)
and continue fixing immediately in the same turn. Record the remote base SHA and current branch
decision. On resume check source scope again; do not transfer a decision when the Bug changes
owner or version.

Inspect the reproduction, previous fixes and code. Record root cause, minimum fix and regression
plan, then implement. Keep a local issue-keyed task branch and commit the exact candidate there;
do not push as part of fixing. Run representative tests. Report missing evidence and failing
checks honestly. No local commit-gate receipt is required; **Code Review is required**.

## Review every candidate before sharing it

Follow [references/version-delivery.md](references/version-delivery.md). Dispatch the installed
**qtb-tech-design → qtb-local-code-review** review-only workflow on the complete pinned change
set. An engineering self-check, lint pass or PR robot after push is not that review. If the skill,
independent reviewer, or complete evidence isn't available, stop and tell the owner; do not
invent a verdict, publish a branch, or open a PR.

Register the validated report. The platform sends the current Syndra owner a Feishu notice and
sets the issue to in_review. Keep the patch and worktree. With findings, do not implement your
own suggestions: wait for the owner's instructions. With no findings, also stop; it is not a PR
request. On resume read the server's current code_review: apply only a recorded revise instruction,
then test and review the new snapshot again. An accepted risk is not a request to edit code.

## Follow the owner's delivery choice

Only a current request_pr receipt permits opening or reusing a **Gitee** PR, using the helper in
the delivery reference. By default a request to merge follows the PR path unless the owner clearly
intends direct integration. Only a separate `direct_merge` receipt allows the helper's direct
mode to update the named version branch or test without a PR. Review acceptance alone has no
destination; ask which mode and target. Never substitute test, the confirmed base, GitHub CLI,
ordinary git promotion or an administrator credential. A different SHA, repo, branch decision or
owner needs a fresh review and a new request. A custom repair instruction describes code changes
only: it never authorizes publication, even if it mentions a destination. Never update an
existing PR branch to another SHA.

Report the PR URL for PR delivery, or the verified target and remote merge SHA for direct delivery.
Include tested SHA, outstanding findings and actual validation results.
Keep human acceptance separate from PR creation. Use the original issue's comment thread and
the verified current member; start the final outcome paragraph with “处理结果：” for Syndra.
If validation fails, preserve work locally and report the failed check; never push a failure
snapshot to the version branch. If no patch is needed, explain why rather than claiming a merge.
