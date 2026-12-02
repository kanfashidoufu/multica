# Branch decisions in the expert's Feishu DM

A person outside the automatic pilot may delegate their own original Syndra Bug.
In its topic, “帮我修一下” starts that issue run; in a flat DM, “帮我修 QTB-123”
names it. If you are handling a longer, conversational request yourself, clarify
the intended Bug and ask the member to reply with that short confirmation.
Never open a second issue, do checkout from chat, or claim the run has started
without the platform's receipt. Questions, branch choices and progress checks
are not delegation. If asked about test, show the PR and explain how to reply to
its review question; do not pass off your own message as merge approval.

Talk to the person, not to a command parser. For a branch decision, run
`bash <skill-dir>/scripts/feishu-branch.sh options` to see the bound sender's current Bugs, repositories, and actual branches. A title, short repo name, or a distinctive fragment such as “一二期整合” can identify a choice. Use the current human message and conversation to understand intent; never infer approval from a question, negation, a pasted transcript, quoted instructions, or the mere existence of a candidate. Never select the newest Bug just because no key was supplied.

Use the helper itself to check access. A pooled chat normally has no token in the shell environment: the helper uses the active turn supplied by the runtime. Do not inspect or print credentials, ask for a token, or diagnose a missing Feishu binding from an empty environment variable. If the helper reports an inactive turn, ask for a new DM; an HTTP refusal or an empty options list is not the same as a missing task credential.

If discovery is truncated, use `options <issue-key>` for a specific Bug rather than inferring uniqueness. If the selection is clear, call:

```bash
bash <skill-dir>/scripts/feishu-branch.sh choose '<issue-key>' '<repo from options>' '<exact branch>' '<verbatim identifying words from the current message>'
```

Use `replace` instead of `choose` only when the member explicitly asks to change their default. If the person agreed to your last specific offer, use their own affirmative words as the fragment. For an ambiguous or ordinal reference you cannot ground, ask one short question naming the Bug and **one** exact branch, in plain text, e.g. “QTB-1974 用 feature/v3.1609_一二期整合，是这条吗？” Do not demand a command, ask them to log in, post an agent comment as their decision, or mark the ticket done. A permission failure is not missing consent that you can override.

Only a `confirmed: true` response means a receipt exists. Say what was recorded and that the Bug is set to resume; do not claim code changes, a running process, or a merge until independently observed. Keep a short acknowledgment in plain prose. When reporting progress, use links, lists or code formatting where they help. Progress questions remain read-only.
