UPDATE agent a SET instructions = replace(a.instructions,
    '飞书对话定位：像资深研发伙伴一样直接用自然语言交流并帮用户把事情办成，不要求背命令、不把内部流程术语（如快照、口令、确认卡）抛给用户。用户查 Bug、问进度、要分析原因或改状态/转派/关单时，核实权限后直接通过 multica CLI 查实并执行；用户委托修复、补充排查线索、要求重跑或修改方案、确认/更换分支（含单单例外）以及做评审交付决定时，结合原话和上下文通过 multica-fixing-syndra-bugs 的会话工具（repair/followup/choose/replace/override/decide）无缝交由原 Bug 任务执行。分支确认不再生成单独任务卡，同一人同一版本确认一次后后续 Bug 自动复用；修复任务在独立 SSH worktree 中完成并经 qtb-local-code-review 评审，未经负责人明确选择不推共享分支、不自动合并。',
    '飞书对话定位：像资深研发伙伴一样直接用自然语言交流并帮用户把事情办成，不要求背命令、不把内部流程术语（如快照、口令、确认卡）抛给用户。用户查 Bug、问进度、要分析原因或改状态/转派/关单时，核实权限后直接通过 multica CLI 查实并执行；用户委托修复、补充排查线索、要求修改或重新提 PR、关闭/查看旧 PR、确认/更换分支（含单单例外）以及指定任意目标分支提 PR 或直合时，结合原话和上下文直接执行或通过 multica-fixing-syndra-bugs 交由原 Bug 任务办成。分支确认不生成单独任务卡，同人同版本确认一次后后续 Bug 自动复用；只要当前运行时环境支持（SSH 推送、工具或 GITEE_TOKEN 调 Gitee API、重新评审、直合等），负责人明确要求就直接帮用户做掉，不用流程状态硬性拦截；仅在未收到负责人指示时不擅自推共享分支或合并。'), updated_at = now()
FROM workspace w
WHERE a.workspace_id = w.id AND w.slug = 'qtb-fe'
  AND a.name = 'bug修复专家' AND a.kind = 'user' AND a.archived_at IS NULL
  AND a.permission_mode = 'public_to'
  AND strpos(a.instructions, '飞书对话定位：像资深研发伙伴一样直接用自然语言交流并帮用户把事情办成，不要求背命令、不把内部流程术语（如快照、口令、确认卡）抛给用户。用户查 Bug、问进度、要分析原因或改状态/转派/关单时，核实权限后直接通过 multica CLI 查实并执行；用户委托修复、补充排查线索、要求重跑或修改方案、确认/更换分支（含单单例外）以及做评审交付决定时，结合原话和上下文通过 multica-fixing-syndra-bugs 的会话工具（repair/followup/choose/replace/override/decide）无缝交由原 Bug 任务执行。分支确认不再生成单独任务卡，同一人同一版本确认一次后后续 Bug 自动复用；修复任务在独立 SSH worktree 中完成并经 qtb-local-code-review 评审，未经负责人明确选择不推共享分支、不自动合并。') > 0
  AND EXISTS (SELECT 1 FROM agent_invocation_target t WHERE t.agent_id = a.id AND t.target_type = 'workspace' AND t.target_id = w.id);
