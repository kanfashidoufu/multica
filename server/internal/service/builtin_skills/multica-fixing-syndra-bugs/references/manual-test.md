# Test PRs for a manually delegated Bug

The owner's branch choice lets you deliver the fix to the version branch; it is
not permission to promote everything on that branch to test. Follow the normal
version delivery procedure first. Never bypass failed checks or a protected branch.

1. From an isolated SSH checkout fetch the exact confirmed version tip. Check all
   changes that would enter test, including other Bugs on that version. If the
   tip is already contained in remote test, report that fact with evidence; don't
   create an empty PR. Otherwise validate that exact tip and recover an open PR
   for the same repository, version head and test base, or create it.
   For Gitee, detach the integration checkout at the validated version tip and run
   `python3 <skill-dir>/scripts/gitee-pr.py ensure-test <issue-key> <checkout> test <confirmed-version> <tip-sha> "<issue-key>: test" <body-file>`.
   On GitHub use the same-repo PR with that head and base; confirm the current head
   and required CI/reviews on the provider. Keep the canonical PR URL and SHA in the issue.
2. Set the original issue to `in_review --no-start`. Call
   `multica issue syndra-branch <issue> --repo <origin> --test-pr <url> --test-head <tip-sha>`.
   Require `manual_repair=true`, the expected branch and the exact test review.
   A new proposal notifies the owner in their Feishu topic; don't send a duplicate
   request. If pending, end this run. Silence, a branch selection, an old comment,
   or an agent summary is never consent. A refusal leaves the PR open.
3. On the resumed issue run, recover the PR from the original issue. Recheck
   the actual remote head, changes included, required checks and reviews for that
   PR and the repository's normal merge policy. For a different head, branch decision
   or PR, revalidate and register it again; its old approval does not transfer.
   For GitHub use `bash <skill-dir>/scripts/manual-test.sh <issue> <checkout> <version> <pr-url> <tip-sha> github-merge`
   (or `github-squash` / `github-rebase` if required). For Gitee **only if the
   repository explicitly allows ordinary Git promotion**, prepare and test an
   isolated clean integration of the current test tip and that exact SHA, and use
   the same helper with `gitee-allowed-push`. Never use it to bypass a PR-only rule,
   required review, or CI. When Gitee requires a protected provider merge and no
   authorized method pins the approved SHA, leave the PR in review for a maintainer.
   Do not issue an unpinned merge, enable unattended auto-merge, or force push.
4. Fetch test and verify the accepted commit is present. For squash/rebase, verify
   the provider's merged head and resulting merge commit on test instead. Do not
   report a created PR, an approval, or a queued merge as delivered. Keep final
   acceptance with the owner. Repeat separately for each affected repo.
