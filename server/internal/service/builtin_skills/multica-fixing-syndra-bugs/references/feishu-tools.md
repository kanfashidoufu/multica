# Tools for a verified Feishu turn

Run `bash <skill-dir>/scripts/feishu-branch.sh` with the arguments below. They
are internal tool arguments, not instructions for the human to type.

| Read | Write after interpreting the owner's turn |
|---|---|
| `repair-context`: own text, topic, or visible Bug candidates for a flat DM | `repair SNAPSHOT [ISSUE]` starts the original Bug run (also handles reassigned-owner takeover). `followup SNAPSHOT [ISSUE]` forwards new instructions, clues, scope changes, or retry requests onto an active/blocked/in-review Bug and resumes it immediately. |
| `options [ISSUE]`: pending waits, confirmed personal defaults for this version, own text, and preceding bot offer | `choose ISSUE REPO EXACT_REF OPTION_SNAPSHOT` records a personal version default (reused across all Bugs of this person & version); `replace ...` updates an existing personal default; `override ...` records a one-off branch for this Bug only without changing the personal default. |
| `reviews [ISSUE]`: current delivered reviews, summaries, SHAs, own text, and preceding bot offer | `decide ISSUE REVIEW_SNAPSHOT ACTION [TARGET] [accept-risk]`. Actions: `revise`, `hold`, `accept` (risk only), `request_pr`, `direct_merge`. Only delivery takes TARGET and optional explicit risk acceptance. Use `@version` for the selected review's confirmed version branch. |

In a flat DM use the Bug identified from the conversation and the visible candidates;
never assume a truncated list is exhaustive. A review without a snapshot is
read-only for this turn (for example, the reply quoted an older review). Show
the current proposal and ask only what needs clarification. Empty results, a refused write or
an expired snapshot are not success. Do not substitute personal credentials or
try to post an agent comment on the owner's behalf.
