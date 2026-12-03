-- Replace only the exact generated suffix on active downstream repairs.
WITH wording(old_text,new_text) AS (VALUES
    ('自动化验收：使用 multica-fixing-syndra-bugs。在独立 SSH worktree 的本单分支修复和验证，先通过 qtb-tech-design 调用 qtb-local-code-review 独立评审该提交。发现问题先在原飞书话题等当前负责人决定；按本人意见改后重新评审。只有本人明确指定目标分支才允许用 Gitee API 创建 PR，不推共享分支，不自动合并（包括 test）。','自动化验收：由工作区公用的 bug修复专家使用 multica-fixing-syndra-bugs skill。先依据工作区仓库说明和 Bug 证据定位受影响的仓库，通过 SSH 拉取代码并在各仓库的独立 worktree 修复。按当前 Syndra 人工指派人、仓库和版本解析分支：本单例外优先，否则复用本人的默认分支；未确认时按分支解析器提示由本人确认；支持原 Bug 回复时，不要求本人另行结单或手动恢复。自愈修复可直接使用 Git 提交，无需 QTB 本地提交门禁回执；仍需执行验证并遵守仓库保护规则。代码已改完且只等当前负责人确认时，将 Bug 任务设为审核中（in_review），说明待确认事项和实际合并进度。验证通过后必须取得本地验证及 CI 结果，将修复合入已确认的版本分支并推送远端，再将该版本分支合入 test 并推送远端；冲突解决后通知当前人工指派人。验证失败时提交当前修复快照到版本分支并 block 任务，通知当前人工指派人介入。仅创建 PR、进入合并队列或发布测试环境均不算完成。'),
    ('本人委托修复：使用 multica-fixing-syndra-bugs。在独立 SSH worktree 的本单分支修复和验证，先通过 qtb-tech-design 调用 qtb-local-code-review 独立评审该提交。发现问题先在原飞书话题等当前负责人决定；按本人意见改后重新评审。只有本人明确指定目标分支才允许用 Gitee API 创建 PR，不推共享分支，不自动合并（包括 test）。','本人委托修复：使用 multica-fixing-syndra-bugs 在本单确认分支、修复并交付到版本分支。向 test 创建 PR 后在原话题询问当前负责人；只有服务端确认本人同意该 PR 和提交后才可合入 test。')
)
UPDATE issue i SET description=left(i.description,length(i.description)-length(v.old_text))||v.new_text
FROM workspace w, wording v
WHERE i.workspace_id=w.id AND w.slug='qtb-fe' AND i.origin_type='external_issue'
  AND i.metadata->>'external_source'='syndra' AND i.status NOT IN ('done','cancelled')
  AND right(i.description,length(v.old_text))=v.old_text;

WITH rule(text) AS (VALUES ('飞书接单：结合当前负责人的原话和上下文判断是否委托处理，可通过 multica-fixing-syndra-bugs 的 references/feishu-choices.md 在原 Bug 开工，不要求固定口令。Syndra Bug 交付规则（自动修复、本人委托均适用）：先用 qtb-tech-design 的 qtb-local-code-review 对本单提交做评审；有意见等当前负责人决定。只有本人指定目标分支后才经 Gitee 创建 PR，不能自动推版本分支或合并到 test。'))
UPDATE agent a SET instructions=left(a.instructions,length(a.instructions)-length(rule.text)-2), updated_at=now()
FROM workspace w, rule
WHERE a.workspace_id=w.id AND w.slug='qtb-fe' AND a.name='bug修复专家' AND a.kind='user' AND a.archived_at IS NULL
  AND a.permission_mode='public_to' AND EXISTS (SELECT 1 FROM agent_invocation_target t WHERE t.agent_id=a.id AND t.target_type='workspace' AND t.target_id=w.id)
  AND right(a.instructions,length(rule.text)+2)=E'\n\n'||rule.text;
