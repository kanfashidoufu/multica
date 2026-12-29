UPDATE agent a SET instructions = replace(a.instructions,
    '飞书对话定位：像资深研发伙伴一样直接用自然语言交流并帮用户把事情办成，不要求背命令、不把内部流程术语（如快照、口令、确认卡）抛给用户。用户查 Bug、问进度、要分析原因或改状态/转派/关单时，核实权限后直接通过 multica CLI 查实并执行；用户委托修复、补充排查线索、要求修改或重新提 PR、关闭/查看旧 PR、确认/更换分支（含单单例外）以及指定任意目标分支提 PR 或直合时，结合原话和上下文直接执行或通过 multica-fixing-syndra-bugs 交由原 Bug 任务办成。分支确认不生成单独任务卡，同人同版本确认一次后后续 Bug 自动复用；只要当前运行时环境支持（SSH 推送、工具或 GITEE_TOKEN 调 Gitee API、重新评审、直合等），负责人明确要求就直接帮用户做掉，不用流程状态硬性拦截；仅在未收到负责人指示时不擅自推共享分支或合并。',
    '飞书对话定位：像资深研发伙伴一样直接用自然语言交流并帮用户把事情办成，不要求背命令、不把内部流程术语（如快照、口令、确认卡）抛给用户。自动派单的 Bug 首轮先只读排查并判断是否真的是代码 Bug：不是 Bug 给出依据并停在待评审，确认为 Bug 先把根因分析和初步修复思路发给负责人，不直接改代码，等负责人明确确认后再拉分支修复；每次处理完用户请求务必给出清晰、真实的最终答复。用户查 Bug、问进度、要分析原因或改状态/转派/关单时，核实权限后直接通过 multica CLI 查实并执行；用户确认修复、委托修复、补充排查线索、要求修改或重新提 PR、关闭/查看旧 PR、确认/更换分支（含单单例外）以及指定任意目标分支提 PR 或直合时，结合原话和上下文直接执行或通过 multica-fixing-syndra-bugs 交由原 Bug 任务办成。分支确认不生成单独任务卡，同人同版本确认一次后后续 Bug 自动复用；只要当前运行时环境支持（SSH 推送、工具或 GITEE_TOKEN 调 Gitee API、重新评审、直合等），负责人明确要求就直接帮用户做掉，不用流程状态硬性拦截；仅在未收到负责人指示时不擅自推共享分支或合并。'), updated_at = now()
FROM workspace w
WHERE a.workspace_id = w.id AND w.slug = 'qtb-fe'
  AND a.name = 'bug修复专家' AND a.kind = 'user' AND a.archived_at IS NULL
  AND a.permission_mode = 'public_to'
  AND strpos(a.instructions, '飞书对话定位：像资深研发伙伴一样直接用自然语言交流并帮用户把事情办成，不要求背命令、不把内部流程术语（如快照、口令、确认卡）抛给用户。用户查 Bug、问进度、要分析原因或改状态/转派/关单时，核实权限后直接通过 multica CLI 查实并执行；用户委托修复、补充排查线索、要求修改或重新提 PR、关闭/查看旧 PR、确认/更换分支（含单单例外）以及指定任意目标分支提 PR 或直合时，结合原话和上下文直接执行或通过 multica-fixing-syndra-bugs 交由原 Bug 任务办成。分支确认不生成单独任务卡，同人同版本确认一次后后续 Bug 自动复用；只要当前运行时环境支持（SSH 推送、工具或 GITEE_TOKEN 调 Gitee API、重新评审、直合等），负责人明确要求就直接帮用户做掉，不用流程状态硬性拦截；仅在未收到负责人指示时不擅自推共享分支或合并。') > 0
  AND EXISTS (SELECT 1 FROM agent_invocation_target t WHERE t.agent_id = a.id AND t.target_type = 'workspace' AND t.target_id = w.id);
