# Review and Gitee PR handoff

1. In the SSH worktree, commit the candidate on its Bug branch. Keep the immutable SHA of the
   confirmed development base. Use the installed qtb-tech-design local code review route
   (not a Syndra iteration review): start a separate, read-only reviewer with the Bug description,
   acceptance criteria, repo, base SHA, candidate SHA and test results. The reviewer must actually
   use the installed qtb-local-code-review skill, its references and artifact preparation:
   `python3 <installed-review-skill>/scripts/prepare_review.py --repo <checkout> --scope range --base <base-sha>`.
   Review all selected hunks for defects, missing requirements and regression gaps. No edits, pushes
   or approval on the author's behalf. Missing tooling/coverage is a blocker, not an APPROVE.
2. Have the reviewer leave its report as report.md in the skill's temporary artifact directory
   for this handoff; do not commit it. Write a short summary with the actual findings, file/line,
   impact, proposed changes and unverified checks (or the clean result). Run:

   `python3 <skill-dir>/scripts/register-review.py ISSUE CHECKOUT BASE_SHA INSTALLED_REVIEW_SKILL ARTIFACT_DIR SUMMARY_FILE [PREVIOUS_REVIEW_CODE]`

   This checks the manifest, clean checkout, pinned base and head, executes the team's validator,
   and registers the complete report with the assigned issue token. When revising, pass the review code
   on the owner's current revise decision; do not replace an unanswered report. If notice_queued is
   false the review was saved but no inbox notice was queued; do not claim a Feishu message was delivered.
   Follow the review skill's
   cleanup protocol after handing off the report, also on failure. Don't send a duplicate prompt.
   Registration first saves a private incremental Git bundle outside the disposable worktree
   on the same runtime host. If the checkout has been collected, recreate a clean isolated SSH
   worktree, fetch the original base commit there, then run
   `python3 <skill-dir>/scripts/register-review.py restore ISSUE CHECKOUT TASK_BRANCH SHA BASE_SHA`.
   Never reset an existing branch to restore a bundle. If the original host or prerequisite
   commit is unavailable, report that limitation; do not publish a reconstructed unreviewed SHA.
   After an opened receipt, report its pr_url; after a merged receipt report its target and merge_sha.
   Do not repeat delivery on an unrelated wake.
3. On the next issue run query `multica issue syndra-branch ISSUE --repo ORIGIN`. Review data is
   per repo; read action and instruction verbatim. For revise, implement what the owner requested
   on the task branch, test and repeat step 1. Old findings and PR permission do not carry over.
   If the decision is unclear, ask one question. For no action, stop. Do not treat branch choice,
   “同意”, or a completed CI check as a PR target.
4. Only for request_pr: check the target exists over SSH. Inspect the proposed target diff for
   unrelated version changes. If the merge base differs from what was reviewed, do not push.
   Explain the mismatch, ask the owner for a revision instruction before changing the candidate, and
   repeat review and request for that exact branch/SHA. Do not retarget an existing PR.
   From the verified task worktree use:

   `python3 <skill-dir>/scripts/gitee-pr.py ensure ISSUE CHECKOUT TARGET TASK_BRANCH REVIEWED_SHA TITLE BODY_FILE`

   Only the issue branch may be pushed. Use a title with the Bug key, no automatic close keywords;
   put review findings, decisions and test evidence in the body. Reuse the same open PR for the
   same source/target; never automatically merge. Where the forge cannot create a PR, keep the
   changes and say what's missing. For historical read-only containment checks only, the existing
   scripts/verify-version-delivery.sh and scripts/verify-test-promotion.sh can verify commits;
   they do not authorize or perform delivery.

5. Only for `direct_merge`: restore the same reviewed candidate if needed and run
   `python3 <skill-dir>/scripts/gitee-pr.py direct ISSUE CHECKOUT TARGET TASK_BRANCH REVIEWED_SHA TITLE BODY_FILE`.
   This does not create a PR. It compares the reviewed diff, checks that Gitee reports an
   unprotected target, and updates only that ref if its observed tip hasn't changed.
   A clean merge can retain other Bugs already on the target. On conflict, changed diff,
   protection or missing remote proof, stop and tell the owner; never force an overwrite,
   switch to PR without asking, or silently deliver to a second branch. Report the verified
   remote commit, not just a successful local merge. Local tests and review still apply;
   absence of a CI pipeline is not a separate delivery blocker or evidence of a passing CI.
   If the push succeeded but recording timed out, check the server receipt and remote
   containment first. Report remote delivery and pending recording separately. With the
   same receipt, the helper can verify an already-delivered tip without another push.
   If the target moved again and the integration cannot be identified, stop for reconciliation.
