# Personal version branch decisions

A personal default belongs to one **workspace + Syndra source environment + repository + version ID + current human assignee UUID**. The server stores it directly per person and version without creating a separate confirmation task card. Confirming once automatically resumes any other waiting Bugs for the same person/repo/version and applies to all subsequent Bugs of that version without asking again. Do not use the issue creator, agent ID, suffix preference, or another developer's confirmation as a substitute.

On an automatic Bug arrival in initial read-only triage, do **not** block on `syndra-branch` confirmation before giving the owner a root-cause analysis — inspect the relevant branch read-only first, report whether it is a Bug and why, and only run `syndra-branch` confirmation once the owner confirms they want you to modify code.

In the verified SSH worktree, **always list live remote candidates first**, then call `syndra-branch` with those candidates:

```bash
bash <this-skill-dir>/scripts/find-version-branches.sh "<bug_version_name>" "<checkout-path>"
multica issue syndra-branch <bug-issue-id> --repo "<credential-free-origin-url>" \
  --candidate "<remote-candidate-1>" --candidate "<remote-candidate-2>"
```

Pass one `--candidate` flag per actual match, or none when there are none. Network failure is not an empty list. A single fuzzy match is still a proposal until the current owner confirms. Do not change workspace/project repo settings.

- **issue_override / personal_default**: fetch the exact `refs/heads/<branch>` from the verified origin and record its commit. In the Bug thread record the response's marker verbatim on its own line, repo, version, member, branch and decision ID. Use the existing per-Bug worktree. Subsequent Bugs with the same personal default proceed immediately without asking.
- **Confirming directly in the same Bug task**: when `state` is `waiting` and the current verified owner has already replied naturally in this Bug's comment thread (for example `` `v3.1560` ``, "用第二个", "确定使用该分支进行修复", or "从 master 拉分支修") — or named an exact branch in their delegation request — verify the chosen ref exists on the remote and record it immediately in this same run:

```bash
multica issue syndra-branch <bug-issue-id> --repo "<credential-free-origin-url>" \
  --candidate "<remote-candidate-1>" --confirm "<chosen-branch>"
```

  Add `--once` only when the owner clearly wants a one-off branch for this Bug without changing their personal default for the version. Once confirmed, the command returns `personal_default` (or `issue_override`) and **you continue fixing, testing, and reviewing right away in this same turn** — do not stop or ask the owner to repeat a command.
- **waiting (no owner reply yet)**: verify `wait_id` (also returned as `wakeup_id`). Post the marker on its own line in the original Bug, list the actual candidates, and mention the current human. Tell them they can reply directly here or in the Feishu topic with their choice in natural language; never ask them to type magic prefixes like `默认` or `仅本单`, and never point them to another ticket. Use `blocked --no-start` before implementation; for a finished patch awaiting only the owner, use `in_review --no-start` and link the diff.
- **Stale target**: only a successful lookup proving the ref absent permits `--missing-decision <decision_comment_id>`. On `reopened=true`, ask the owner in natural language which branch to use instead. Authentication/network errors are blockers, not evidence that a branch was deleted.
- **Changed assignee/repository/version**: on a wake, before editing, and immediately before either integration, read the current source and run the resolver again. Compare the full scope and decision to the recorded one. Never reuse another member's choice, even for this same Bug. If a reassigned owner personally replies in this Bug thread to continue, the server automatically records their delegation; confirm their own version branch before editing. If work/PR already exists, preserve it and report both targets for human handoff.

Keep the source human as the branch decision and review contact. Remote branches with `_wn` or `_merge` are legitimate; do not rank by suffix or recent activity. Once the branch is established and fetched, clear stale waiting metadata. Use `in_progress --no-start` when resuming development or integration; keep `in_review` if only acceptance remains. Each Bug still starts from the fresh version tip, not the prior Bug's commit or task branch.

## Checkout and continuation

For a fresh checkout, run the bundled helper from the isolated task directory:

```bash
bash <this-skill-dir>/scripts/ssh-worktree.sh "<exact-workspace-registry-url>" "<bug-key>-<repo>"
```

Use the reported worktree, not its backing clone. This helper checks the registry, converts a standard HTTPS URL to SSH, preserves explicit SSH ports and never overwrites an existing directory. Do not use generic `multica repo checkout` for these fixes: the daemon can substitute the registered HTTPS URL. If a custom SSH endpoint, host key or credential is missing, ask for it; do not disable host verification or configure a global URL rewrite.

On the first run, after confirmation, fetch the exact remote branch over SSH, then create a new Bug-specific working branch at the fetched commit. Never work on the version branch directly. On resume, inspect status, HEAD, existing PRs and effective fetch/push URLs before any write; preserve commits and dirty files. Do not reset an existing worktree. If an older checkout has an HTTPS origin, preserve its work and use the equivalent verified SSH URL explicitly for Git transfers; do not rewrite a shared origin. Use the SSH-only worktree for integration and the bundled verifiers. Missing SSH access is a blocker.
