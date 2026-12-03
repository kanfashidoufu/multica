package handler

import (
	"encoding/json"
	"errors"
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

func TestSyndraFirstFeishuReply(t *testing.T) {
	ctx := t.Context()
	t.Setenv("MULTICA_EXTERNAL_BUG_AUTOMATION_ASSIGNEES", "nobody-in-this-test")
	ws := dbfx.Workspace(t, "Expert", externalissue.ExpertWorkspace, testutil.Cols{"issue_prefix": "QTB"})
	f := testutil.New(testPool, ws, testUserID)
	f.Member(t, ws, testUserID, "member")
	rt := f.Runtime(t, "expert fixture")
	agent := f.Agent(t, externalissue.BugExpertName, rt, testutil.Cols{"visibility": "workspace", "permission_mode": "public_to"})
	f.Insert(t, "agent_invocation_target", testutil.Cols{"agent_id": agent, "target_type": "workspace", "target_id": ws})
	for _, table := range []string{"local_syndra_manual_repair", "issue", "comment", "channel_installation", "channel_user_binding"} {
		f.Cleanup(t, "DELETE FROM "+table+" WHERE workspace_id=$1", ws)
	}
	f.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id IN (SELECT id FROM issue WHERE workspace_id=$1)", ws)
	const tenant = "silent-test-tenant"
	f.Insert(t, "user_external_identity", testutil.Cols{"user_id": testUserID, "provider": "lark", "tenant_key": tenant, "external_user_id": "staff-a", "open_id": "ou_login_app", "union_id": "on_shared", "last_synced_at": testutil.Raw("now()")})
	meta, _ := json.Marshal(map[string]any{"external_source": "syndra", "external_key": "syndra:prod:version_bug:42", "bug_entity_type": "version_bug", "sync_source_env": "prod", "bug_assignee_name": handlerTestName, "bug_version_id": 42, "sync_schema_version": "syndra.multica.version_bug.webhook.v2", "bug_verified_member_id": testUserID, "bug_assignee_syndra_user_id": "42"})
	bug := f.Issue(t, "original Bug", testutil.Cols{"number": 2206, "origin_type": "external_issue", "origin_id": "dd3637be-9385-447b-86d1-9547ddb1feda", "metadata": meta, "assignee_type": "member", "assignee_id": testUserID})
	box, err := secretbox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	installs, err := lark.NewInstallationService(testHandler.Queries, box)
	if err != nil {
		t.Fatal(err)
	}
	bot, err := installs.Upsert(ctx, lark.InstallationParams{WorkspaceID: parseUUID(ws), AgentID: parseUUID(agent), InstallerUserID: parseUUID(testUserID), AppID: "cli_" + uuid.NewString(), AppSecret: "fixture", BotOpenID: "ou_expert"})
	if err != nil {
		t.Fatal(err)
	}
	set := lark.NewFeishuResolverSet(lark.NewChannelStore(testHandler.Queries), nil, nil, nil, nil, nil)
	api := &recordingBugBot{incoming: lark.LarkMessage{MessageID: "om_original", MessageType: "interactive", SenderType: "app", SenderID: bot.AppID}}
	h := &Handler{DB: testPool, TxStarter: testPool, Queries: testHandler.Queries, LarkAPIClient: api, LarkInstallations: installs, Bus: testHandler.Bus, IssueService: testHandler.IssueService, TaskService: testHandler.TaskService}
	resolver := SyndraFeishuIdentity{Handler: h, Next: set.Identity}
	const text = "你自己拉master的分支修复然后合并到test并做测试"
	inbound := func(sender, employee, union, org, chatType string) (engine.ResolvedInstallation, channel.InboundMessage) {
		t.Helper()
		frame := map[string]any{"header": map[string]any{"app_id": bot.AppID, "event_type": "im.message.receive_v1", "tenant_key": org, "event_id": uuid.NewString()}, "event": map[string]any{"sender": map[string]any{"sender_type": "user", "tenant_key": org, "sender_id": map[string]string{"user_id": employee, "union_id": union, "open_id": sender}}, "message": map[string]any{"chat_id": "oc_private", "chat_type": chatType, "thread_id": "omt_1", "root_id": "om_original", "parent_id": "om_original", "message_id": uuid.NewString(), "message_type": "text", "content": `{"text":"@_user_1 ` + text + `"}`, "mentions": []any{map[string]any{"key": "@_user_1", "id": map[string]string{"open_id": "ou_expert"}}}}}}
		raw, _ := json.Marshal(frame)
		lm, ok, e := lark.NewLarkJSONFrameDecoder().Decode(raw, bot)
		if e != nil || !ok {
			t.Fatal(e)
		}
		original, _ := json.Marshal(lm)
		m := channel.InboundMessage{Source: channel.Source{ChannelType: channel.TypeFeishu, ChatType: channel.ChatType(chatType), SenderID: sender, ChatID: string(lm.ChatID), ThreadID: lm.ThreadID}, MessageID: lm.MessageID, EventID: lm.EventID, ReplyTo: &channel.ReplyCtx{RootID: lm.RootID, MessageID: lm.ParentID}, Type: channel.MsgTypeText, CommandText: lm.CommandBody, Text: lm.Body, Raw: original}
		inst, e := set.Installation.ResolveInstallation(ctx, m)
		if e != nil {
			t.Fatal(e)
		}
		return inst, m
	}
	bindings := func() int {
		return f.Count(t, "SELECT count(*) FROM channel_user_binding WHERE installation_id=$1", bot.ID)
	}
	for _, tc := range []struct{ label, employee, union, org, chat string }{
		{"different tenant", "staff-a", "on_shared", "other", "p2p"},
		{"no stable ID", "", "", tenant, "p2p"},
		{"uncorroborated union", "", "on_shared", tenant, "p2p"},
		{"conflicting stable IDs", "staff-a", "on_different", tenant, "p2p"},
		{"login app open id is not an employee ID", "ou_login_app", "", tenant, "p2p"},
		{"group unchanged", "staff-a", "on_shared", tenant, "group"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			inst, m := inbound("ou_new", tc.employee, tc.union, tc.org, tc.chat)
			_, e := resolver.ResolveSender(ctx, inst, m)
			if !errors.Is(e, engine.ErrSenderUnbound) || bindings() != 0 {
				t.Fatal("unexpected bind", e)
			}
		})
	}
	t.Run("ambiguous even if second account is not a member", func(t *testing.T) {
		other := f.User(t, "other", uuid.NewString()+"@example.test")
		f.Insert(t, "user_external_identity", testutil.Cols{"user_id": other, "provider": "lark", "tenant_key": tenant, "external_user_id": "staff-a", "open_id": "ou_login_other", "last_synced_at": testutil.Raw("now()")})
		inst, m := inbound("ou_new", "staff-a", "", tenant, "p2p")
		if _, e := resolver.ResolveSender(ctx, inst, m); !errors.Is(e, engine.ErrSenderUnbound) || bindings() != 0 {
			t.Fatal(e)
		}
	})
	t.Run("stale installation frame", func(t *testing.T) {
		inst, m := inbound("ou_new", "staff-a", "", tenant, "p2p")
		var raw lark.InboundMessage
		if e := json.Unmarshal(m.Raw, &raw); e != nil {
			t.Fatal(e)
		}
		raw.SenderEvidence.Generation = "old"
		m.Raw, _ = json.Marshal(raw)
		if _, e := resolver.ResolveSender(ctx, inst, m); !errors.Is(e, engine.ErrSenderUnbound) || bindings() != 0 {
			t.Fatal("stale connection bound user", e)
		}
	})
	t.Run("ordinary workspace agent remains opt-in", func(t *testing.T) {
		f.Exec(t, "UPDATE agent SET name='ordinary expert' WHERE id=$1", agent)
		defer f.Exec(t, "UPDATE agent SET name=$1 WHERE id=$2", externalissue.BugExpertName, agent)
		inst, m := inbound("ou_new", "staff-a", "", tenant, "p2p")
		if _, e := resolver.ResolveSender(ctx, inst, m); !errors.Is(e, engine.ErrSenderUnbound) || bindings() != 0 {
			t.Fatal(e)
		}
	})
	t.Run("non-member", func(t *testing.T) {
		foreign := f.User(t, "not a member", uuid.NewString()+"@example.test")
		f.Insert(t, "user_external_identity", testutil.Cols{"user_id": foreign, "provider": "lark", "tenant_key": tenant, "external_user_id": "foreign-uid", "open_id": "ou_login_foreign", "last_synced_at": testutil.Raw("now()")})
		inst, m := inbound("ou_new", "foreign-uid", "", tenant, "p2p")
		if _, e := resolver.ResolveSender(ctx, inst, m); !errors.Is(e, engine.ErrSenderUnbound) || bindings() != 0 || f.Count(t, "SELECT count(*) FROM member WHERE user_id=$1 AND workspace_id=$2", foreign, ws) != 0 {
			t.Fatal("auto-admitted a nonmember", e)
		}
	})
	f.InsertNoID(t, "local_syndra_feishu_issue_topic", testutil.Cols{"installation_id": bot.ID, "member_id": testUserID, "issue_id": bug, "recipient_type": "union_id", "recipient_id": "on_shared", "root_message_id": "om_original"}, "issue_id=$1", bug)
	inst, m := inbound("ou_expert_app", "", "on_shared", tenant, "p2p")
	api.incoming.SenderID = "cli_old_app"
	if _, e := resolver.ResolveSender(ctx, inst, m); !errors.Is(e, engine.ErrSenderUnbound) || bindings() != 0 {
		t.Fatal("reused another app's historical union receipt", e)
	}
	api.incoming.SenderID = bot.AppID
	identity, e := resolver.ResolveSender(ctx, inst, m)
	if e != nil || identity.UserID != parseUUID(testUserID) || bindings() != 1 {
		t.Fatal("verified union did not bind", e)
	}
	if _, e := set.Identity.ResolveSender(ctx, inst, m); e != nil {
		t.Fatal("binding not persisted", e)
	}
	m.IssueTopicRoot, m.IssueTopicKey, e = testHandler.SyndraFeishuIssueReply(ctx, inst, identity, m)
	if e != nil || m.IssueTopicKey != "QTB-2206" {
		t.Fatal("original topic not recovered", m.IssueTopicKey, e)
	}
	reply, e := testHandler.SyndraFeishuCommand(ctx, inst, identity, m)
	if e != nil || reply != "" {
		t.Fatal("repair intent must reach the expert", reply, e)
	}
	n := SyndraExpertNotifications{Handler: h}
	if err := n.Send(ctx, notifications.NotificationMessage{WorkspaceID: ws, IssueID: bug, IssueIdentifier: "QTB-2206", RecipientUserID: testUserID, InboxItemID: uuid.NewString(), Body: "请选择开发分支"}); err != nil {
		t.Fatal(err)
	}
	if len(api.rootCards) != 0 || len(api.sent) != 1 || api.sent[0].ReplyTarget.MessageID != "om_original" {
		t.Fatal("silent binding split the original topic")
	}
	// Emulate the chat tool invocation after the agent has interpreted this turn.
	session := f.ChatSession(t, agent)
	binding := f.Insert(t, "channel_chat_session_binding", testutil.Cols{"chat_session_id": session, "installation_id": bot.ID, "channel_type": "feishu", "channel_chat_id": "oc_private", "chat_type": "p2p", "last_message_id": m.MessageID, "route_revision": 1, "context_revision": 1})
	chatTask := f.Task(t, agent, testutil.Cols{"runtime_id": rt, "chat_session_id": session, "originator_user_id": testUserID, "accountable_user_id": testUserID, "status": "running", "channel_context_revision": 1})
	f.Exec(t, "UPDATE agent_task_queue SET chat_input_task_id=id WHERE id=$1", chatTask)
	f.Insert(t, "chat_message", testutil.Cols{"chat_session_id": session, "task_id": chatTask, "role": "user", "content": m.Text, "channel_ingested": true})
	config := `{"syndra_issue":"QTB-2206","syndra_root":"om_original","chat_id":"oc_private"}`
	f.InsertNoID(t, "channel_task_delivery", testutil.Cols{"task_id": chatTask, "binding_id": binding, "installation_id": bot.ID, "channel_type": "feishu", "channel_chat_id": "oc_private", "chat_type": "p2p", "channel_message_id": m.MessageID, "channel_sender_id": "ou_expert_app", "route_revision": 1, "config": config}, "task_id=$1", chatTask)
	sourceText, _ := json.Marshal(map[string]string{"text": "@_user_1 " + text})
	api.incoming = lark.LarkMessage{MessageType: "text", MessageID: m.MessageID, SenderID: "ou_expert_app", SenderType: "user", Content: string(sourceText), Mentions: []lark.LarkMessageMention{{Key: "@_user_1", ID: "ou_expert"}}}
	type toolResponse struct {
		Text, Topic, Snapshot, Reply string
		Candidates                   []repairCandidate
	}
	call := func(method string, body map[string]string, want int) toolResponse {
		t.Helper()
		req := newRequestAs(testUserID, method, "/api/issues/syndra-feishu-repair", body)
		testutil.WithHeaders(req, "X-Workspace-ID", ws, "X-Actor-Source", "task_token", "X-Agent-ID", agent, "X-Task-ID", chatTask)
		var out toolResponse
		testutil.Call(t, h.SyndraFeishuRepair, req).Want(want).JSON(&out)
		return out
	}
	state := call("GET", nil, 200)
	if state.Text != text || state.Topic != "QTB-2206" || state.Snapshot == "" || len(state.Candidates) != 0 {
		t.Fatal(state)
	}
	body := map[string]string{"snapshot": state.Snapshot, "issue": "QTB-999"}
	call("POST", body, 409)
	delete(body, "issue")
	api.incoming.Content = `{"text":"先别动，我只问下进度"}`
	call("POST", body, 409)
	api.incoming.Content = string(sourceText)
	api.incoming.SenderID = "ou_other"
	call("POST", body, 403)
	api.incoming.SenderID = "ou_expert_app"
	api.beforeRead = func() {
		f.Exec(t, "UPDATE channel_chat_session_binding SET last_message_id='newer' WHERE id=$1", binding)
	}
	call("POST", body, 409)
	api.beforeRead = nil
	f.Exec(t, "UPDATE channel_chat_session_binding SET last_message_id=$2 WHERE id=$1", binding, m.MessageID)
	f.Exec(t, "UPDATE channel_task_delivery SET config='{}' WHERE task_id=$1", chatTask)
	body["issue"] = "QTB-2206"
	call("POST", body, 409) // A topic snapshot cannot be carried into a flat DM.
	f.Exec(t, "UPDATE channel_task_delivery SET config=$2 WHERE task_id=$1", chatTask, config)
	delete(body, "issue")
	if f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", bug) != 0 {
		t.Fatal("unconfirmed tool calls enqueued work")
	}
	if got := call("POST", body, 200); !strings.Contains(got.Reply, "已排队") {
		t.Fatal(got)
	}
	if got := call("POST", body, 200); !strings.Contains(got.Reply, "重复") {
		t.Fatal(got)
	}
	t.Run("flat DM without an issue number", func(t *testing.T) {
		f.Exec(t, "UPDATE channel_task_delivery SET config='{}' WHERE task_id=$1", chatTask)
		other := f.User(t, "other owner", uuid.NewString()+"@example.test")
		f.Issue(t, "a different owner's private work", testutil.Cols{"origin_type": "external_issue", "origin_id": uuid.NewString(), "metadata": meta, "assignee_type": "member", "assignee_id": other, "number": 2207})
		api.incoming.Content = `{"text":"排班活动那条麻烦你弄妥，测试想今天验一下。"}`
		flat := call("GET", nil, 200)
		if flat.Topic != "" || len(flat.Candidates) != 1 || flat.Candidates[0].Issue != "QTB-2206" {
			t.Fatal(flat)
		}
		req := map[string]string{"snapshot": flat.Snapshot, "issue": "QTB-2207"}
		call("POST", req, 409)
		req["issue"] = "QTB-2206"
		if got := call("POST", req, 200); !strings.Contains(got.Reply, "重复") {
			t.Fatal(got)
		}
		api.incoming.Content = `{"text":"处理 QTB-2207"}`
		req["snapshot"] = call("GET", nil, 200).Snapshot
		call("POST", req, 409)
	})
	if f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND originator_user_id=$3", bug, agent, testUserID) != 1 ||
		f.Count(t, "SELECT count(*) FROM comment WHERE issue_id=$1 AND author_type='member' AND author_id=$2 AND content=$3 AND source_task_id=$4", bug, testUserID, text, chatTask) != 1 ||
		f.Count(t, "SELECT count(*) FROM local_syndra_code_review WHERE issue_id=$1", bug) != 0 {
		t.Fatal("lost request, duplicate run, or premature PR authority")
	}
	t.Run("second open ID cannot replace existing binding", func(t *testing.T) {
		inst, m := inbound("ou_impostor", "staff-a", "on_shared", tenant, "p2p")
		if _, e := resolver.ResolveSender(ctx, inst, m); !errors.Is(e, engine.ErrSenderUnbound) || bindings() != 1 {
			t.Fatal(e)
		}
	})
	f.Exec(t, "DELETE FROM channel_user_binding WHERE installation_id=$1", bot.ID)
	inst, m = inbound("ou_actual", "staff-a", "", tenant, "p2p")
	if id, e := resolver.ResolveSender(ctx, inst, m); e != nil || id.UserID != parseUUID(testUserID) || bindings() != 1 {
		t.Fatal("verified tenant user_id did not bind", e)
	}
	f.Exec(t, `UPDATE channel_installation SET config=jsonb_set(config,'{app_id}','"cli_replacement"'::jsonb) WHERE id=$1`, bot.ID)
	if _, e := set.Identity.ResolveSender(ctx, inst, m); !errors.Is(e, engine.ErrSenderUnbound) {
		t.Fatal("looked up a silently bound open_id in a different app namespace", e)
	}
}
