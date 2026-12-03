package handler

import (
	"encoding/json"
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
)

func TestSyndraManualFeishuRepairAndTestReview(t *testing.T) {
	t.Setenv("MULTICA_EXTERNAL_BUG_AUTOMATION_ASSIGNEES", "nobody-in-this-test")
	ws := dbfx.Workspace(t, "manual", externalissue.ExpertWorkspace, testutil.Cols{"issue_prefix": "QTB", "repos": `[{"url":"git@gitee.com:example/work.git"}]`})
	f := testutil.New(testPool, ws, testUserID)
	f.Member(t, ws, testUserID, "owner")
	other := f.User(t, "other member", uuid.NewString()+"@example.test")
	f.Member(t, ws, other, "member")
	rt := f.Runtime(t, "manual runtime")
	expert := f.Agent(t, externalissue.BugExpertName, rt, testutil.Cols{"visibility": "workspace", "permission_mode": "public_to"})
	f.Insert(t, "agent_invocation_target", testutil.Cols{"agent_id": expert, "target_type": "workspace", "target_id": ws})
	for _, table := range []string{"local_syndra_manual_repair", "issue", "comment", "inbox_item", "issue_wakeup", "activity_log", "channel_installation", "channel_user_binding"} {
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
	if r := say(testUserID, "帮我修一下"); !strings.Contains(r, "已排队") {
		t.Fatal(r)
	}
	say(testUserID, "接手修复 QTB-42")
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
	checkPR := func(head, base string, want int) {
		t.Helper()
		req := withURLParam(newRequestAs(testUserID, "POST", "/", map[string]any{"issue": "QTB-42", "repo": "example/work", "base": base, "head": head, "operation": "ensure-test", "sha": sha, "title": "QTB-42: test"}), "id", bug)
		testutil.WithHeaders(req, "X-Workspace-ID", ws, "X-Actor-Source", "task_token", "X-Agent-ID", expert, "X-Task-ID", task)
		testutil.Call(t, testHandler.SyndraGiteePR, req).Want(want)
	}
	checkPR("someone-else", "test", 409)
	checkPR(version, "prod", 400)
	checkPR(version, "test", 200)
	request(map[string]any{"repo": origin, "test_pr": "https://gitee.com/other/work/pulls/17", "test_head": sha}, 409)
	review := func() map[string]any {
		return request(map[string]any{"repo": origin, "test_pr": pr, "test_head": sha}, 200)["test_review"].(map[string]any)
	}
	first := review()
	if f.Count(t, "SELECT count(*) FROM issue WHERE id=$1 AND status='in_review'", bug) != 1 {
		t.Fatal("ready PR not in review")
	}
	if first["approved"] != false || first["code"] != review()["code"] {
		t.Fatal(first)
	}
	if f.Count(t, "SELECT count(*) FROM inbox_item WHERE issue_id=$1 AND details->>'reason'='syndra_test_review'", bug) != 1 {
		t.Fatal("duplicate or missing review question")
	}
	sha = strings.Repeat("b", 40)
	next := review()
	say(testUserID, "同意合入 test "+first["code"].(string))
	say(other, "同意合入 test "+next["code"].(string))
	if next["code"] == first["code"] || review()["approved"] != false || runs() != 1 {
		t.Fatal("stale or different member approved test")
	}
	msg := notifications.NotificationMessage{WorkspaceID: ws, RecipientUserID: testUserID, Type: "mentioned", IssueID: bug, IssueIdentifier: "QTB-42"}
	f.QueryRow(t, "SELECT id::text,body,details FROM inbox_item WHERE issue_id=$1 AND details->>'code'=$2", bug, next["code"]).Scan(&msg.InboxItemID, &msg.Body, &msg.Details)
	sender := SyndraExpertNotifications{Handler: h}
	if err := sender.Send(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	if len(api.cards)+len(api.sent) != 1 {
		t.Fatal("missing expert question")
	}
	say(testUserID, "可以", "om_unrelated")
	if review()["approved"] != false {
		t.Fatal("accepted a quote of a different message")
	}
	messageID := "om_fixture"
	if len(api.cards) == 1 {
		messageID = "om_card"
	}
	say(testUserID, "可以", "om_root", "om_unrelated")
	if review()["approved"] != false {
		t.Fatal("looked past intervening message")
	}
	say(testUserID, "同意", messageID)
	if review()["approved"] != true || runs() != 2 {
		t.Fatal("quoting the delivered question did not resume the task")
	}
	if reply := say(testUserID, "可以", "om_root", messageID); !strings.Contains(reply, "已经确认过") {
		t.Fatalf("plain topic follow-up missed original question: %q", reply)
	}
	say(testUserID, "同意合入 test "+next["code"].(string))
	if review()["approved"] != true || runs() != 2 {
		t.Fatal("expected exactly one continuation for current approval")
	}
	sha = strings.Repeat("c", 40)
	newProposal := review()
	say(testUserID, "同意合入 test "+newProposal["code"].(string))
	if review()["approved"] != true || runs() != 2 {
		t.Fatal("a queued continuation lost the next approval")
	}
}
