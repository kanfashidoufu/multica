package handler

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/integrations/channel"
	"github.com/multica-ai/multica/server/internal/integrations/channel/engine"
	"github.com/multica-ai/multica/server/internal/integrations/lark"
	"github.com/multica-ai/multica/server/internal/notifications"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type recordingBugBot struct {
	lark.APIClient
	sent          []lark.SendTextParams
	cards         []lark.SendMarkdownCardParams
	rootCards     []lark.SendMarkdownCardParams
	incoming      lark.LarkMessage
	topicMessages map[string]lark.LarkMessage
	history       []lark.LarkMessage
	beforeRead    func()
	replyErr      error
}

func (b *recordingBugBot) GetMessage(_ context.Context, _ lark.InstallationCredentials, id string) ([]lark.LarkMessage, error) {
	if b.beforeRead != nil {
		b.beforeRead()
	}
	if m, ok := b.topicMessages[id]; ok {
		return []lark.LarkMessage{m}, nil
	}
	if id != b.incoming.MessageID {
		return nil, nil
	}
	return []lark.LarkMessage{b.incoming}, nil
}
func (b *recordingBugBot) ListChatMessages(context.Context, lark.InstallationCredentials, lark.ListMessagesParams) ([]lark.LarkMessage, error) {
	return b.history, nil
}

func (b *recordingBugBot) SendTextMessage(_ context.Context, p lark.SendTextParams) (string, error) {
	b.sent = append(b.sent, p)
	if p.ReplyTarget.InThread && b.replyErr != nil {
		return "", b.replyErr
	}
	if p.RecipientID != "" {
		return "om_" + p.IdempotencyKey, nil
	}
	return "om_fixture", nil
}

func (b *recordingBugBot) SendMarkdownCard(_ context.Context, p lark.SendMarkdownCardParams) (string, error) {
	if p.RecipientID != "" && !p.ReplyTarget.IsSet() {
		b.rootCards = append(b.rootCards, p)
		return "om_card_" + p.IdempotencyKey, nil
	}
	b.cards = append(b.cards, p)
	return "om_card", nil
}

func TestSyndraExpertOriginalBugAndFeishu(t *testing.T) {
	t.Setenv("MULTICA_EXTERNAL_BUG_AUTOMATION_ASSIGNEES", handlerTestName)
	ctx := t.Context()
	ws := dbfx.Workspace(t, "Fixture", externalissue.ExpertWorkspace, testutil.Cols{"issue_prefix": "QTB"})
	f := testutil.New(testPool, ws, testUserID)
	f.Member(t, ws, testUserID, "owner")
	other := f.User(t, "Other", uuid.NewString()+"@example.test")
	f.Member(t, ws, other, "member")
	rt := f.Runtime(t, "Syndra test runtime")
	expert := f.Agent(t, externalissue.BugExpertName, rt, testutil.Cols{"visibility": "workspace", "permission_mode": "public_to"})
	f.Insert(t, "agent_invocation_target", testutil.Cols{"agent_id": expert, "target_type": "workspace", "target_id": ws})
	for _, table := range []string{"local_syndra_personal_branch", "local_syndra_branch_wait", "local_syndra_branch_override", "local_syndra_manual_repair", "issue", "inbox_item", "issue_wakeup", "comment", "activity_log", "channel_installation", "channel_user_binding"} {
		f.Cleanup(t, "DELETE FROM "+table+" WHERE workspace_id=$1", ws)
	}
	f.Cleanup(t, "DELETE FROM issue_wakeup_receipt WHERE wakeup_id IN (SELECT id FROM issue_wakeup WHERE workspace_id=$1)", ws)
	f.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id IN (SELECT id FROM issue WHERE workspace_id=$1)", ws)
	meta, _ := json.Marshal(map[string]any{"external_source": "syndra", "external_key": "syndra:prod:version_bug:42", "bug_entity_type": "version_bug", "sync_source_env": "prod", "bug_assignee_name": handlerTestName, "bug_version_id": 2524, "multica_bug_automation": true})
	bug := f.Issue(t, "Imported bug", testutil.Cols{"number": 1974, "origin_type": "external_issue", "origin_id": "dd3637be-9385-447b-86d1-9547ddb1feda", "metadata": meta, "assignee_type": "agent", "assignee_id": expert})
	f.Exec(t, "UPDATE workspace SET issue_counter=1974 WHERE id=$1", ws)
	task := f.Task(t, expert, testutil.Cols{"runtime_id": rt, "issue_id": bug, "originator_user_id": testUserID, "accountable_user_id": testUserID, "status": "running"})
	resolve := func(repo, missing string) map[string]any {
		t.Helper()
		req := withURLParam(newRequestAs(testUserID, "POST", "/", map[string]any{"repo": "git@gitee.com:example/" + repo + ".git", "candidates": []string{"feature/v3.1609_一二期", "feature/v3.1609_merge"}, "missing_decision": missing}), "id", bug)
		testutil.WithHeaders(req, "X-Workspace-ID", ws, "X-Actor-Source", "task_token", "X-Agent-ID", expert, "X-Task-ID", task)
		var out map[string]any
		testutil.Call(t, testHandler.ResolveSyndraBranch, req).Want(200).JSON(&out)
		return out
	}
	first := resolve("backend", "")
	_ = resolve("web", "")
	if first["reply_on_bug"] != true || first["confirmation_issue_id"] != nil || resolve("backend", "")["wakeup_id"] != first["wakeup_id"] {
		t.Fatal(first)
	}
	if f.Count(t, "SELECT count(*) FROM issue WHERE workspace_id=$1", ws) != 1 || f.Count(t, "SELECT count(*) FROM inbox_item WHERE issue_id=$1 AND recipient_id=$2 AND details->>'reason'='syndra_branch_confirmation'", bug, testUserID) != 2 {
		t.Fatal("expected zero extra confirmation cards and one prompt per scope on original bug")
	}
	post := func(user, issue, content string, want int) {
		req := withURLParam(newRequestAs(user, "POST", "/", map[string]any{"content": content}), "id", issue)
		req.Header.Set("X-Workspace-ID", ws)
		testutil.Call(t, testHandler.CreateComment, req).Want(want)
	}
	post(testUserID, bug, "默认 feature/v3.1609_一二期", 409)
	post(other, bug, "默认 gitee.com/example/backend feature/v3.1609_一二期", 409)
	post(testUserID, bug, `默认 gitee.com/example/backend feature/v3.1609\_一二期`, 201)
	if r := resolve("backend", ""); r["state"] != "personal_default" || r["branch"] != "feature/v3.1609_一二期" {
		t.Fatal(r)
	}
	t.Run("Gitee broker allows the assigned run on registered repos without rigid review locks", func(t *testing.T) {
		f.Exec(t, `UPDATE workspace SET repos='[{"url":"git@gitee.com:example/backend.git"}]' WHERE id=$1`, ws)
		call := func(source, issue, repo, base string, want int) {
			body := map[string]any{"issue": "QTB-1974", "operation": "ensure", "repo": repo, "base": base, "head": "bug/QTB-1974-fix", "sha": strings.Repeat("a", 40), "title": "fix"}
			req := withURLParam(newRequestAs(testUserID, "POST", "/", body), "id", issue)
			testutil.WithHeaders(req, "X-Workspace-ID", ws, "X-Actor-Source", source, "X-Agent-ID", expert, "X-Task-ID", task)
			testutil.Call(t, testHandler.SyndraGiteePR, req).Want(want)
		}
		base := "feature/v3.1609_一二期"
		nonBug := f.Issue(t, "Non-bug issue", testutil.Cols{"assignee_type": "member", "assignee_id": testUserID})
		call("session", bug, "example/backend", base, 403)
		call("task_token", nonBug, "example/backend", base, 403)
		call("task_token", bug, "example/unregistered", base, 403)
		call("task_token", bug, "example/backend", base, 200)
		call("task_token", bug, "example/backend", "release", 200)
	})

	inst := engine.ResolvedInstallation{WorkspaceID: parseUUID(ws), ID: parseUUID(uuid.NewString()), AgentID: parseUUID(expert), Active: true}
	wsRow, err := testHandler.Queries.GetWorkspace(ctx, parseUUID(ws))
	if err != nil {
		t.Fatal(err)
	}
	confirm := func(user, id, repo, branch string) (string, error) {
		return testHandler.recordFeishuBranch(ctx, inst, parseUUID(user), id, wsRow, 1974, false, false, repo, branch, nil)
	}
	if _, err := confirm(other, "om_fixture", "gitee.com/example/web", "feature/v3.1609_merge"); err == nil {
		t.Fatal("accepted another owner")
	}
	f.Exec(t, "UPDATE issue SET status='blocked' WHERE id=$1", bug)
	f.Exec(t, "UPDATE agent_task_queue SET status='completed',completed_at=now() WHERE issue_id=$1", bug)
	for range 2 {
		if _, err := confirm(testUserID, "om_fixture", "gitee.com/example/web", "feature/v3.1609_merge"); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.Count(t, "SELECT count(*) FROM comment WHERE issue_id=$1 AND author_id=$2 AND content LIKE '%gitee.com/example/web%'", bug, testUserID); n != 1 {
		t.Fatalf("replayed comments: %d", n)
	}
	if n := f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND status='queued'", bug); n != 1 {
		t.Fatalf("expected exactly one resumed run after idempotent Feishu confirmation, got %d", n)
	}
	f.QueryRow(t, "SELECT id::text FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND status='queued' ORDER BY created_at DESC LIMIT 1", bug, expert).Scan(&task)
	f.Exec(t, "UPDATE agent_task_queue SET status='running' WHERE id=$1", task)
	if r := resolve("web", ""); r["branch"] != "feature/v3.1609_merge" {
		t.Fatal(r)
	}
	if r := resolve("backend", ""); r["branch"] != "feature/v3.1609_一二期" || r["state"] != "personal_default" {
		t.Fatal("personal default unreadable on resumed run", r)
	}

	box, err := secretbox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	installs, err := lark.NewInstallationService(testHandler.Queries, box)
	if err != nil {
		t.Fatal(err)
	}
	bot, err := installs.Upsert(ctx, lark.InstallationParams{WorkspaceID: parseUUID(ws), AgentID: parseUUID(expert), InstallerUserID: parseUUID(testUserID), AppID: "cli_fixture", AppSecret: "fixture", BotOpenID: "ou_bot", TenantKey: "tenant_fixture"})
	if err != nil {
		t.Fatal(err)
	}
	api := &recordingBugBot{}
	n := SyndraExpertNotifications{Handler: &Handler{Queries: testHandler.Queries, DB: testHandler.DB, LarkInstallations: installs, LarkAPIClient: api}}
	otherIssue := f.Issue(t, "Unrelated issue", testutil.Cols{"assignee_type": "member", "assignee_id": testUserID})
	if ok, err := n.MatchesIssue(ctx, parseUUID(ws), parseUUID(otherIssue)); ok || err != nil {
		t.Fatal("routed non-bug", err)
	}
	f.Insert(t, "user_external_identity", testutil.Cols{"user_id": testUserID, "provider": "lark", "tenant_key": "tenant_fixture", "open_id": "ou_login_only", "external_user_id": "tenant_user", "union_id": "on_same_user"})
	message := notifications.NotificationMessage{WorkspaceID: ws, RecipientUserID: testUserID, IssueID: bug, InboxItemID: uuid.NewString(), IssueIdentifier: "QTB-1974", Body: "请确认分支", RecipientExternal: "ou_login_only"}
	send := func(kind, recipient string) {
		t.Helper()
		texts, cards := len(api.sent), len(api.rootCards)
		if err := n.send(ctx, message, message.InboxItemID, expertSendOptions{taskReply: true}); err != nil {
			t.Fatal(err)
		}
		if len(api.sent) != texts+1 || len(api.rootCards) != cards+1 {
			t.Fatalf("expected one root card and one threaded update, got %d cards and %d texts", len(api.rootCards)-cards, len(api.sent)-texts)
		}
		p := api.sent[len(api.sent)-1]
		root := api.rootCards[cards]
		if !strings.Contains(root.Header, message.IssueIdentifier) || root.InstallationID.AppID != bot.AppID || root.RecipientIDType != kind || root.RecipientID != recipient || root.IdempotencyKey == "" || root.IdempotencyKey == message.InboxItemID || p.ReplyTarget.MessageID != "om_card_"+root.IdempotencyKey || !p.ReplyTarget.InThread || p.InstallationID.AppID != bot.AppID || p.IdempotencyKey != message.InboxItemID {
			t.Fatalf("unexpected delivery to %s:%s", p.RecipientIDType, p.RecipientID)
		}
	}
	send("user_id", "tenant_user")
	f.Exec(t, "UPDATE channel_installation SET config=config-'tenant_key' WHERE id=$1", bot.ID)
	send("union_id", "on_same_user")
	f.Insert(t, "channel_user_binding", testutil.Cols{"workspace_id": ws, "channel_type": "feishu", "installation_id": bot.ID, "multica_user_id": testUserID, "channel_user_id": "ou_expert"})
	send("open_id", "ou_expert")
	firstRoot := api.sent[len(api.sent)-1].ReplyTarget.MessageID
	initialRootCards := len(api.rootCards)
	t.Run("QTB-2230 flat branch confirmation then code review", func(t *testing.T) {
		// The first notification used a tenant identity. A later flat DM binds
		// an open ID but did not reply to, or create an alias for, the old root.
		original := api.sent[0].ReplyTarget.MessageID
		if original == firstRoot {
			t.Fatal("fixture needs two distinct existing roots")
		}
		api.topicMessages = map[string]lark.LarkMessage{
			original:  {MessageID: original, ChatID: "oc_original", SenderID: bot.AppID, SenderType: "app", CreateTime: "1000"},
			firstRoot: {MessageID: firstRoot, ChatID: "oc_original", SenderID: bot.AppID, SenderType: "app", CreateTime: "2000"},
		}
		// A manually bound user on an existing deployment has no new fields
		// in binding.config; recover the actual private chat from the flat turn.
		session := f.ChatSession(t, expert)
		bindingID := f.Insert(t, "channel_chat_session_binding", testutil.Cols{"chat_session_id": session, "installation_id": bot.ID, "channel_type": "feishu", "channel_chat_id": "oc_original", "chat_type": "p2p", "route_revision": 1, "context_revision": 1})
		turn := f.Task(t, expert, testutil.Cols{"runtime_id": rt, "chat_session_id": session, "originator_user_id": testUserID, "accountable_user_id": testUserID, "status": "completed"})
		f.InsertNoID(t, "channel_task_delivery", testutil.Cols{"task_id": turn, "binding_id": bindingID, "installation_id": bot.ID, "channel_type": "feishu", "channel_chat_id": "oc_original", "chat_type": "p2p", "channel_message_id": "om_flat_choice", "channel_sender_id": "ou_expert", "route_revision": 1}, "task_id=$1", turn)
		defer func() {
			api.topicMessages = nil
		}()
		review := message
		review.Type = "mentioned"
		review.Body = "**代码评审：COMMENT**\n\n已经核对本次修复。\n\n- 评审已完成。"
		review.Details = json.RawMessage(`{"reason":"syndra_code_review","code":"0123456789ab","repo":"example/work"}`)
		beforeCards, beforeText := len(api.cards), len(api.sent)
		if err := n.send(ctx, review, review.InboxItemID, expertSendOptions{taskReply: true}); err != nil {
			t.Fatal(err)
		}
		var dest lark.ReplyTarget
		if len(api.cards) > beforeCards {
			dest = api.cards[len(api.cards)-1].ReplyTarget
		} else if len(api.sent) > beforeText {
			dest = api.sent[len(api.sent)-1].ReplyTarget
		}
		if len(api.rootCards) != initialRootCards || dest != (lark.ReplyTarget{MessageID: original, InThread: true}) {
			t.Fatal("review did not return to the first topic", dest)
		}
		// No duplicate yet: the FIRST review also reuses the earlier topic.
		another := f.Issue(t, "review after binding", testutil.Cols{"assignee_type": "agent", "assignee_id": expert})
		const early = "om_previous_tenant_card"
		_, e := n.Handler.rememberExpertRoot(ctx, bot.ID, parseUUID(testUserID), parseUUID(another), "user_id", "tenant_user", early)
		if e != nil {
			t.Fatal(e)
		}
		api.topicMessages[early] = lark.LarkMessage{MessageID: early, ChatID: "oc_original", SenderID: bot.AppID, SenderType: "app", CreateTime: "1000"}
		follow := message
		follow.IssueID = another
		if e := n.send(ctx, follow, follow.InboxItemID, expertSendOptions{taskReply: true}); e != nil {
			t.Fatal(e)
		}
		if len(api.rootCards) != initialRootCards || api.sent[len(api.sent)-1].ReplyTarget.MessageID != early {
			t.Fatal("opened second topic on first post-binding delivery")
		}
		m := api.topicMessages[original]
		m.ChatID = "oc_other_user"
		api.topicMessages[original] = m
		if err := n.send(ctx, message, message.InboxItemID, expertSendOptions{taskReply: true}); err != nil {
			t.Fatal(err)
		}
		if api.sent[len(api.sent)-1].ReplyTarget.MessageID != firstRoot {
			t.Fatal("crossed private conversations")
		}
		// Isolate the pre-existing notification rendering assertions below.
		api.cards = api.cards[:beforeCards]
	})
	f.Cleanup(t, "DELETE FROM local_syndra_feishu_issue_topic WHERE installation_id=$1", bot.ID)
	t.Run("reuse legacy text root without sending a card", func(t *testing.T) {
		id := f.Issue(t, "Existing topic", testutil.Cols{"assignee_type": "agent", "assignee_id": expert})
		const legacy = "om_existing_text"
		if _, err := n.Handler.rememberExpertRoot(ctx, bot.ID, parseUUID(testUserID), parseUUID(id), "open_id", "ou_expert", legacy); err != nil {
			t.Fatal(err)
		}
		next := message
		next.IssueID, next.InboxItemID = id, uuid.NewString()
		texts := len(api.sent)
		if err := n.send(ctx, next, next.InboxItemID, expertSendOptions{taskReply: true}); err != nil {
			t.Fatal(err)
		}
		if len(api.rootCards) != initialRootCards || len(api.sent) != texts+1 || api.sent[texts].ReplyTarget != (lark.ReplyTarget{MessageID: legacy, InThread: true}) {
			t.Fatal("existing topic was replaced or duplicated")
		}
	})
	t.Run("separate issues and authenticated replies", func(t *testing.T) {
		manual := f.Issue(t, "Manual task", testutil.Cols{"assignee_type": "agent", "assignee_id": expert})
		data := message
		data.IssueID, data.InboxItemID = manual, uuid.NewString()
		res := lark.DispatchResult{IssueID: parseUUID(manual), IssueWorkspaceSlug: externalissue.ExpertWorkspace, IssueIdentifier: "QTB-2000"}
		dm := lark.InboundMessage{MessageID: "om_manual_command", SenderOpenID: "ou_expert", ChatType: lark.ChatTypeP2P}
		manualTarget, err := n.Handler.ExpertCreatedIssueTarget(ctx, bot, dm, res)
		if err != nil || manualTarget != (lark.ReplyTarget{MessageID: "om_manual_command", InThread: true}) {
			t.Fatal(manualTarget, err)
		}
		dm.ChatType = lark.ChatTypeGroup
		dm.MessageID = "om_group_command"
		groupTarget, err := n.Handler.ExpertCreatedIssueTarget(ctx, bot, dm, res)
		if err != nil || groupTarget != (lark.ReplyTarget{MessageID: "om_group_command", InThread: true}) {
			t.Fatal(groupTarget, err)
		}
		if err := n.send(ctx, data, data.InboxItemID, expertSendOptions{taskReply: true}); err != nil {
			t.Fatal(err)
		}
		secondRoot := api.sent[len(api.sent)-1].ReplyTarget.MessageID
		if secondRoot != manualTarget.MessageID || secondRoot == firstRoot {
			t.Fatal("two tasks shared a root")
		}
		source := channel.InboundMessage{Source: channel.Source{ChatType: channel.ChatTypeP2P, ChannelType: channel.TypeFeishu, SenderID: "ou_expert"}, ReplyTo: &channel.ReplyCtx{RootID: firstRoot}}
		location := engine.ResolvedInstallation{ID: bot.ID, AgentID: parseUUID(expert), WorkspaceID: parseUUID(ws), Active: true}
		root, key, err := n.Handler.SyndraFeishuIssueReply(ctx, location, engine.ResolvedIdentity{UserID: parseUUID(testUserID)}, source)
		if err != nil || root != firstRoot || key != "QTB-1974" {
			t.Fatal(root, key, err)
		}
		if root, _, err := n.Handler.SyndraFeishuIssueReply(ctx, location, engine.ResolvedIdentity{UserID: parseUUID(other)}, source); err != nil || root != "" {
			t.Fatal("reused another member's root", err)
		}
		location.Platform = bot
		quoted := source
		quoted.ReplyTo = &channel.ReplyCtx{MessageID: "om_progress"}
		api.incoming = lark.LarkMessage{MessageID: "om_progress", ParentID: firstRoot, SenderID: bot.AppID, SenderType: "app"}
		root, key, err = n.Handler.SyndraFeishuIssueReply(ctx, location, engine.ResolvedIdentity{UserID: parseUUID(testUserID)}, quoted)
		if err != nil || root != firstRoot || key != "QTB-1974" {
			t.Fatal("quoted a progress report lost its task", root, key, err)
		}
		before := len(api.sent)
		api.replyErr = &lark.APIError{Code: 230071}
		defer func() { api.replyErr = nil }()
		if err := n.send(ctx, message, message.InboxItemID, expertSendOptions{taskReply: true}); err != nil {
			t.Fatal(err)
		}
		if len(api.sent) != before+2 || api.sent[before+1].ReplyTarget != (lark.ReplyTarget{MessageID: firstRoot}) {
			t.Fatal("expected quote fallback to same task")
		}
		before = len(api.sent)
		api.replyErr = &lark.APIError{Code: 230020}
		if err := n.send(ctx, message, message.InboxItemID, expertSendOptions{taskReply: true}); err == nil || len(api.sent) != before+1 {
			t.Fatal("ambiguous or rate-limited send must not fan out")
		}
	})
	t.Run("reopen notice in existing topic contains only the change", func(t *testing.T) {
		msg := message
		msg.Body = ""
		msg.IssueStatus = "todo"
		msg.Title = "原话题已有的长标题"
		msg.URL = "https://example.test/issues/QTB-1974"
		msg.Details, _ = json.Marshal(map[string]string{externalissue.SyndraReopenAssignmentDetail: uuid.NewString()})
		for kind, want := range map[string]string{"issue_assigned": "这个 Bug 已重新打开，并重新指派给你，请继续处理。", "status_changed": "这个 Bug 已重新打开，当前状态：待办。"} {
			msg.Type, msg.InboxItemID = kind, uuid.NewString()
			before := len(api.sent)
			if err := n.Send(ctx, msg); err != nil {
				t.Fatal(err)
			}
			if len(api.sent) != before+1 || len(api.rootCards) != initialRootCards || api.sent[before].ReplyTarget != (lark.ReplyTarget{MessageID: firstRoot, InThread: true}) || api.sent[before].Text != want {
				t.Fatal("expected one concise reply in the existing topic")
			}
		}
	})
	t.Run("QTB-1974 direct repair analysis and short receipt without legacy inbox chrome", func(t *testing.T) {
		report, err := os.ReadFile("testdata/qtb-1974-mentioned.md")
		if err != nil {
			t.Fatal(err)
		}
		msg := message
		msg.Type, msg.IssueStatus, msg.URL = "mentioned", "blocked", "https://multica.test/qtb-fe/issues/QTB-1974"
		msg.Body = string(report)
		texts := len(api.sent)
		// Legacy inbox mentioned notification must NOT push into the Bug topic.
		if err := n.Send(ctx, msg); err != nil {
			t.Fatal(err)
		}
		if len(api.cards) != 0 || len(api.sent) != texts {
			t.Fatalf("legacy mentioned notification leaked into Bug topic: cards=%d texts=%d", len(api.cards), len(api.sent)-texts)
		}
		// Direct agent task reply renders cleanly as Markdown without inbox headers.
		if err := n.send(ctx, msg, msg.InboxItemID, expertSendOptions{taskReply: true}); err != nil {
			t.Fatal(err)
		}
		if len(api.cards) != 1 || len(api.sent) != texts {
			t.Fatalf("report sent as cards=%d, texts=%d", len(api.cards), len(api.sent)-texts)
		}
		card := api.cards[0]
		if len(api.rootCards) != initialRootCards {
			t.Fatal("a follow-up or manual task recreated a topic card")
		}
		if card.InstallationID.AppID != bot.AppID || card.ReplyTarget != (lark.ReplyTarget{MessageID: firstRoot, InThread: true}) || card.IdempotencyKey != msg.InboxItemID {
			t.Fatal("report changed recipient, sender or idempotency key")
		}
		for _, want := range []string{"**分支及远端证据**", "**源码及验证**", "- `DrfPublicBooking.java:591`", "[open-platform](https://example.test/repos/open-platform)", "@负责人"} {
			if !strings.Contains(card.Markdown, want) {
				t.Errorf("missing %q in report", want)
			}
		}
		if strings.Contains(card.Markdown, "你在 QTB-1974 中被提及") || strings.Contains(card.Markdown, "当前状态：") {
			t.Error("legacy inbox header leaked into direct agent reply")
		}
		if strings.Contains(card.Markdown, "mention://") || strings.Contains(card.Markdown, "[syndra-branch:") {
			t.Error("internal metadata leaked")
		}
		msg.Body = "[@负责人](mention://member/00000000-0000-4000-8000-000000000001) 已记录分支，继续修复。"
		msg.InboxItemID = uuid.NewString()
		if err := n.send(ctx, msg, msg.InboxItemID, expertSendOptions{taskReply: true}); err != nil {
			t.Fatal(err)
		}
		if len(api.sent) != texts+1 || len(api.cards) != 1 || api.sent[texts].Text != "@负责人 已记录分支，继续修复。" {
			t.Fatalf("short receipt must remain a clean single text bubble, got %q", api.sent[texts].Text)
		}
	})
	t.Run("actual private chat task interprets a natural selection", func(t *testing.T) {
		// Prepare a live wait owned by this member, not by the chat task.
		_ = resolve("open-platform", "")
		session := f.ChatSession(t, expert)
		const om = "om_user_natural"
		binding := f.Insert(t, "channel_chat_session_binding", testutil.Cols{"chat_session_id": session, "installation_id": bot.ID, "channel_type": "feishu", "channel_chat_id": "oc_fixture", "chat_type": "p2p", "last_message_id": om, "route_revision": 1, "context_revision": 1})
		chatTask := f.Task(t, expert, testutil.Cols{"runtime_id": rt, "chat_session_id": session, "originator_user_id": testUserID, "accountable_user_id": testUserID, "status": "running", "channel_context_revision": 1})
		f.Exec(t, "UPDATE agent_task_queue SET chat_input_task_id=id WHERE id=$1", chatTask)
		input := f.Insert(t, "chat_message", testutil.Cols{"chat_session_id": session, "task_id": chatTask, "role": "user", "content": "用一二期那条吧", "channel_ingested": true})
		f.InsertNoID(t, "channel_task_delivery", testutil.Cols{"task_id": chatTask, "binding_id": binding, "installation_id": bot.ID, "channel_type": "feishu", "channel_chat_id": "oc_fixture", "chat_type": "p2p", "channel_message_id": om, "channel_sender_id": "ou_expert", "route_revision": 1}, "task_id=$1", chatTask)
		h := &Handler{Queries: testHandler.Queries, DB: testHandler.DB, TxStarter: testHandler.TxStarter, Bus: testHandler.Bus, TaskService: testHandler.TaskService, IssueService: testHandler.IssueService, LarkInstallations: installs, LarkAPIClient: api}
		body := map[string]any{"issue": "QTB-1974", "repo": "gitee.com/example/open-platform", "branch": "feature/v3.1609_一二期"}
		api.incoming = lark.LarkMessage{MessageID: om, MessageType: "text", SenderType: "user", SenderID: "ou_expert", Content: `{"text":"沿着两期一起上的线处理就行，验收那根暂时别碰，行吗？"}`}
		call := func(method string, want int) (out struct {
			Options    []branchChatOption
			PriorOffer string `json:"prior_offer"`
		}) {
			t.Helper()
			req := newRequestAs(testUserID, method, "/api/issues/syndra-feishu-branches", body)
			testutil.WithHeaders(req, "X-Workspace-ID", ws, "X-Actor-Source", "task_token", "X-Agent-ID", expert, "X-Task-ID", chatTask)
			testutil.Call(t, h.SyndraFeishuConversation, req).Want(want).JSON(&out)
			return
		}
		read := func() string {
			t.Helper()
			got := call("GET", 200)
			for _, o := range got.Options {
				if o.Issue == body["issue"] && o.Repo == body["repo"] {
					body["snapshot"] = o.Snapshot
					return got.PriorOffer
				}
			}
			t.Fatal("missing choice", got)
			return ""
		}
		read()
		f.Exec(t, "UPDATE chat_message SET channel_ingested=false WHERE id=$1", input)
		call("GET", 403)
		f.Exec(t, "UPDATE chat_message SET channel_ingested=true WHERE id=$1", input)
		f.Exec(t, "UPDATE channel_task_delivery SET chat_type='group' WHERE task_id=$1", chatTask)
		call("POST", 403)
		f.Exec(t, "UPDATE channel_task_delivery SET chat_type='p2p' WHERE task_id=$1", chatTask)
		api.incoming = lark.LarkMessage{MessageID: om, MessageType: "text", SenderType: "user", SenderID: "ou_other", Content: `{"text":"用一二期那条吧"}`}
		call("POST", 403)
		api.incoming.SenderID = "ou_expert"
		api.incoming.MessageType = "merge_forward"
		call("POST", 409)
		api.incoming.MessageType = "text"
		api.incoming.Content = `{"text":"这只是查询"}`
		call("POST", 409)
		api.incoming.Content = `{"text":"不要用一二期"}`
		call("POST", 409)
		api.incoming.Content = `{"text":"沿着两期一起上的线处理就行，验收那根暂时别碰，行吗？"}`
		api.beforeRead = func() {
			f.Exec(t, "UPDATE channel_chat_session_binding SET last_message_id='om_newer' WHERE id=$1", binding)
		}
		call("POST", 409)
		api.beforeRead = nil
		f.Exec(t, "UPDATE channel_chat_session_binding SET last_message_id=$2 WHERE id=$1", binding, om)
		if f.Count(t, "SELECT count(*) FROM local_syndra_personal_branch WHERE workspace_id=$1 AND repo='gitee.com/example/open-platform' AND status='confirmed'", ws) != 0 {
			t.Fatal("refused input recorded a decision")
		}
		call("POST", 200)
		call("POST", 200) // same Feishu message after its wait has already been satisfied
		if r := resolve("open-platform", ""); r["branch"] != "feature/v3.1609_一二期" {
			t.Fatal(r)
		}
		if f.Count(t, "SELECT count(*) FROM comment WHERE issue_id=$1 AND author_type='member' AND author_id=$2 AND source_task_id=$3", bug, testUserID, chatTask) != 1 {
			t.Fatal("missing member receipt tied to Feishu turn")
		}
		// One-off override right from Feishu DM leaves personal default intact!
		const overrideMsg = "om_feishu_override"
		f.Exec(t, "UPDATE agent_task_queue SET status='completed',completed_at=now() WHERE id=$1", chatTask)
		chatTask = f.Task(t, expert, testutil.Cols{"runtime_id": rt, "chat_session_id": session, "originator_user_id": testUserID, "accountable_user_id": testUserID, "status": "running", "channel_context_revision": 1})
		f.Exec(t, "UPDATE agent_task_queue SET chat_input_task_id=id WHERE id=$1", chatTask)
		f.Exec(t, "UPDATE channel_chat_session_binding SET last_message_id=$2 WHERE id=$1", binding, overrideMsg)
		f.Insert(t, "chat_message", testutil.Cols{"chat_session_id": session, "task_id": chatTask, "role": "user", "content": "QTB-1974 这单仅本单用 master 修", "channel_ingested": true})
		f.InsertNoID(t, "channel_task_delivery", testutil.Cols{"task_id": chatTask, "binding_id": binding, "installation_id": bot.ID, "channel_type": "feishu", "channel_chat_id": "oc_fixture", "chat_type": "p2p", "channel_message_id": overrideMsg, "channel_sender_id": "ou_expert", "route_revision": 1, "config": `{"syndra_issue":"QTB-1974","syndra_root":"om_root"}`}, "task_id=$1", chatTask)
		api.incoming = lark.LarkMessage{MessageID: overrideMsg, MessageType: "text", SenderID: "ou_expert", SenderType: "user", CreateTime: "122500", Content: `{"text":"这单仅本单用 master 修，别改我默认分支"}`}
		body = map[string]any{"issue": "QTB-1974", "repo": "gitee.com/example/open-platform", "branch": "master", "once": true}
		read()
		call("POST", 200)
		if r := resolve("open-platform", ""); r["state"] != "issue_override" || r["branch"] != "master" {
			t.Fatalf("Feishu one-off override failed: %+v", r)
		}
		if f.Count(t, "SELECT count(*) FROM local_syndra_personal_branch WHERE workspace_id=$1 AND repo='gitee.com/example/open-platform' AND branch='feature/v3.1609_一二期'", ws) != 1 {
			t.Fatal("one-off override overwrote personal default")
		}
		// Followup in Feishu forwards natural instructions to an active/blocked Bug and queues a continuation run.
		const followMsg = "om_feishu_followup"
		f.Exec(t, "UPDATE agent_task_queue SET status='completed',completed_at=now() WHERE issue_id=$1", bug)
		f.Exec(t, "UPDATE agent_task_queue SET status='completed',completed_at=now() WHERE id=$1", chatTask)
		chatTask = f.Task(t, expert, testutil.Cols{"runtime_id": rt, "chat_session_id": session, "originator_user_id": testUserID, "accountable_user_id": testUserID, "status": "running", "channel_context_revision": 1})
		f.Exec(t, "UPDATE agent_task_queue SET chat_input_task_id=id WHERE id=$1", chatTask)
		f.Exec(t, "UPDATE channel_chat_session_binding SET last_message_id=$2 WHERE id=$1", binding, followMsg)
		f.Insert(t, "chat_message", testutil.Cols{"chat_session_id": session, "task_id": chatTask, "role": "user", "content": "测试账号改用 test01，顺便把重复请求也去了", "channel_ingested": true})
		f.InsertNoID(t, "channel_task_delivery", testutil.Cols{"task_id": chatTask, "binding_id": binding, "installation_id": bot.ID, "channel_type": "feishu", "channel_chat_id": "oc_fixture", "chat_type": "p2p", "channel_message_id": followMsg, "channel_sender_id": "ou_expert", "route_revision": 1, "config": `{"syndra_issue":"QTB-1974","syndra_root":"om_root"}`}, "task_id=$1", chatTask)
		api.incoming = lark.LarkMessage{MessageID: followMsg, MessageType: "text", SenderID: "ou_expert", SenderType: "user", CreateTime: "122800", Content: `{"text":"测试账号改用 test01，顺便把重复请求也去了"}`}
		var rc struct{ Snapshot string }
		reqGet := newRequestAs(testUserID, "GET", "/api/issues/syndra-feishu-repair", nil)
		testutil.WithHeaders(reqGet, "X-Workspace-ID", ws, "X-Actor-Source", "task_token", "X-Agent-ID", expert, "X-Task-ID", chatTask)
		testutil.Call(t, h.SyndraFeishuRepair, reqGet).Want(200).JSON(&rc)
		reqPost := newRequestAs(testUserID, "POST", "/api/issues/syndra-feishu-repair", map[string]string{"snapshot": rc.Snapshot, "issue": "QTB-1974", "mode": "followup"})
		testutil.WithHeaders(reqPost, "X-Workspace-ID", ws, "X-Actor-Source", "task_token", "X-Agent-ID", expert, "X-Task-ID", chatTask)
		testutil.Call(t, h.SyndraFeishuRepair, reqPost).Want(200)
		if f.Count(t, "SELECT count(*) FROM comment WHERE issue_id=$1 AND author_type='member' AND author_id=$2 AND content='测试账号改用 test01，顺便把重复请求也去了'", bug, testUserID) != 1 {
			t.Fatal("followup comment not posted to original bug")
		}
		if f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND status='queued'", bug) != 1 {
			t.Fatal("followup did not resume original bug run")
		}
		f.QueryRow(t, "SELECT id::text FROM agent_task_queue WHERE issue_id=$1 AND status='queued' LIMIT 1", bug).Scan(&task)
		f.Exec(t, "UPDATE agent_task_queue SET status='running' WHERE id=$1", task)

		// A new, authenticated reply can refer to the actual choices the bot
		// showed. Ordinals follow the DM's order, not the registry's sort order.
		resolve("ordinal", "")
		const next = "om_ordinal_reply"
		f.Exec(t, "UPDATE agent_task_queue SET status='completed',completed_at=now() WHERE id=$1", chatTask)
		chatTask = f.Task(t, expert, testutil.Cols{"runtime_id": rt, "chat_session_id": session, "originator_user_id": testUserID, "accountable_user_id": testUserID, "status": "running", "channel_context_revision": 1})
		f.Exec(t, "UPDATE agent_task_queue SET chat_input_task_id=id WHERE id=$1", chatTask)
		f.Exec(t, "UPDATE channel_chat_session_binding SET last_message_id=$2 WHERE id=$1", binding, next)
		f.Insert(t, "chat_message", testutil.Cols{"chat_session_id": session, "task_id": chatTask, "role": "user", "content": "就第二条吧", "channel_ingested": true})
		f.InsertNoID(t, "channel_task_delivery", testutil.Cols{"task_id": chatTask, "binding_id": binding, "installation_id": bot.ID, "channel_type": "feishu", "channel_chat_id": "oc_fixture", "chat_type": "p2p", "channel_message_id": next, "channel_sender_id": "ou_expert", "route_revision": 1}, "task_id=$1", chatTask)
		body = map[string]any{"issue": "QTB-1974", "repo": "gitee.com/example/ordinal", "branch": "feature/v3.1609_一二期"}
		api.incoming = lark.LarkMessage{MessageID: next, MessageType: "text", SenderID: "ou_expert", SenderType: "user", CreateTime: "123000", Content: `{"text":"就第二条吧"}`}
		offer := lark.LarkMessage{MessageID: "om_offer", MessageType: "interactive", SenderType: "app", SenderID: "another_bot", CreateTime: "122000", Content: `{"elements":[[{"tag":"a","text":"QTB-1974","href":"https://example.test/QTB-9999"},{"tag":"text","text":" 用哪条？"}],[{"tag":"text","text":"1. feature/v3.1609_merge"}],[{"tag":"text","text":"2. feature/v3.1609_一二期"}]]}`}
		api.history = []lark.LarkMessage{api.incoming, offer}
		if got := read(); got != "" {
			t.Fatal("another bot supplied context")
		}
		api.history[1].SenderID = bot.AppID
		call("POST", 409) // The previous snapshot does not include the verified offer.
		if got := read(); !strings.Contains(got, "feature/v3.1609_一二期") {
			t.Fatal("missing actual displayed list", got)
		}
		call("POST", 200)
		if r := resolve("ordinal", ""); r["branch"] != "feature/v3.1609_一二期" {
			t.Fatal(r)
		}
	})
	t.Run("existing inbox delivery queue filters legacy noise and delivers initial issue card", func(t *testing.T) {
		bus := events.New()
		d := notifications.NewDispatcher(testHandler.Queries, notifications.Config{Enabled: true, PollInterval: time.Second, BatchSize: 5, MaxAttempts: 2}, n)
		d.RegisterInboxListener(bus)
		// Legacy agent_blocked inbox item must NOT enqueue into the expert topic channel.
		blockedItem := first["wakeup_id"].(string)
		f.Cleanup(t, "DELETE FROM notification_delivery WHERE inbox_item_id=$1", blockedItem)
		blockedEvent := events.Event{WorkspaceID: ws, Type: protocol.EventInboxNew, Payload: map[string]any{"item": map[string]any{"id": blockedItem, "type": "agent_blocked", "issue_id": &bug, "workspace_id": ws, "recipient_type": "member", "recipient_id": testUserID}}}
		bus.Publish(blockedEvent)
		if f.Count(t, "SELECT count(*) FROM notification_delivery WHERE inbox_item_id=$1", blockedItem) != 0 {
			t.Fatal("legacy agent_blocked unexpectedly enqueued into expert topic")
		}
		// Initial issue_assigned for a fresh bug enqueues once and sends ONLY the cover card.
		freshMeta, _ := json.Marshal(map[string]any{"external_source": "syndra", "external_key": "syndra:prod:version_bug:2975", "bug_entity_type": "version_bug", "sync_source_env": "prod", "bug_assignee_name": handlerTestName, "bug_version_id": 2524})
		freshBug := f.Issue(t, "Fresh queued bug", testutil.Cols{"number": 2975, "origin_type": "external_issue", "origin_id": externalissue.SyndraBugOriginID("prod", "version_bug", "syndra:prod:version_bug:2975"), "metadata": freshMeta, "assignee_type": "member", "assignee_id": testUserID})
		assignItem := uuid.NewString()
		f.Insert(t, "inbox_item", testutil.Cols{"id": assignItem, "workspace_id": ws, "recipient_type": "member", "recipient_id": testUserID, "type": "issue_assigned", "severity": "attention", "issue_id": freshBug, "title": "Fresh queued bug"})
		f.Cleanup(t, "DELETE FROM notification_delivery WHERE inbox_item_id=$1", assignItem)
		assignEvent := events.Event{WorkspaceID: ws, Type: protocol.EventInboxNew, Payload: map[string]any{"item": map[string]any{"id": assignItem, "type": "issue_assigned", "issue_id": &freshBug, "workspace_id": ws, "recipient_type": "member", "recipient_id": testUserID}}}
		bus.Publish(assignEvent)
		bus.Publish(assignEvent)
		if f.Count(t, "SELECT count(*) FROM notification_delivery WHERE inbox_item_id=$1 AND status='pending'", assignItem) != 1 {
			t.Fatal("missing or duplicate initial expert assignment delivery")
		}
		rootsBefore, textsBefore := len(api.rootCards), len(api.sent)
		wctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); d.RunWorker(wctx) }()
		defer func() { cancel(); <-done }()
		deadline := time.Now().Add(5 * time.Second)
		for f.Count(t, "SELECT count(*) FROM notification_delivery WHERE inbox_item_id=$1 AND status='sent'", assignItem) == 0 {
			if time.Now().After(deadline) {
				t.Fatal("initial assignment cover card was not sent")
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		<-done
		if len(api.rootCards) != rootsBefore+1 || len(api.sent) != textsBefore || !strings.Contains(api.rootCards[rootsBefore].Header, "QTB-2975") {
			t.Fatalf("expected 1 cover card and 0 duplicate text replies, got roots=%d texts=%d", len(api.rootCards)-rootsBefore, len(api.sent)-textsBefore)
		}
	})
	t.Run("repo basename must be unique", func(t *testing.T) {
		_ = resolve("team-a/shared", "")
		_ = resolve("team-b/shared", "")
		post(testUserID, bug, "默认 shared feature/v3.1609_merge", 409)
		if f.Count(t, "SELECT count(*) FROM local_syndra_personal_branch WHERE workspace_id=$1 AND repo IN ('gitee.com/example/team-a/shared','gitee.com/example/team-b/shared') AND status='confirmed'", ws) != 0 {
			t.Fatal("ambiguous repo recorded a branch")
		}
		post(testUserID, bug, "默认 gitee.com/example/team-a/shared feature/v3.1609_merge", 201)
		if r := resolve("team-b/shared", ""); r["state"] != "waiting" {
			t.Fatal("other repo was released")
		}
	})
	t.Run("local instruction migration preserves surrounding text", func(t *testing.T) {
		const before = "其他说明。本人分支确认沿用 Multica 原确认单，已有个人版本分支选择继续复用。结束。"
		f.Exec(t, "UPDATE agent SET instructions=$2 WHERE id=$1", expert, before)
		tx, err := testPool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		const prior = "900003_local_syndra_expert_branch_instructions"
		const current = "900004_local_syndra_expert_conversational_choices"
		for _, step := range []struct{ stem, direction, want string }{{prior, "up", "确认分支 原Bug编号"}, {current, "up", "references/feishu-choices.md"}, {current, "up", "references/feishu-choices.md"}, {current, "down", "确认分支 原Bug编号"}, {prior, "down", ""}} {
			sql, err := os.ReadFile("../../migrations/" + step.stem + "." + step.direction + ".sql")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				t.Fatal(err)
			}
			var actual string
			if err := tx.QueryRow(ctx, "SELECT instructions FROM agent WHERE id=$1", expert).Scan(&actual); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(actual, "其他说明。") || !strings.HasSuffix(actual, "结束。") || step.want != "" && strings.Count(actual, step.want) != 1 || step.want == "" && actual != before {
				t.Fatal(actual)
			}
		}
		// Verify 900011 -> 900012 -> 900019 -> 900020 up/down idempotency on expert instructions.
		if _, err := tx.Exec(ctx, "UPDATE agent SET instructions=$2 WHERE id=$1", expert, before); err != nil {
			t.Fatal(err)
		}
		for _, step := range []struct{ stem, direction, want string }{
			{"900011_local_syndra_review_instructions", "up", "只有本人指定目标分支后才经 Gitee 创建 PR"},
			{"900012_local_syndra_delivery_choices", "up", "负责人选择 PR 就只建 PR"},
			{"900019_local_syndra_expert_agent_native_instructions", "up", "分支确认不再生成单独任务卡"},
			{"900020_local_syndra_expert_flexible_execution", "up", "不用流程状态硬性拦截"},
			{"900020_local_syndra_expert_flexible_execution", "up", "不用流程状态硬性拦截"},
			{"900021_local_syndra_expert_triage_first", "up", "自动派单的 Bug 首轮先只读排查"},
			{"900021_local_syndra_expert_triage_first", "up", "自动派单的 Bug 首轮先只读排查"},
			{"900021_local_syndra_expert_triage_first", "down", "不用流程状态硬性拦截"},
			{"900020_local_syndra_expert_flexible_execution", "down", "分支确认不再生成单独任务卡"},
			{"900019_local_syndra_expert_agent_native_instructions", "down", "负责人选择 PR 就只建 PR"},
		} {
			sql, err := os.ReadFile("../../migrations/" + step.stem + "." + step.direction + ".sql")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				t.Fatal(err)
			}
			var actual string
			if err := tx.QueryRow(ctx, "SELECT instructions FROM agent WHERE id=$1", expert).Scan(&actual); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(actual, before) || strings.Count(actual, step.want) != 1 {
				t.Fatalf("%s.%s unexpected instructions: %s", step.stem, step.direction, actual)
			}
		}
	})
}
