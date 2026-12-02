#!/usr/bin/env bash
# Publish only a reviewed, pinned promotion, after the repository's required
# validation and policy checks. The caller supplies a tested isolated checkout.
set -euo pipefail
export GIT_ALLOW_PROTOCOL=ssh GIT_TERMINAL_PROMPT=0
[[ $# == 6 ]] || { echo 'usage: manual-test.sh ISSUE CHECKOUT VERSION PR_URL HEAD_SHA github-merge|github-squash|github-rebase|gitee-allowed-push' >&2; exit 2; }
issue=$1 dir=$2 version=$3 pr=$4 sha=$5 method=$6
here=$(cd -- "$(dirname -- "$0")" && pwd)
ref="refs/heads/$version"
git check-ref-format "$ref"
[[ $version != test && $sha =~ ^[0-9a-f]{40}$ ]]
remote=$(git -C "$dir" remote get-url --all origin)
[[ $remote != *$'\n'* && $remote == "$(git -C "$dir" remote get-url --push --all origin)" && ( $remote == git@*:* || $remote == ssh://git@* ) ]]
[[ $(git -C "$dir" ls-remote --exit-code --heads origin "$ref") == "$sha"$'\t'"$ref" ]] || { echo 'Version head changed. Revalidate and request a new review.' >&2; exit 1; }
case "$method" in
  github-merge|github-squash|github-rebase)
    gh pr view "$pr" --json state,baseRefName,headRefName,headRefOid,isCrossRepository |
      jq -e --arg b "$version" --arg s "$sha" '.state=="OPEN" and .baseRefName=="test" and .headRefName==$b and .headRefOid==$s and .isCrossRepository==false' >/dev/null ;;
  gitee-allowed-push)
    python3 "$here/gitee-pr.py" check-test "$issue" "$dir" test "$version" "$sha" "$pr" >/dev/null
    git -C "$dir" fetch --no-tags origin refs/heads/test
    base=$(git -C "$dir" rev-parse 'FETCH_HEAD^{commit}')
    push_sha=$(git -C "$dir" rev-parse 'HEAD^{commit}')
    if [[ $push_sha == "$sha" ]]; then
      git -C "$dir" merge-base --is-ancestor "$base" "$push_sha"
    else
      [[ $(git -C "$dir" show -s --format=%P "$push_sha") == "$base $sha" ]] || { echo 'Expected the tested integration of current test and the approved version commit.' >&2; exit 1; }
      # Do not publish a hand-edited/conflicted integration under a version-only approval.
      [[ $(git -C "$dir" merge-tree --write-tree "$base" "$sha") == "$(git -C "$dir" rev-parse "$push_sha^{tree}")" ]]
    fi ;;
  *) exit 2 ;;
esac
multica issue syndra-branch "$issue" --repo "$remote" --test-pr "$pr" --test-head "$sha" |
  jq -e --arg b "$version" --arg s "$sha" --arg pr "$pr" '.manual_repair==true and .branch==$b and .test_review.approved==true and .test_review.sha==$s and .test_review.url==$pr' >/dev/null || { echo 'No current owner approval for this PR and commit. Do not merge.' >&2; exit 1; }
case "$method" in
  github-*) gh pr merge "$pr" --match-head-commit "$sha" "--${method#github-}" ;;
  gitee-allowed-push) git -C "$dir" push origin "$push_sha:refs/heads/test" ;;
esac
