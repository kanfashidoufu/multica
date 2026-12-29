package handler

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/integrations/lark"
	"github.com/multica-ai/multica/server/internal/notifications"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type syncReplyBot struct {
	lark.APIClient
	mu        sync.Mutex
	sent      []lark.SendTextParams
	cards     []lark.SendMarkdownCardParams
	rootCards []lark.SendMarkdownCardParams
	failOnce  bool
	failed    bool
}

func (b *syncReplyBot) SendTextMessage(_ context.Context, p lark.SendTextParams) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failOnce && !b.failed {
		b.failed = true
		return "", errors.New("temporary feishu 503")
	}
	b.sent = append(b.sent, p)
	return "om_text_" + p.IdempotencyKey, nil
}

func (b *syncReplyBot) SendMarkdownCard(_ context.Context, p lark.SendMarkdownCardParams) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failOnce && !b.failed {
		b.failed = true
		return "", errors.New("temporary feishu 503")
	}
	if p.RecipientID != "" && !p.ReplyTarget.IsSet() {
		b.rootCards = append(b.rootCards, p)
		return "om_root_" + p.IdempotencyKey, nil
	}
	b.cards = append(b.cards, p)
	return "om_card_" + p.IdempotencyKey, nil
}

func (b *syncReplyBot) GetMessage(_ context.Context, _ lark.InstallationCredentials, id string) ([]lark.LarkMessage, error) {
	return []lark.LarkMessage{{
		MessageID:  id,
		SenderType: "app",
		SenderID:   "ou_bot",
		CreateTime: "1000",
	}}, nil
}

func (b *syncReplyBot) snapshot() ([]lark.SendTextParams, []lark.SendMarkdownCardParams, []lark.SendMarkdownCardParams) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]lark.SendTextParams(nil), b.sent...),
		append([]lark.SendMarkdownCardParams(nil), b.cards...),
		append([]lark.SendMarkdownCardParams(nil), b.rootCards...)
}

func (b *syncReplyBot) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = nil
	b.cards = nil
	b.rootCards = nil
	b.failOnce = false
	b.failed = false
}

func TestSyndraExpertTaskRepliesAndCleanTopicFilter(t *testing.T) {
	ctx := t.Context()
	ws := dbfx.Workspace(t, "Expert replies", externalissue.ExpertWorkspace, testutil.Cols{"issue_prefix": "QTB"})
	f := testutil.New(testPool, ws, testUserID)
	f.Member(t, ws, testUserID, "owner")
	// dev is NOT the owner of the shared expert agent — reproduces the exact
	// production scenario (QTB-2983 / QTB-3036 / QTB-3026) where bystander tier
	// and turn-boundary delivery dropped unmentioned agent merge replies.
	dev := f.User(t, "Developer Member", uuid.NewString()+"@example.test")
	f.Member(t, ws, dev, "member")
	rt := f.Runtime(t, "reply runtime")
	expert := f.Agent(t, externalissue.BugExpertName, rt, testutil.Cols{"visibility": "workspace", "permission_mode": "public_to"})
	f.Insert(t, "agent_invocation_target", testutil.Cols{"agent_id": expert, "target_id": ws, "target_type": "workspace"})
	for _, table := range []string{"local_syndra_code_review", "local_syndra_personal_branch", "local_syndra_branch_wait", "issue", "comment", "inbox_item", "notification_delivery", "channel_installation", "channel_user_binding", "notification_preference"} {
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
		AppID: "cli_" + uuid.NewString(), AppSecret: "test", BotOpenID: "ou_bot", TenantKey: "tenant_reply",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.Insert(t, "channel_user_binding", testutil.Cols{"workspace_id": ws, "channel_type": "feishu", "installation_id": bot.ID, "multica_user_id": dev, "channel_user_id": "ou_dev"})
	f.Cleanup(t, "DELETE FROM local_syndra_feishu_issue_topic WHERE installation_id=$1", bot.ID)

	api := &syncReplyBot{}
	bus := events.New()
	notifier := SyndraExpertNotifications{Handler: &Handler{
		DB: testPool, Queries: testHandler.Queries, LarkInstallations: installs, LarkAPIClient: api,
	}}
	cfg := notifications.Config{
		AppURL: "https://multica.test", Enabled: true,
		PollInterval: 30 * time.Millisecond, BatchSize: 10, MaxAttempts: 3, InitialBackoff: time.Second,
	}

	meta, _ := json.Marshal(map[string]any{
		"external_source": "syndra", "external_key": "syndra:prod:version_bug:3036",
		"bug_entity_type": "version_bug", "sync_source_env": "prod",
		"bug_assignee_name": "Developer Member", "bug_version_id": 1923, "bug_id": 14155,
	})
	bug := f.Issue(t, "【Bug#14155】合并分支后缺少飞书回复", testutil.Cols{
		"number": 3036, "origin_type": "external_issue",
		"origin_id": externalissue.SyndraBugOriginID("prod", "version_bug", "syndra:prod:version_bug:3036"),
		"metadata":  meta, "assignee_type": "agent", "assignee_id": expert,
	})

	t.Run("legacy inbox pushes do not enter Bug topic; initial issue_assigned sends only cover card", func(t *testing.T) {
		api.reset()
		d := notifications.NewDispatcher(testHandler.Queries, cfg, notifier)
		d.RegisterInboxListener(bus)

		// Initial assignment enqueues and sends ONLY the cover card (no duplicate "你被指派了" reply).
		assignInboxID := uuid.NewString()
		f.Insert(t, "inbox_item", testutil.Cols{
			"id": assignInboxID, "workspace_id": ws, "recipient_type": "member", "recipient_id": dev,
			"type": "issue_assigned", "severity": "attention", "issue_id": bug, "title": "【Bug#14155】合并分支后缺少飞书回复",
		})
		bus.Publish(events.Event{WorkspaceID: ws, Type: protocol.EventInboxNew, Payload: map[string]any{
			"item": map[string]any{"id": assignInboxID, "type": "issue_assigned", "issue_id": &bug, "workspace_id": ws, "recipient_type": "member", "recipient_id": dev},
		}})
		if got := f.Count(t, "SELECT count(*) FROM notification_delivery WHERE inbox_item_id=$1 AND channel=$2", assignInboxID, notifier.Name()); got != 1 {
			t.Fatalf("expected 1 initial assignment delivery, got %d", got)
		}
		if err := notifier.Send(ctx, notifications.NotificationMessage{
			InboxItemID: assignInboxID, WorkspaceID: ws, RecipientUserID: dev,
			IssueID: bug, IssueIdentifier: "QTB-3036", Type: "issue_assigned", Title: "【Bug#14155】合并分支后缺少飞书回复",
			URL: "https://multica.test/qtb-fe/issues/QTB-3036",
		}); err != nil {
			t.Fatal(err)
		}
		texts, cards, roots := api.snapshot()
		if len(roots) != 1 || len(texts) != 0 || len(cards) != 0 {
			t.Fatalf("initial assignment must send ONLY 1 root cover card, got roots=%d texts=%d cards=%d", len(roots), len(texts), len(cards))
		}
		// Second non-reopen issue_assigned on existing topic sends nothing.
		if err := notifier.Send(ctx, notifications.NotificationMessage{
			InboxItemID: uuid.NewString(), WorkspaceID: ws, RecipientUserID: dev,
			IssueID: bug, IssueIdentifier: "QTB-3036", Type: "issue_assigned",
		}); err != nil {
			t.Fatal(err)
		}
		texts, cards, roots = api.snapshot()
		if len(roots) != 1 || len(texts) != 0 || len(cards) != 0 {
			t.Fatalf("duplicate non-reopen assignment sent extra messages: roots=%d texts=%d cards=%d", len(roots), len(texts), len(cards))
		}

		// All legacy inbox push types are filtered out before queueing AND ignored by Send.
		for _, legacyType := range []string{
			"unassigned", "assignee_changed", "status_changed", "priority_changed",
			"start_date_changed", "due_date_changed", "issue_created", "reaction_added",
			"new_comment", "mentioned", "agent_blocked", "task_failed",
		} {
			itemID := uuid.NewString()
			bus.Publish(events.Event{WorkspaceID: ws, Type: protocol.EventInboxNew, Payload: map[string]any{
				"item": map[string]any{"id": itemID, "type": legacyType, "issue_id": &bug, "workspace_id": ws, "recipient_type": "member", "recipient_id": dev},
			}})
			if got := f.Count(t, "SELECT count(*) FROM notification_delivery WHERE inbox_item_id=$1 AND channel=$2", itemID, notifier.Name()); got != 0 {
				t.Fatalf("legacy inbox type %q unexpectedly enqueued into expert Feishu topic", legacyType)
			}
			if err := notifier.Send(ctx, notifications.NotificationMessage{
				InboxItemID: itemID, WorkspaceID: ws, RecipientUserID: dev,
				IssueID: bug, IssueIdentifier: "QTB-3036", Type: legacyType, Body: "noise",
			}); err != nil {
				t.Fatalf("Send(%s) returned error: %v", legacyType, err)
			}
		}
		texts, cards, roots = api.snapshot()
		if len(roots) != 1 || len(texts) != 0 || len(cards) != 0 {
			t.Fatalf("legacy inbox types leaked into Bug topic: roots=%d texts=%d cards=%d", len(roots), len(texts), len(cards))
		}
	})

	// Seed a known topic root for all subsequent task-reply tests.
	f.Exec(t, "DELETE FROM local_syndra_feishu_issue_topic WHERE installation_id=$1", bot.ID)
	f.InsertNoID(t, "local_syndra_feishu_issue_topic", testutil.Cols{
		"installation_id": bot.ID, "member_id": dev, "issue_id": bug,
		"recipient_type": "open_id", "recipient_id": "ou_dev", "root_message_id": "om_bug_root",
	}, "issue_id=$1", bug)

	// Mute comments in user notification prefs to prove direct user-input replies still arrive.
	f.Exec(t, `INSERT INTO notification_preference (workspace_id, user_id, preferences) VALUES ($1, $2, '{"comments":{"lark":"muted"}}'::jsonb) ON CONFLICT (workspace_id, user_id) DO UPDATE SET preferences = excluded.preferences`, ws, dev)

	// Insert a historical pre-deploy completed task (no syndra_reply_queued) to ensure zero backfill.
	historical := f.Task(t, expert, testutil.Cols{
		"runtime_id": rt, "issue_id": bug, "originator_user_id": dev, "accountable_user_id": dev,
		"status": "completed", "started_at": testutil.Raw("now() - interval '2 hours'"), "completed_at": testutil.Raw("now() - interval '1 hour'"),
	})
	f.Insert(t, "comment", testutil.Cols{
		"workspace_id": ws, "issue_id": bug, "author_type": "agent", "author_id": expert,
		"source_task_id": historical, "content": "历史旧回复，绝不能重放", "type": "comment",
	})

	workerCtx, stop := context.WithCancel(ctx)
	workerDone := notifier.StartTaskReplies(workerCtx, bus, cfg)
	defer func() { stop(); <-workerDone }()

	waitDelivered := func(wantText, wantCard int) ([]lark.SendTextParams, []lark.SendMarkdownCardParams) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			texts, cards, _ := api.snapshot()
			if len(texts) >= wantText && len(cards) >= wantCard {
				return texts, cards
			}
			time.Sleep(15 * time.Millisecond)
		}
		texts, cards, _ := api.snapshot()
		t.Fatalf("timed out waiting for texts=%d cards=%d, got texts=%d cards=%d", wantText, wantCard, len(texts), len(cards))
		return nil, nil
	}

	t.Run("unmentioned agent merge comment replies cleanly into topic even when comments muted", func(t *testing.T) {
		api.reset()
		taskID := f.Task(t, expert, testutil.Cols{
			"runtime_id": rt, "issue_id": bug, "originator_user_id": dev, "accountable_user_id": dev,
			"status": "completed", "started_at": testutil.Raw("now() - interval '1 minute'"), "completed_at": testutil.Raw("now()"),
		})
		f.Insert(t, "comment", testutil.Cols{
			"workspace_id": ws, "issue_id": bug, "author_type": "agent", "author_id": expert,
			"source_task_id": taskID, "content": "已合入 `test` 分支（提交 `abc1234`），并触发重新部署完成。", "type": "comment",
		})
		bus.Publish(events.Event{Type: protocol.EventTaskCompleted, WorkspaceID: ws, TaskID: taskID})
		_, cards := waitDelivered(0, 1)
		if cards[0].ReplyTarget != (lark.ReplyTarget{MessageID: "om_bug_root", InThread: true}) {
			t.Fatalf("unexpected reply target: %+v", cards[0].ReplyTarget)
		}
		if !strings.Contains(cards[0].Markdown, "已合入 `test` 分支") {
			t.Fatalf("missing merge outcome: %s", cards[0].Markdown)
		}
		if strings.Contains(cards[0].Markdown, "有新评论") || strings.Contains(cards[0].Markdown, "中被提及") || strings.Contains(cards[0].Markdown, "当前状态：") {
			t.Fatalf("legacy inbox header leaked into agent reply: %s", cards[0].Markdown)
		}
		// Duplicate completion event or retry poll must not resend, and historical task stayed silent.
		bus.Publish(events.Event{Type: protocol.EventTaskCompleted, WorkspaceID: ws, TaskID: taskID})
		time.Sleep(100 * time.Millisecond)
		texts, cards, roots := api.snapshot()
		if len(texts) != 0 || len(cards) != 1 || len(roots) != 0 {
			t.Fatalf("duplicate or historical backfill detected: texts=%d cards=%d roots=%d", len(texts), len(cards), len(roots))
		}
	})

	t.Run("fallback to task result output and ultimate non-empty fallback when agent posted no comment", func(t *testing.T) {
		api.reset()
		resPayload, _ := json.Marshal(protocol.TaskCompletedPayload{Output: "已完成，已合并到 dev 和 test 分支。"})
		task1 := f.Task(t, expert, testutil.Cols{
			"runtime_id": rt, "issue_id": bug, "originator_user_id": dev, "accountable_user_id": dev,
			"status": "completed", "result": resPayload, "started_at": testutil.Raw("now()"), "completed_at": testutil.Raw("now()"),
		})
		bus.Publish(events.Event{Type: protocol.EventTaskCompleted, WorkspaceID: ws, TaskID: task1})
		texts, _ := waitDelivered(1, 0)
		if !strings.Contains(texts[0].Text, "已合并到 dev 和 test 分支") {
			t.Fatalf("result output fallback missing: %+v", texts[0])
		}

		// Even completely empty output sends a concise completion notice (never total silence).
		task2 := f.Task(t, expert, testutil.Cols{
			"runtime_id": rt, "issue_id": bug, "originator_user_id": dev, "accountable_user_id": dev,
			"status": "completed", "started_at": testutil.Raw("now()"), "completed_at": testutil.Raw("now()"),
		})
		bus.Publish(events.Event{Type: protocol.EventTaskCompleted, WorkspaceID: ws, TaskID: task2})
		texts, _ = waitDelivered(2, 0)
		if !strings.Contains(texts[1].Text, "已完成 QTB-3036 的处理") {
			t.Fatalf("empty-output safety fallback missing: %+v", texts[1])
		}
	})

	t.Run("terminal task failure notifies user while retry_pending stays quiet; transient Feishu error retries", func(t *testing.T) {
		api.reset()
		api.mu.Lock()
		api.failOnce = true
		api.mu.Unlock()
		failedTask := f.Task(t, expert, testutil.Cols{
			"runtime_id": rt, "issue_id": bug, "originator_user_id": dev, "accountable_user_id": dev,
			"status": "failed", "error": "git push rejected: non-fast-forward",
			"started_at": testutil.Raw("now()"), "completed_at": testutil.Raw("now()"),
		})
		// Intermediate failure with retry_pending=true must not notify.
		bus.Publish(events.Event{
			Type: protocol.EventTaskFailed, WorkspaceID: ws, TaskID: failedTask,
			Payload: map[string]any{"retry_pending": true},
		})
		time.Sleep(80 * time.Millisecond)
		if texts, cards, _ := api.snapshot(); len(texts) != 0 || len(cards) != 0 {
			t.Fatalf("retry_pending failure should not send reply: %d/%d", len(texts), len(cards))
		}
		// Terminal failure hits transient 503 once, then retries cleanly via queued poll.
		bus.Publish(events.Event{
			Type: protocol.EventTaskFailed, WorkspaceID: ws, TaskID: failedTask,
			Payload: map[string]any{"retry_pending": false},
		})
		texts, _ := waitDelivered(1, 0)
		if !strings.Contains(texts[0].Text, "执行失败") || !strings.Contains(texts[0].Text, "non-fast-forward") {
			t.Fatalf("unexpected failure reply: %+v", texts[0])
		}
	})

	t.Run("code review registered during run sends once and links message_id", func(t *testing.T) {
		api.reset()
		reviewTask := f.Task(t, expert, testutil.Cols{
			"runtime_id": rt, "issue_id": bug, "originator_user_id": dev, "accountable_user_id": dev,
			"status": "completed", "started_at": testutil.Raw("now()"), "completed_at": testutil.Raw("now()"),
		})
		reviewJSON, _ := json.Marshal(externalissue.BugReview{
			ReviewInput: externalissue.ReviewInput{
				SHA: strings.Repeat("a", 40), Summary: "核对空值判断与回归用例。",
			},
			Code: "rev123456789", Verdict: "APPROVE", Findings: false,
		})
		f.InsertNoID(t, "local_syndra_code_review", testutil.Cols{
			"workspace_id": ws, "issue_id": bug, "repo": "gitee.com/example/app",
			"member_id": dev, "agent_id": expert, "review": reviewJSON,
		}, "issue_id=$1", bug)
		f.Insert(t, "comment", testutil.Cols{
			"workspace_id": ws, "issue_id": bug, "author_type": "system", "author_id": uuid.Nil.String(),
			"source_task_id": reviewTask, "content": "代码评审记录 rev123456789 · gitee.com/example/app", "type": "comment",
		})
		bus.Publish(events.Event{Type: protocol.EventTaskCompleted, WorkspaceID: ws, TaskID: reviewTask})
		_, cards := waitDelivered(0, 1)
		if !strings.Contains(cards[0].Markdown, "**代码评审：APPROVE**") || !strings.Contains(cards[0].Markdown, "评审编号：rev123456789") {
			t.Fatalf("unexpected review reply: %s", cards[0].Markdown)
		}
		var linkedMsg string
		f.QueryRow(t, "SELECT COALESCE(message_id, '') FROM local_syndra_code_review WHERE issue_id=$1 AND repo='gitee.com/example/app'", bug).Scan(&linkedMsg)
		if linkedMsg == "" {
			t.Fatal("code review message_id was not linked after task reply delivery")
		}
	})

	t.Run("auto-triage run delivers analysis and respects explicit agent_activity mute", func(t *testing.T) {
		api.reset()
		autoCtx, _ := json.Marshal(map[string]any{"assignment_source": externalissue.AutoRepairRunSource})
		triageTask := f.Task(t, expert, testutil.Cols{
			"runtime_id": rt, "issue_id": bug, "originator_user_id": dev, "accountable_user_id": dev,
			"status": "completed", "context": autoCtx, "started_at": testutil.Raw("now()"), "completed_at": testutil.Raw("now()"),
		})
		f.Insert(t, "comment", testutil.Cols{
			"workspace_id": ws, "issue_id": bug, "author_type": "agent", "author_id": expert,
			"source_task_id": triageTask, "content": "**初步判断：确认为 Bug（先同步原因分析，暂未修改代码）**\n\n- 根因：空指针未判空。", "type": "comment",
		})
		bus.Publish(events.Event{Type: protocol.EventTaskCompleted, WorkspaceID: ws, TaskID: triageTask})
		_, cards := waitDelivered(0, 1)
		if !strings.Contains(cards[0].Markdown, "暂未修改代码") {
			t.Fatalf("auto-triage analysis not delivered: %s", cards[0].Markdown)
		}

		// When agent_activity is muted on lark, auto-triage stays quiet.
		f.Exec(t, `UPDATE notification_preference SET preferences = '{"agent_activity":{"lark":"muted"}}'::jsonb WHERE workspace_id=$1 AND user_id=$2`, ws, dev)
		triageMuted := f.Task(t, expert, testutil.Cols{
			"runtime_id": rt, "issue_id": bug, "originator_user_id": dev, "accountable_user_id": dev,
			"status": "completed", "context": autoCtx, "started_at": testutil.Raw("now()"), "completed_at": testutil.Raw("now()"),
		})
		f.Insert(t, "comment", testutil.Cols{
			"workspace_id": ws, "issue_id": bug, "author_type": "agent", "author_id": expert,
			"source_task_id": triageMuted, "content": "自动分析结果", "type": "comment",
		})
		bus.Publish(events.Event{Type: protocol.EventTaskCompleted, WorkspaceID: ws, TaskID: triageMuted})
		time.Sleep(100 * time.Millisecond)
		if texts, cards, _ := api.snapshot(); len(texts) != 0 || len(cards) != 1 {
			t.Fatalf("muted auto-triage should not send: texts=%d cards=%d", len(texts), len(cards))
		}
	})
}
