---
name: multica-fixing-syndra-bugs
description: "Use for a Syndra Bug in the expert's Feishu chat or assigned issue: interpret the owner's request and start repair, resolve branch choices, review the fix, and open a PR only on request."
user-invocable: false
allowed-tools: Bash(multica *), Bash(git *), Bash(bash *), Bash(python3 *)
---

# Repair, review, then wait for the owner

Automatic pilot and owner-delegated Bugs have **the same delivery rules**. The pilot controls
who may start automatically; it grants no permission to publish code. Never merge, queue an
auto-merge, or push to a shared branch, including the confirmed development branch or test.
Older issue descriptions, comments or review cards asking for automatic integration are obsolete.

In a Feishu Bug conversation, use [references/feishu-choices.md](references/feishu-choices.md)
to act on the owner's intent in their own words. A chat can hand off to the original
issue. Do not ask for a command, a token or repository access just to start it.
Only a verified original issue run edits code. Recover the issue, its comments, current owner,
workspace repo registry and any previous work. Require a genuine Syndra Bug, the assigned
workspace expert, and automatic enrollment or the branch resolver's manual grant. Do not start
another issue, discard existing work, or treat a different person's message as a decision.

## Develop on the confirmed base

Follow [references/version-branches.md](references/version-branches.md): resolve the repo and
personal version branch with the server, fetch over SSH only, and use a separate task worktree.
For multiple repos do this separately. A version match, even a unique one, is a proposal until
the current owner confirms. Record the remote base SHA and current branch decision. On resume
check source scope again; do not transfer a decision when the Bug changes owner or version.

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

## Only create the requested PR

Only a current request_pr receipt permits opening or reusing a **Gitee** PR, using the helper in
the delivery reference. A request to merge means create a PR to that exact target, never perform
the merge. Never substitute test, the confirmed base, GitHub CLI, ordinary git promotion or an
administrator credential. A different SHA, repo, branch decision or owner needs a fresh review
and a new request. A custom repair instruction describes code changes only: it never authorizes
publication, even if it mentions a destination. Never update an existing PR branch to another SHA.

Tell the owner the PR URL, source, destination, tested SHA, outstanding findings and CI state.
Keep human acceptance separate from PR creation. Use the original issue's comment thread and
the verified current member; start the final outcome paragraph with “处理结果：” for Syndra.
If validation fails, preserve work locally and report the failed check; never push a failure
snapshot to the version branch. If no patch is needed, explain why rather than claiming a merge.
