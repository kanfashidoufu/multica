#!/usr/bin/env bash
set -euo pipefail
set +x
# Match the daemon's per-turn credential precedence. A pooled provider is
# deliberately started without a static bearer; an inactive turn has none.
# Never import arbitrary overlay variables (in particular, not the server URL).
unset branch_bearer
if [[ -n "${MULTICA_TASK_ENV_FILE:-}" ]]; then
  unset MULTICA_TOKEN
  command -v jq >/dev/null || { echo 'Feishu branch helper requires jq on the runtime.' >&2; exit 2; }
  if [[ ! -f "$MULTICA_TASK_ENV_FILE" || ! -r "$MULTICA_TASK_ENV_FILE" ]] ||
     ! branch_bearer=$(jq -ers '
       select(length == 1) | .[0] | select(.active == true)
       | .env.MULTICA_TOKEN | strings | select(test("^mat_[A-Za-z0-9_-]+\\z"))
     ' < "$MULTICA_TASK_ENV_FILE" 2>/dev/null); then
    echo 'This Feishu chat turn has no active runtime credential. Retry from a new private chat turn; do not supply a personal token.' >&2
    exit 2
  fi
else
  branch_bearer=${MULTICA_TOKEN:-}
  unset MULTICA_TOKEN
  if [[ ! "$branch_bearer" =~ ^mat_[A-Za-z0-9_-]+$ ]]; then
    echo 'This command requires an active Multica task; do not supply a personal token.' >&2
    exit 2
  fi
fi
base=${MULTICA_SERVER_URL:?Missing task server URL}
case "$base" in http://*|https://*) ;; *) echo 'Invalid task server URL.' >&2; exit 2;; esac
endpoint="${base%/}/api/issues/syndra-feishu-branches"
args=(--max-time 25)
case "${1:-}" in
  repair-context)
    [[ $# == 1 ]] || exit 2
    endpoint="${base%/}/api/issues/syndra-feishu-repair" ;;
  repair)
    [[ $# == 2 || $# == 3 ]] || exit 2
    endpoint="${base%/}/api/issues/syndra-feishu-repair"
    body=$(jq -cn --arg snapshot "$2" --arg issue "${3:-}" '{snapshot:$snapshot,issue:$issue}')
    args+=(--header 'Content-Type: application/json' --data-binary "$body") ;;
  options)
    [[ $# == 1 || $# == 2 ]] || exit 2
    if [[ $# == 2 ]]; then args+=(--get --data-urlencode "issue=$2"); fi ;;
  choose|replace)
    [[ $# == 5 ]] || exit 2
    body=$(jq -cn --arg issue "$2" --arg repo "$3" --arg branch "$4" --arg fragment "$5" --arg op "$1" '{issue:$issue,repo:$repo,branch:$branch,fragment:$fragment,replace:($op=="replace")}')
    args+=(--header 'Content-Type: application/json' --data-binary "$body") ;;
  *) echo 'Use repair-context, repair SNAPSHOT [ISSUE], options, or choose|replace ISSUE REPO BRANCH CURRENT_USER_WORDS.' >&2; exit 2 ;;
esac
# The bearer stays off argv. Never follow redirects or load a personal curlrc.
printf 'Authorization: Bearer %s\n' "$branch_bearer" |
  curl --disable --globoff --silent --show-error --fail-with-body --proto '=https,http' --header @- "${args[@]}" "$endpoint"
