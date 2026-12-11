package handler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/integrations/lark"
	"github.com/multica-ai/multica/server/internal/notifications"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type syncRecordingBugBot struct {
	lark.APIClient
	mu        sync.Mutex
	sent      []lark.SendTextParams
	rootCards []lark.SendMarkdownCardParams
	failOnce  bool
	failed    bool
}

func (b *syncRecordingBugBot) SendTextMessage(_ context.Context, p lark.SendTextParams) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failOnce && !b.failed {
		b.failed = true
		return "", errors.New("temporary feishu timeout")
	}
	b.sent = append(b.sent, p)
	return "om_closure_" + p.IdempotencyKey, nil
}

func (b *syncRecordingBugBot) SendMarkdownCard(_ context.Context, p lark.SendMarkdownCardParams) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rootCards = append(b.rootCards, p)
	return "om_card_" + p.IdempotencyKey, nil
}

func (b *syncRecordingBugBot) GetMessage(_ context.Context, _ lark.InstallationCredentials, id string) ([]lark.LarkMessage, error) {
	return []lark.LarkMessage{{
		MessageID:  id,
		SenderType: "app",
		SenderID:   "ou_bot",
		CreateTime: "1000",
	}}, nil
}

func (b *syncRecordingBugBot) snapshot() ([]lark.SendTextParams, []lark.SendMarkdownCardParams) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := append([]lark.SendTextParams(nil), b.sent...)
	r := append([]lark.SendMarkdownCardParams(nil), b.rootCards...)
	return s, r
}

func (b *syncRecordingBugBot) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = nil
	b.rootCards = nil
	b.failOnce = false
	b.failed = false
}

func TestSyndraIssueClosureFeishuTopicNotifications(t *testing.T) {
	ctx := t.Context()
	ws := dbfx.Workspace(t, "Expert closures", externalissue.ExpertWorkspace, testutil.Cols{"issue_prefix": "QTB"})
	f := testutil.New(testPool, ws, testUserID)
	f.Member(t, ws, testUserID, "owner")
	other := f.User(t, "Second Dev", uuid.NewString()+"@example.test")
	f.Member(t, ws, other, "member")
	rt := f.Runtime(t, "closure runtime")
	expert := f.Agent(t, externalissue.BugExpertName, rt, testutil.Cols{"visibility": "workspace", "permission_mode": "public_to"})
	f.Insert(t, "agent_invocation_target", testutil.Cols{"agent_id": expert, "target_id": ws, "target_type": "workspace"})
	for _, table := range []string{"issue", "inbox_item", "channel_installation", "channel_user_binding", "notification_preference", "local_syndra_bug_completion"} {
		f.Cleanup(t, "DELETE FROM "+table+" WHERE workspace_id=$1", ws)
	}
	f.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id IN (SELECT id FROM issue WHERE workspace_id=$1)", ws)
	box, err := secretbox.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	installs, err := lark.NewInstallationService(testHandler.Queries, box)
	if err != nil {
		t.Fatal(err)
	}
	bot, err := installs.Upsert(ctx, lark.InstallationParams{
		WorkspaceID: parseUUID(ws), AgentID: parseUUID(expert), InstallerUserID: parseUUID(testUserID),
		AppID: "cli_" + uuid.NewString(), AppSecret: "test", BotOpenID: "ou_bot", TenantKey: "tenant_closure",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.Insert(t, "channel_user_binding", testutil.Cols{"workspace_id": ws, "channel_type": "feishu", "installation_id": bot.ID, "multica_user_id": testUserID, "channel_user_id": "ou_dev_a"})
	f.Insert(t, "channel_user_binding", testutil.Cols{"workspace_id": ws, "channel_type": "feishu", "installation_id": bot.ID, "multica_user_id": other, "channel_user_id": "ou_dev_b"})
	f.Cleanup(t, "DELETE FROM local_syndra_feishu_issue_topic WHERE installation_id=$1", bot.ID)

	api := &syncRecordingBugBot{}
	bus := events.New()
	c := SyndraExpertNotifications{Handler: &Handler{DB: testPool, Queries: testHandler.Queries, LarkInstallations: installs, LarkAPIClient: api}}
	cfg := notifications.Config{AppURL: "https://multica.test", Enabled: true}
	tasks := service.NewTaskService(testHandler.Queries, testPool, nil, bus)
	importer := externalissue.Importer{
		Queries: testHandler.Queries, Bus: bus,
		IssueService: service.NewIssueService(testHandler.Queries, testPool, bus, analytics.NoopClient{}, tasks),
		Config:       externalissue.Config{WebhookToken: "test", BugWorkspaceID: ws},
	}

	workerCtx, stop := context.WithCancel(ctx)
	workerDone := c.StartIssueClosures(workerCtx, bus, cfg)
	defer func() { stop(); <-workerDone }()

	waitSent := func(want int) []lark.SendTextParams {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			sent, _ := api.snapshot()
			if len(sent) >= want {
				return sent
			}
			time.Sleep(10 * time.Millisecond)
		}
		sent, _ := api.snapshot()
		t.Fatalf("timed out waiting for %d messages, got %d: %+v", want, len(sent), sent)
		return nil
	}

	syncBug := func(bugID int64, ownerName, status, at string) db.Issue {
		t.Helper()
		res, e := importer.ImportBugSync(ctx, externalissue.BugSyncRequest{
			Payload: externalissue.BugSyncPayload{
				Source: "syndra", SourceEnv: "prod",
				Items: []externalissue.BugSyncItem{{
					BugID: bugID, Title: "关闭提醒测试", Status: status, EntityType: "version_bug",
					VersionID: 88, UpdatedAt: at, Assignee: externalissue.BugSyncPerson{Name: &ownerName},
				}},
			},
		})
		if e != nil {
			t.Fatal(e)
		}
		return res.Items[0].Issue
	}

	t.Run("Multica done then Syndra resolved echo then Syndra closed then duplicate replay", func(t *testing.T) {
		api.reset()
		bug := syncBug(3001, handlerTestName, "active", "2026-12-11T10:00:00+08:00")
		// Seed BOTH user_id and open_id topic alias rows for the same member to verify dedup.
		f.InsertNoID(t, "local_syndra_feishu_issue_topic", testutil.Cols{"installation_id": bot.ID, "member_id": testUserID, "issue_id": bug.ID, "recipient_type": "user_id", "recipient_id": "uid_a", "root_message_id": "om_root_3001"}, "issue_id=$1", bug.ID)
		f.InsertNoID(t, "local_syndra_feishu_issue_topic", testutil.Cols{"installation_id": bot.ID, "member_id": testUserID, "issue_id": bug.ID, "recipient_type": "open_id", "recipient_id": "ou_dev_a", "root_message_id": "om_root_3001"}, "issue_id=$1", bug.ID)

		// Non-terminal transition (todo -> in_progress) must not notify.
		f.Exec(t, "UPDATE issue SET status='in_progress', revision=revision+1 WHERE id=$1", bug.ID)
		bus.Publish(events.Event{Type: protocol.EventIssueUpdated, WorkspaceID: ws, Payload: map[string]any{
			"issue": IssueResponse{ID: util.UUIDToString(bug.ID), WorkspaceID: ws, Status: "in_progress"}, "status_changed": true, "prev_status": "todo",
		}})
		time.Sleep(80 * time.Millisecond)
		if sent, _ := api.snapshot(); len(sent) != 0 {
			t.Fatalf("non-terminal transition sent notice: %+v", sent)
		}

		// 1. Multica transitions in_progress -> done: sends exactly 1 notice into om_root_3001.
		f.Exec(t, "UPDATE issue SET status='done', revision=revision+1 WHERE id=$1", bug.ID)
		bus.Publish(events.Event{Type: protocol.EventIssueUpdated, WorkspaceID: ws, Payload: map[string]any{
			"issue": IssueResponse{ID: util.UUIDToString(bug.ID), WorkspaceID: ws, Status: "done"}, "status_changed": true, "prev_status": "in_progress",
		}})
		sent := waitSent(1)
		if len(sent) != 1 || sent[0].ReplyTarget.MessageID != "om_root_3001" || !sent[0].ReplyTarget.InThread || !strings.Contains(sent[0].Text, "已处理完成") {
			t.Fatalf("unexpected Multica done notice: %+v", sent)
		}
		if _, roots := api.snapshot(); len(roots) != 0 {
			t.Fatalf("must not create a new root card: %+v", roots)
		}
		// Generic status_changed inbox delivery to done must be suppressed for an existing topic.
		if err := c.Send(ctx, notifications.NotificationMessage{
			InboxItemID: uuid.NewString(), WorkspaceID: ws, RecipientUserID: testUserID,
			IssueID: util.UUIDToString(bug.ID), IssueIdentifier: "QTB-1", IssueStatus: "done", Type: "status_changed",
		}); err != nil {
			t.Fatal(err)
		}
		if sent, _ := api.snapshot(); len(sent) != 1 {
			t.Fatalf("generic status_changed duplicated closure notice: %+v", sent)
		}

		// 2. Syndra echoes resolved while Multica is already done -> 0 additional notices.
		syncBug(3001, "Second Dev", "resolved", "2026-12-11T10:01:00+08:00")
		time.Sleep(100 * time.Millisecond)
		if sent, _ := api.snapshot(); len(sent) != 1 {
			t.Fatalf("Syndra resolved echo duplicated notice: %+v", sent)
		}

		// 3. QA later closes the Bug in Syndra (resolved -> closed) -> notifies developer's existing topic!
		syncBug(3001, "Second Dev", "closed", "2026-12-11T10:05:00+08:00")
		sent = waitSent(2)
		if !strings.Contains(sent[1].Text, "在 Syndra 已关闭") || sent[1].ReplyTarget.MessageID != "om_root_3001" {
			t.Fatalf("unexpected Syndra closed notice: %+v", sent[1])
		}

		// 4. Duplicate Syndra closed webhook replay -> 0 additional notices.
		syncBug(3001, "Second Dev", "closed", "2026-12-11T10:06:00+08:00")
		time.Sleep(100 * time.Millisecond)
		if sent, _ := api.snapshot(); len(sent) != 2 {
			t.Fatalf("duplicate Syndra closed webhook sent extra notice: %+v", sent)
		}

		// 5. Reopen (closed -> active) then resolve again -> fresh completion notice!
		syncBug(3001, handlerTestName, "active", "2026-12-11T10:10:00+08:00")
		syncBug(3001, "Second Dev", "resolved", "2026-12-11T10:15:00+08:00")
		sent = waitSent(3)
		if !strings.Contains(sent[2].Text, "在 Syndra 已解决") || sent[2].IdempotencyKey == sent[0].IdempotencyKey {
			t.Fatalf("reopened then resolved notice failed: %+v", sent[2])
		}
	})

	t.Run("Syndra active to closed directly notifies all topic owners and skips muted/no-topic", func(t *testing.T) {
		api.reset()
		bug := syncBug(3002, handlerTestName, "active", "2026-12-11T11:00:00+08:00")
		f.InsertNoID(t, "local_syndra_feishu_issue_topic", testutil.Cols{"installation_id": bot.ID, "member_id": testUserID, "issue_id": bug.ID, "recipient_type": "open_id", "recipient_id": "ou_dev_a", "root_message_id": "om_root_a"}, "issue_id=$1", bug.ID)
		f.InsertNoID(t, "local_syndra_feishu_issue_topic", testutil.Cols{"installation_id": bot.ID, "member_id": other, "issue_id": bug.ID, "recipient_type": "open_id", "recipient_id": "ou_dev_b", "root_message_id": "om_root_b"}, "issue_id=$1", bug.ID)

		// Also verify a bug with NO existing Feishu topic does NOT create any card.
		noTopicBug := syncBug(3003, handlerTestName, "active", "2026-12-11T11:00:00+08:00")
		syncBug(3003, handlerTestName, "closed", "2026-12-11T11:01:00+08:00")

		syncBug(3002, handlerTestName, "closed", "2026-12-11T11:02:00+08:00")
		sent := waitSent(2)
		roots := map[string]bool{}
		for _, s := range sent {
			roots[s.ReplyTarget.MessageID] = true
			if !strings.Contains(s.Text, "在 Syndra 已关闭，Multica 任务已同步完成") {
				t.Fatalf("unexpected direct closed text: %s", s.Text)
			}
		}
		if !roots["om_root_a"] || !roots["om_root_b"] {
			t.Fatalf("expected both topic owners notified, got roots %+v", roots)
		}
		if _, rootCards := api.snapshot(); len(rootCards) != 0 {
			t.Fatalf("no-topic bug %v unexpectedly created a root card", noTopicBug.ID)
		}
	})

	t.Run("Cancelled status, muted preference, and transient delivery retry", func(t *testing.T) {
		api.reset()
		bug := syncBug(3004, handlerTestName, "active", "2026-12-11T12:00:00+08:00")
		f.InsertNoID(t, "local_syndra_feishu_issue_topic", testutil.Cols{"installation_id": bot.ID, "member_id": testUserID, "issue_id": bug.ID, "recipient_type": "open_id", "recipient_id": "ou_dev_a", "root_message_id": "om_root_3004_a"}, "issue_id=$1", bug.ID)
		f.InsertNoID(t, "local_syndra_feishu_issue_topic", testutil.Cols{"installation_id": bot.ID, "member_id": other, "issue_id": bug.ID, "recipient_type": "open_id", "recipient_id": "ou_dev_b", "root_message_id": "om_root_3004_b"}, "issue_id=$1", bug.ID)
		// Mute other on lark agent_activity; force one transient Feishu error for testUserID.
		f.Exec(t, `INSERT INTO notification_preference (workspace_id, user_id, preferences) VALUES ($1, $2, '{"agent_activity":{"lark":"muted"}}'::jsonb)`, ws, other)
		api.mu.Lock()
		api.failOnce = true
		api.mu.Unlock()

		f.Exec(t, "UPDATE issue SET status='cancelled', revision=revision+1 WHERE id=$1", bug.ID)
		bus.Publish(events.Event{Type: protocol.EventIssueUpdated, WorkspaceID: ws, Payload: map[string]any{
			"issue": IssueResponse{ID: util.UUIDToString(bug.ID), WorkspaceID: ws, Status: "cancelled"}, "status_changed": true, "prev_status": "todo",
		}})
		sent := waitSent(1)
		time.Sleep(150 * time.Millisecond)
		sent, _ = api.snapshot()
		if len(sent) != 1 || sent[0].ReplyTarget.MessageID != "om_root_3004_a" || !strings.Contains(sent[0].Text, "已关闭（当前状态：已取消）") {
			t.Fatalf("unexpected cancelled/retry/muted result: %+v", sent)
		}
	})
}
