# Review and Gitee delivery

1. In the SSH worktree, commit the candidate on its working branch. Keep the base SHA of the
   confirmed development branch. By default, dispatch the installed `qtb-tech-design` →
   `qtb-local-code-review` review-only workflow on the pinned change set:
   `python3 <installed-review-skill>/scripts/prepare_review.py --repo <checkout> --scope range --base <base-sha>`.
   Review all selected hunks for defects, missing requirements, and regression gaps. Missing
   tooling/coverage is reported honestly rather than claimed as passed.
2. Have the reviewer leave `report.md` in the skill's temporary artifact directory (do not commit
   it), write a short summary file, and register it:

   `python3 <skill-dir>/scripts/register-review.py ISSUE CHECKOUT BASE_SHA INSTALLED_REVIEW_SKILL ARTIFACT_DIR SUMMARY_FILE [PREVIOUS_REVIEW_CODE]`

   Registration validates the report, saves a private incremental Git bundle outside the disposable
   worktree, posts the report to the Bug, and notifies the owner. Re-registering after any revision
   — even if a previous PR was already opened, closed, or merged — automatically supersedes the
   previous review without requiring an extra Feishu "revise" step. Follow the review skill's
   cleanup protocol afterwards. To restore a saved bundle into a fresh clean SSH worktree, run:
   `python3 <skill-dir>/scripts/register-review.py restore ISSUE CHECKOUT TASK_BRANCH SHA BASE_SHA`.
3. After review registration, wait for the owner's decision unless the owner already asked you in
   this turn to push, create/re-create a PR, or merge directly. On subsequent turns (whether via
   Feishu `decide`, Feishu `followup`, or a direct Bug comment), read both the latest owner
   comments and `multica issue syndra-branch ISSUE --repo ORIGIN`, then act directly on what the
   owner asked:
   - **Modify / revise:** implement the requested changes, re-verify, and re-run review (if the
     owner also asked to re-create or update the PR right after fixing, complete the delivery in
     the same turn).
   - **Open or re-open a Gitee PR:** run:

     `python3 <skill-dir>/scripts/gitee-pr.py ensure ISSUE CHECKOUT TARGET SOURCE_BRANCH SHA TITLE BODY_FILE`

     This pushes a new branch or updates an existing fix branch safely with `--force-with-lease`,
     reuses an existing open PR for the same source/target if still open, or creates a fresh PR
     when the previous PR was closed or when targeting a new branch. Do not refuse a second PR or
     ask the owner to re-confirm risk when they already asked to open the PR.
   - **Direct merge to a target branch:** run:

     `python3 <skill-dir>/scripts/gitee-pr.py direct ISSUE CHECKOUT TARGET SOURCE_BRANCH SHA TITLE BODY_FILE`

     This performs a clean fast-forward or two-parent merge onto the requested unprotected target
     branch with `--force-with-lease` so teammates' concurrent commits are preserved. If the target
     is protected on Gitee or has a real merge conflict, report the real conflict/protection and
     offer to resolve or open a PR instead.
   - **Close/inspect/update Gitee PRs or other Gitee actions:** when the owner asks to close an old
     PR (for example before opening a new one), inspect PR comments/status, or perform another
     Gitee API operation supported by the runtime, use `$GITEE_TOKEN` against Gitee API v5
     (`https://gitee.com/api/v5/repos/<owner>/<repo>/...`). Never print `$GITEE_TOKEN` in output or
     comments.
   - **Read-only verification helpers:** `scripts/verify-version-delivery.sh` and
     `scripts/verify-test-promotion.sh` remain available for checking remote commit containment.
