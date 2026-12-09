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
  followup)
    [[ $# == 2 || $# == 3 ]] || exit 2
    endpoint="${base%/}/api/issues/syndra-feishu-repair"
    body=$(jq -cn --arg snapshot "$2" --arg issue "${3:-}" '{snapshot:$snapshot,issue:$issue,mode:"followup"}')
    args+=(--header 'Content-Type: application/json' --data-binary "$body") ;;
  options)
    [[ $# == 1 || $# == 2 ]] || exit 2
    if [[ $# == 2 ]]; then args+=(--get --data-urlencode "issue=$2"); fi ;;
  choose|replace|override)
    [[ $# == 5 ]] || exit 2
    body=$(jq -cn --arg issue "$2" --arg repo "$3" --arg branch "$4" --arg snapshot "$5" --arg op "$1" '{issue:$issue,repo:$repo,branch:$branch,snapshot:$snapshot,replace:($op=="replace"),once:($op=="override")}')
    args+=(--header 'Content-Type: application/json' --data-binary "$body") ;;
  reviews)
    [[ $# == 1 || $# == 2 ]] || exit 2
    endpoint="${base%/}/api/issues/syndra-feishu-review"
    if [[ $# == 2 ]]; then args+=(--get --data-urlencode "issue=$2"); fi ;;
  decide)
    [[ $# -ge 4 && $# -le 6 && ( $# -lt 6 || $6 == accept-risk ) ]] || exit 2
    endpoint="${base%/}/api/issues/syndra-feishu-review"
    body=$(jq -cn --arg issue "$2" --arg snapshot "$3" --arg action "$4" --arg target "${5:-}" --arg risk "${6:-}" '{issue:$issue,snapshot:$snapshot,action:$action,target:$target,accept_risk:($risk=="accept-risk")}')
    args+=(--header 'Content-Type: application/json' --data-binary "$body") ;;
  *) echo 'See references/feishu-tools.md for the conversation tools.' >&2; exit 2 ;;
esac
# The bearer stays off argv. Never follow redirects or load a personal curlrc.
printf 'Authorization: Bearer %s\n' "$branch_bearer" |
  curl --disable --globoff --silent --show-error --fail-with-body --proto '=https,http' --header @- "${args[@]}" "$endpoint"
