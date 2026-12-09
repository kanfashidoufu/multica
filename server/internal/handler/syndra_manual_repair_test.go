package handler

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/externalissue"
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
	for _, table := range []string{"local_syndra_manual_repair", "local_syndra_code_review", "local_syndra_personal_branch", "local_syndra_branch_wait", "local_syndra_branch_override", "issue", "comment", "inbox_item", "issue_wakeup", "activity_log", "channel_installation", "channel_user_binding"} {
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
	runs := func() int { return f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", bug) }
	f.Insert(t, "channel_user_binding", testutil.Cols{"workspace_id": ws, "channel_type": "feishu", "installation_id": bot.ID, "multica_user_id": other, "channel_user_id": "ou_other"})
	api.topicMessages = make(map[string]lark.LarkMessage)
	say := func(user, text, action, target string, risk bool, quote string, want int) string {
		t.Helper()
		open := "ou_owner"
		if user == other {
			open = "ou_other"
		}
		session := f.ChatSession(t, expert, testutil.Cols{"creator_id": user})
		om := uuid.NewString()
		binding := f.Insert(t, "channel_chat_session_binding", testutil.Cols{"chat_session_id": session, "installation_id": bot.ID, "channel_type": "feishu", "channel_chat_id": "oc_" + om, "chat_type": "p2p", "last_message_id": om, "route_revision": 1, "context_revision": 1})
		turn := f.Task(t, expert, testutil.Cols{"runtime_id": rt, "chat_session_id": session, "originator_user_id": user, "accountable_user_id": user, "status": "running", "channel_context_revision": 1})
		f.Exec(t, "UPDATE agent_task_queue SET chat_input_task_id=id WHERE id=$1", turn)
		f.Insert(t, "chat_message", testutil.Cols{"chat_session_id": session, "task_id": turn, "role": "user", "content": text, "channel_ingested": true})
		f.InsertNoID(t, "channel_task_delivery", testutil.Cols{"task_id": turn, "binding_id": binding, "installation_id": bot.ID, "channel_type": "feishu", "channel_chat_id": "oc_" + om, "chat_type": "p2p", "channel_message_id": om, "channel_sender_id": open, "route_revision": 1, "config": `{"syndra_issue":"QTB-42","syndra_root":"om_root"}`}, "task_id=$1", turn)
		raw, _ := json.Marshal(map[string]string{"text": text})
		api.incoming = lark.LarkMessage{MessageID: om, MessageType: "text", SenderType: "user", SenderID: open, ParentID: quote, CreateTime: "2000", Content: string(raw)}
		call := func(method string, body any, status int) (out struct {
			Reviews []expertReviewOption
			Reply   string
		}) {
			t.Helper()
			req := newRequestAs(user, method, "/api/issues/syndra-feishu-review", body)
			testutil.WithHeaders(req, "X-Workspace-ID", ws, "X-Actor-Source", "task_token", "X-Agent-ID", expert, "X-Task-ID", turn)
			testutil.Call(t, h.SyndraFeishuReview, req).Want(status).JSON(&out)
			return
		}
		options := call("GET", nil, 200).Reviews
		if action == "" {
			return ""
		} // The expert chose to answer without writing.
		snap := "stale or unavailable"
		if len(options) == 1 && options[0].Snapshot != "" {
			snap = options[0].Snapshot
		}
		input := expertReviewChoice{Issue: "QTB-42", Action: action, Target: target, AcceptRisk: risk, Snapshot: snap}
		if action == "revise" && user == testUserID && quote == "om_card" {
			original := api.incoming
			api.incoming.Content = `{"text":"这单我另有安排"}`
			call("POST", input, 409)
			api.incoming = original
			api.incoming.CreateTime = "999"
			call("POST", input, 409)
			api.incoming = original
			api.incoming.SenderID = "ou_other"
			call("POST", input, 403)
			api.incoming = original
		}
		res := call("POST", input, want)
		if want == 200 && strings.Contains(res.Reply, "已记下：") {
			if retry := call("POST", input, 200); !strings.Contains(retry.Reply, "不会重复") {
				t.Fatal("lost receipt on retry", retry)
			}
			input.Action = "hold"
			input.Target = ""
			input.AcceptRisk = false
			call("POST", input, 409)
		}
		return res.Reply
	}
	// The chat tool starts the repair; subsequent decisions use a separate authenticated chat tool.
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
	wsRow, err := h.Queries.GetWorkspace(t.Context(), parseUUID(ws))
	if err != nil {
		t.Fatal(err)
	}
	if r, err := h.recordFeishuBranch(t.Context(), inst, parseUUID(testUserID), "om_branch", wsRow, 42, false, false, "work", version, nil); err != nil || !strings.Contains(r, "已在") {
		t.Fatal(r)
	}
	// Feishu branch confirmation immediately enqueues the continuation run; advance the active task to it.
	if runs() != 2 {
		t.Fatalf("expected immediate continuation run after branch confirmation, got %d runs", runs())
	}
	f.Exec(t, "UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE id=$1", task)
	f.QueryRow(t, "SELECT id::text FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND status='queued' ORDER BY created_at DESC LIMIT 1", bug, expert).Scan(&task)
	f.Exec(t, "UPDATE agent_task_queue SET status='running' WHERE id=$1", task)
	currentCode := ""
	prCall := func(operation, head, base, commit string, want int) {
		t.Helper()
		req := withURLParam(newRequestAs(testUserID, "POST", "/", map[string]any{"issue": "QTB-42", "repo": "example/work", "base": base, "head": head, "operation": operation, "sha": commit, "review_code": currentCode, "number": 17, "title": "QTB-42: fix", "target_before": strings.Repeat("c", 40), "integrated": commit}), "id", bug)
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
		message := "om_" + currentCode
		f.Exec(t, "UPDATE local_syndra_code_review SET message_id=$1, installation_id=$2 WHERE issue_id=$3", message, bot.ID, bug)
		api.topicMessages[message] = lark.LarkMessage{MessageID: message, SenderType: "app", SenderID: bot.AppID, CreateTime: "1000"}
		return v
	}
	old := doReview("💬 COMMENT", 1)
	if old["code"] != doReview("💬 COMMENT", 1)["code"] || runs() != 2 || f.Count(t, "SELECT count(*) FROM inbox_item WHERE issue_id=$1 AND details->>'reason'='syndra_code_review'", bug) != 1 {
		t.Fatal("duplicate or missing review notification")
	}
	if f.Count(t, "SELECT count(*) FROM comment WHERE issue_id=$1 AND author_type='system' AND content LIKE '%qtb-local-code-review%'", bug) != 1 {
		t.Fatal("missing full review on original issue")
	}
	request(map[string]any{"repo": origin, "code_review": map[string]any{"head": head, "sha": strings.Repeat("b", 40), "base_sha": strings.Repeat("c", 40), "report": report("✅ APPROVE", 0), "skill_version": "2.7.0", "reviewable_files": 1, "summary": "replacement", "supersedes": currentCode}}, 409)
	msg := notifications.NotificationMessage{WorkspaceID: ws, RecipientUserID: testUserID, Type: "mentioned", IssueID: bug, IssueIdentifier: "QTB-42"}
	f.QueryRow(t, "SELECT id::text,body,details FROM inbox_item WHERE issue_id=$1 AND details->>'code'=$2", bug, old["code"]).Scan(&msg.InboxItemID, &msg.Body, &msg.Details)
	if !strings.Contains(msg.Body, currentCode) {
		t.Fatal(msg.Body)
	}
	sender := SyndraExpertNotifications{Handler: h}
	if e := sender.Send(t.Context(), msg); e != nil {
		t.Fatal(e)
	}
	if len(api.cards) != 1 {
		t.Fatal("no formatted review prompt")
	}
	api.topicMessages["om_card"] = lark.LarkMessage{MessageID: "om_card", SenderType: "app", SenderID: bot.AppID, CreateTime: "1000"}
	say(other, "照他们说的弄", "revise", "", false, "", 409)
	say(testUserID, "先留在这里，别往外送", "hold", "", false, "", 200)
	say(testUserID, "我知道这些隐患，先记下", "accept", "", false, "", 200)
	prCall("ensure", head, "test", sha, 409)
	say(testUserID, "先留在这里，别往外送", "hold", "", false, "", 200)
	say(testUserID, "测试线开个请求给我过目", "request_pr", "test", false, "", 200)
	say(testUserID, "之前提过什么？", "", "", false, "", 200)
	if runs() != 2 {
		t.Fatal("an implicit, stale or non-owner reply resumed work")
	}
	custom := "第二项别动，只修第一项，保留原校验"
	say(testUserID, custom, "revise", "", false, "om_card", 200)
	state := request(map[string]any{"repo": origin}, 200)["code_review"].(map[string]any)
	if state["action"] != "revise" || state["instruction"] != custom || runs() != 3 {
		t.Fatal("lost owner's decision", state)
	}
	prCall("ensure", head, "test", sha, 409)
	sha = strings.Repeat("b", 40)
	previousCode = currentCode
	clean := doReview("✅ APPROVE", 0)
	if clean["code"] == old["code"] || clean["action"] != nil {
		t.Fatal("new snapshot inherited old decision")
	}
	say(testUserID, "留个请求让测试看", "request_pr", "test", false, "om_card", 409)
	say(testUserID, "刚才那份报告", "request_pr", "test", false, "om_"+old["code"].(string), 409)
	prCall("ensure", head, "test", sha, 409)
	say(testUserID, "在 release/v3.1 给我留个请求，我来审", "request_pr", "release/v3.1", false, "", 200)
	say(testUserID, "在 release/v3.1 给我留个请求，我来审", "request_pr", "release/v3.1", false, "", 200)
	prCall("ensure", head, "test", sha, 409)
	prCall("ensure", head, "release/v3.1", strings.Repeat("a", 40), 409)
	prCall("ensure", "bug/QTB-42-other", "release/v3.1", sha, 409)
	prCall("ensure", head, "release/v3.1", sha, 200)
	if runs() != 3 {
		t.Fatal("duplicate continuation")
	}
	// Repeat the same gate on an automatic issue without a manual grant.
	t.Setenv("MULTICA_EXTERNAL_BUG_AUTOMATION_ASSIGNEES", handlerTestName)
	f.Exec(t, "DELETE FROM local_syndra_manual_repair WHERE issue_id=$1", bug)
	f.Exec(t, "DELETE FROM local_syndra_code_review WHERE issue_id=$1", bug)
	previousCode = ""
	f.Exec(t, `UPDATE issue SET metadata=metadata||'{"multica_bug_automation":true}' WHERE id=$1`, bug)
	doReview("✅ APPROVE", 1)
	say(testUserID, "测试线开个请求给我过目", "request_pr", "test", false, "", 200)
	prCall("ensure", head, "test", sha, 409)
	say(testUserID, "别开请求，让测试线直接拿到修复", "direct_merge", "test", false, "", 200)
	prCall("check-direct", head, "test", sha, 409)
	say(testUserID, "这几项我承担，让测试那边审一下请求", "request_pr", "test", true, "", 200)
	prCall("authorize", head, "test", sha, 200)
	prCall("ensure", head, "test", sha, 200)
	prCall("record-pr", head, "test", sha, 200)
	prCall("ensure", head, "test", sha, 409)
	if r := say(testUserID, "测试线开个请求给我过目", "request_pr", "test", false, "", 200); !strings.Contains(r, "https://gitee.com/example/work/pulls/17") {
		t.Fatal(r)
	}
	prCall("check-direct", head, "test", sha, 409)
	say(other, "直接发测试", "direct_merge", "test", false, "", 409)
	say(testUserID, "直接送生产", "direct_merge", "release", false, "", 400)
	prCall("check-direct", head, "release", sha, 409)
	say(testUserID, "这次通过，别再建请求，进原版本线就行", "direct_merge", "@version", false, "", 200)
	prCall("check-direct", head, version, sha, 200)
	prCall("ensure", head, version, sha, 409)
	prCall("check-direct", head, "test", sha, 409)
	prCall("check-direct", head, version, strings.Repeat("d", 40), 409)
	prCall("record-direct", head, version, sha, 403)
	receipt := withURLParam(newRequestAs(testUserID, "POST", "/", map[string]any{"issue": "QTB-42", "repo": "example/work", "base": version, "head": head, "operation": "record-direct", "sha": sha, "target_before": strings.Repeat("c", 40), "integrated": sha, "review_code": currentCode}), "taskId", task)
	testutil.Call(t, testHandler.RecordSyndraDirectMerge, receipt).Want(200)
	if r := say(testUserID, "还是直接送原版本", "direct_merge", "@version", false, "", 200); !strings.Contains(r, sha) {
		t.Fatal("missing previous merge acknowledgement", r)
	}
}
