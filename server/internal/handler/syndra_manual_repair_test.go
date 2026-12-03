package handler

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/integrations/channel"
	"github.com/multica-ai/multica/server/internal/integrations/channel/engine"
	"github.com/multica-ai/multica/server/internal/integrations/lark"
	"github.com/multica-ai/multica/server/internal/notifications"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestSyndraFeishuAutomaticAndDelegatedCodeReview(t *testing.T) {
	t.Setenv("MULTICA_EXTERNAL_BUG_AUTOMATION_ASSIGNEES", "nobody-in-this-test")
	ws := dbfx.Workspace(t, "manual", externalissue.ExpertWorkspace, testutil.Cols{"issue_prefix": "QTB", "repos": `[{"url":"git@gitee.com:example/work.git"}]`})
	f := testutil.New(testPool, ws, testUserID)
	f.Member(t, ws, testUserID, "owner")
	other := f.User(t, "other member", uuid.NewString()+"@example.test")
	f.Member(t, ws, other, "member")
	rt := f.Runtime(t, "manual runtime")
	expert := f.Agent(t, externalissue.BugExpertName, rt, testutil.Cols{"visibility": "workspace", "permission_mode": "public_to"})
	f.Insert(t, "agent_invocation_target", testutil.Cols{"agent_id": expert, "target_type": "workspace", "target_id": ws})
	for _, table := range []string{"local_syndra_manual_repair", "local_syndra_code_review", "issue", "comment", "inbox_item", "issue_wakeup", "activity_log", "channel_installation", "channel_user_binding"} {
		f.Cleanup(t, "DELETE FROM "+table+" WHERE workspace_id=$1", ws)
	}
	f.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id IN (SELECT id FROM issue WHERE workspace_id=$1)", ws)
	meta, _ := json.Marshal(map[string]any{"external_source": "syndra", "external_key": "syndra:prod:version_bug:42", "bug_entity_type": "version_bug", "sync_source_env": "prod", "bug_assignee_name": handlerTestName, "bug_version_id": 42})
	bug := f.Issue(t, "Manual Bug", testutil.Cols{"number": 42, "origin_type": "external_issue", "origin_id": "dd3637be-9385-447b-86d1-9547ddb1feda", "metadata": meta, "assignee_type": "member", "assignee_id": testUserID})
	box, err := secretbox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	installs, err := lark.NewInstallationService(testHandler.Queries, box)
	if err != nil {
		t.Fatal(err)
	}
	bot, err := installs.Upsert(t.Context(), lark.InstallationParams{WorkspaceID: parseUUID(ws), AgentID: parseUUID(expert), InstallerUserID: parseUUID(testUserID), AppID: "cli_manual_" + uuid.NewString(), AppSecret: "fixture", BotOpenID: "ou_bot"})
	if err != nil {
		t.Fatal(err)
	}
	f.Insert(t, "channel_user_binding", testutil.Cols{"workspace_id": ws, "channel_type": "feishu", "installation_id": bot.ID, "multica_user_id": testUserID, "channel_user_id": "ou_owner"})
	f.Cleanup(t, "DELETE FROM local_syndra_feishu_issue_topic WHERE installation_id=$1", bot.ID)
	api := &recordingBugBot{}
	h := &Handler{DB: testPool, TxStarter: testPool, Queries: testHandler.Queries, IssueService: testHandler.IssueService, Bus: testHandler.Bus, TaskService: testHandler.TaskService, LarkInstallations: installs, LarkAPIClient: api}
	inst := engine.ResolvedInstallation{WorkspaceID: parseUUID(ws), ID: bot.ID, AgentID: parseUUID(expert), Platform: bot, Active: true}
	say := func(user, body string, quote ...string) string {
		t.Helper()
		text, _ := json.Marshal(map[string]string{"text": body})
		raw, _ := json.Marshal(lark.InboundMessage{MessageType: "text", CommandBody: body, Content: string(text)})
		m := channel.InboundMessage{MessageID: uuid.NewString(), Type: channel.MsgTypeText, Source: channel.Source{ChatType: channel.ChatTypeP2P, ChannelType: channel.TypeFeishu}, IssueTopicKey: "QTB-42", CommandText: body, Raw: raw}
		if len(quote) > 0 {
			m.ReplyTo = &channel.ReplyCtx{MessageID: quote[0]}
		}
		if len(quote) > 1 {
			m.IssueTopicRoot = "om_root"
			m.Source.ThreadID = "omt_fixture"
			m.Source.SenderID = "ou_owner"
			api.history = []lark.LarkMessage{{MessageID: m.MessageID, SenderType: "user", SenderID: "ou_owner"}, {MessageID: quote[1], SenderType: "app", SenderID: bot.AppID}}
		}
		reply, err := h.SyndraFeishuCommand(t.Context(), inst, engine.ResolvedIdentity{UserID: parseUUID(user)}, m)
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	runs := func() int { return f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", bug) }
	for _, body := range []string{"修得怎么样了？", "请不要修复", "能帮我修一下吗？", "帮我修 QTB-43", "同意"} {
		say(testUserID, body)
	}
	say(other, "帮我修一下")
	if runs() != 0 {
		t.Fatal("notification, question or other actor started repair")
	}
	// The chat tool starts the repair; subsequent review decisions still use the inbound route.
	importer := h.syndraBranchImporter(h.Queries)
	original, err := h.Queries.GetIssueInWorkspace(t.Context(), db.GetIssueInWorkspaceParams{WorkspaceID: parseUUID(ws), ID: parseUUID(bug)})
	if err != nil {
		t.Fatal(err)
	}
	turn := f.Task(t, expert, testutil.Cols{"runtime_id": rt, "status": "completed"})
	if _, _, err := importer.DelegateManualRepair(t.Context(), original, parseUUID(expert), parseUUID(testUserID), nil, &externalissue.RepairChatRequest{Text: "帮我修一下", TaskID: parseUUID(turn), CheckTurn: func(*db.Queries) error { return nil }}); err != nil {
		t.Fatal(err)
	}
	if runs() != 1 {
		t.Fatal("duplicate manual dispatch")
	}
	if f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND context ? 'assignment_source'", bug) != 0 {
		t.Fatal("manual delegation marked as automatic repair")
	}
	var task string
	f.QueryRow(t, "SELECT id::text FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND originator_user_id=$3", bug, expert, testUserID).Scan(&task)
	f.Exec(t, "UPDATE agent_task_queue SET status='running' WHERE id=$1", task)
	const version = "feature/v3_wn"
	const origin = "git@gitee.com:example/work.git"
	const pr = "https://gitee.com/example/work/pulls/17"
	sha := strings.Repeat("a", 40)
	request := func(body map[string]any, want int) map[string]any {
		t.Helper()
		req := withURLParam(newRequestAs(testUserID, "POST", "/", body), "id", bug)
		testutil.WithHeaders(req, "X-Workspace-ID", ws, "X-Actor-Source", "task_token", "X-Agent-ID", expert, "X-Task-ID", task)
		var out map[string]any
		testutil.Call(t, testHandler.ResolveSyndraBranch, req).Want(want).JSON(&out)
		return out
	}
	if r := request(map[string]any{"repo": origin, "candidates": []string{version}}, 200); r["manual_repair"] != true || r["state"] != "waiting" {
		t.Fatal(r)
	}
	if r := say(testUserID, "确认分支 QTB-42 work "+version); !strings.Contains(r, "已在") {
		t.Fatal(r)
	}
	currentCode := ""
	prCall := func(operation, head, base, commit string, want int) {
		t.Helper()
		req := withURLParam(newRequestAs(testUserID, "POST", "/", map[string]any{"issue": "QTB-42", "repo": "example/work", "base": base, "head": head, "operation": operation, "sha": commit, "review_code": currentCode, "number": 17, "title": "QTB-42: fix"}), "id", bug)
		testutil.WithHeaders(req, "X-Workspace-ID", ws, "X-Actor-Source", "task_token", "X-Agent-ID", expert, "X-Task-ID", task)
		testutil.Call(t, testHandler.SyndraGiteePR, req).Want(want)
	}
	const head = "bug/QTB-42-fix"
	prCall("ensure", head, version, sha, 409)
	prCall("ensure-test", version, "test", sha, 400)
	request(map[string]any{"repo": origin, "test_pr": pr, "test_head": sha}, 409)
	report := func(verdict string, n int) string {
		return fmt.Sprintf("## 🔍 本地代码改动审查报告\nqtb-local-code-review v2.7.0\n### 整体评价\n### 变更概要\n### 问题清单\n### 验证结果\n### 覆盖范围\n**团队规范：** fixture\n**已审查：** 1/1\n### ✅ 亮点\n### 📊 结论\n%s\n**问题统计：** 🔴 Critical 0 / 🟠 High 0 / 🟡 Medium %d / 🟢 Low 0", verdict, n)
	}
	previousCode := ""
	doReview := func(verdict string, n int) map[string]any {
		t.Helper()
		v := request(map[string]any{"repo": origin, "code_review": map[string]any{"head": head, "sha": sha, "base_sha": strings.Repeat("c", 40), "supersedes": previousCode, "skill_version": "2.7.0", "reviewable_files": 1, "summary": "核对兼容分支和回归验证。", "report": report(verdict, n)}}, 200)["code_review"].(map[string]any)
		currentCode = v["code"].(string)
		return v
	}
	old := doReview("💬 COMMENT", 1)
	if old["code"] != doReview("💬 COMMENT", 1)["code"] || runs() != 1 || f.Count(t, "SELECT count(*) FROM inbox_item WHERE issue_id=$1 AND details->>'reason'='syndra_code_review'", bug) != 1 {
		t.Fatal("duplicate or missing review notification")
	}
	if f.Count(t, "SELECT count(*) FROM comment WHERE issue_id=$1 AND author_type='system' AND content LIKE '%qtb-local-code-review%'", bug) != 1 {
		t.Fatal("missing full review on original issue")
	}
	request(map[string]any{"repo": origin, "code_review": map[string]any{"head": head, "sha": strings.Repeat("b", 40), "base_sha": strings.Repeat("c", 40), "report": report("✅ APPROVE", 0), "skill_version": "2.7.0", "reviewable_files": 1, "summary": "replacement", "supersedes": currentCode}}, 409)
	msg := notifications.NotificationMessage{WorkspaceID: ws, RecipientUserID: testUserID, Type: "mentioned", IssueID: bug, IssueIdentifier: "QTB-42"}
	f.QueryRow(t, "SELECT id::text,body,details FROM inbox_item WHERE issue_id=$1 AND details->>'code'=$2", bug, old["code"]).Scan(&msg.InboxItemID, &msg.Body, &msg.Details)
	if !strings.Contains(msg.Body, "按评审修") {
		t.Fatal(msg.Body)
	}
	sender := SyndraExpertNotifications{Handler: h}
	if e := sender.Send(t.Context(), msg); e != nil {
		t.Fatal(e)
	}
	if len(api.cards) != 1 {
		t.Fatal("no formatted review prompt")
	}
	say(other, "按评审修")
	say(testUserID, "暂不改")
	say(testUserID, "接受风险")
	prCall("ensure", head, "test", sha, 409)
	say(testUserID, "暂不改")
	say(testUserID, "提 PR 到 test")
	say(testUserID, "同意合入 test abcdef123456")
	if runs() != 1 {
		t.Fatal("an implicit, stale or non-owner reply resumed work")
	}
	custom := "第二项别动，只修第一项，保留原校验"
	say(testUserID, custom, "om_card")
	state := request(map[string]any{"repo": origin}, 200)["code_review"].(map[string]any)
	if state["action"] != "revise" || state["instruction"] != custom || runs() != 2 {
		t.Fatal("lost owner's decision", state)
	}
	prCall("ensure", head, "test", sha, 409)
	sha = strings.Repeat("b", 40)
	previousCode = currentCode
	clean := doReview("✅ APPROVE", 0)
	if clean["code"] == old["code"] || clean["action"] != nil {
		t.Fatal("new snapshot inherited old decision")
	}
	say(testUserID, "提 PR 到 test", "om_card")
	say(testUserID, old["code"].(string)+" 提 PR 到 test")
	prCall("ensure", head, "test", sha, 409)
	say(testUserID, "提 PR 到 release/v3.1")
	say(testUserID, "提 PR 到 release/v3.1")
	prCall("ensure", head, "test", sha, 409)
	prCall("ensure", head, "release/v3.1", strings.Repeat("a", 40), 409)
	prCall("ensure", "bug/QTB-42-other", "release/v3.1", sha, 409)
	prCall("ensure", head, "release/v3.1", sha, 200)
	if runs() != 2 {
		t.Fatal("duplicate continuation")
	}
	// Repeat the same gate on an automatic issue without a manual grant.
	t.Setenv("MULTICA_EXTERNAL_BUG_AUTOMATION_ASSIGNEES", handlerTestName)
	f.Exec(t, "DELETE FROM local_syndra_manual_repair WHERE issue_id=$1", bug)
	f.Exec(t, "DELETE FROM local_syndra_code_review WHERE issue_id=$1", bug)
	previousCode = ""
	f.Exec(t, `UPDATE issue SET metadata=metadata||'{"multica_bug_automation":true}' WHERE id=$1`, bug)
	doReview("✅ APPROVE", 1)
	say(testUserID, "提 PR 到 test")
	prCall("ensure", head, "test", sha, 409)
	say(testUserID, "接受风险，提 PR 到 test")
	prCall("authorize", head, "test", sha, 200)
	prCall("ensure", head, "test", sha, 200)
	prCall("record-pr", head, "test", sha, 200)
	prCall("ensure", head, "test", sha, 409)
	if r := say(testUserID, "提 PR 到 test"); !strings.Contains(r, "https://gitee.com/example/work/pulls/17") {
		t.Fatal(r)
	}
}
