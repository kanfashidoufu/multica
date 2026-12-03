package handler

import (
	"context"
	"errors"
	"strings"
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
	"github.com/multica-ai/multica/server/internal/util/secretbox"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestSyndraAutoRepairStartNotice(t *testing.T) {
	ctx := t.Context()
	ws := dbfx.Workspace(t, "Expert starts", externalissue.ExpertWorkspace, testutil.Cols{"issue_prefix": "QTB"})
	f := testutil.New(testPool, ws, testUserID)
	f.Member(t, ws, testUserID, "owner")
	rt := f.Runtime(t, "expert runtime")
	expert := f.Agent(t, externalissue.BugExpertName, rt, testutil.Cols{"visibility": "workspace", "permission_mode": "public_to"})
	f.Insert(t, "agent_invocation_target", testutil.Cols{"agent_id": expert, "target_id": ws, "target_type": "workspace"})
	for _, table := range []string{"issue", "inbox_item", "channel_installation", "channel_user_binding", "notification_preference"} {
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
	bot, err := installs.Upsert(ctx, lark.InstallationParams{WorkspaceID: parseUUID(ws), AgentID: parseUUID(expert), InstallerUserID: parseUUID(testUserID), AppID: "cli_" + uuid.NewString(), AppSecret: "test", BotOpenID: "ou_bot"})
	if err != nil {
		t.Fatal(err)
	}
	f.Insert(t, "channel_user_binding", testutil.Cols{"workspace_id": ws, "channel_type": "feishu", "installation_id": bot.ID, "multica_user_id": testUserID, "channel_user_id": "ou_developer"})
	f.Cleanup(t, "DELETE FROM local_syndra_feishu_issue_topic WHERE installation_id=$1", bot.ID)
	api := &recordingBugBot{}
	c := SyndraExpertNotifications{Handler: &Handler{DB: testPool, Queries: testHandler.Queries, LarkInstallations: installs, LarkAPIClient: api}}
	cfg := notifications.ConfigFromEnv()
	name := handlerTestName
	bus := events.New()
	tasks := service.NewTaskService(testHandler.Queries, testPool, nil, bus)
	i := externalissue.Importer{Queries: testHandler.Queries, IssueService: service.NewIssueService(testHandler.Queries, testPool, bus, analytics.NoopClient{}, tasks), Config: externalissue.Config{WebhookToken: "test", BugWorkspaceID: ws, BugAutomationAssignees: name}}
	push := func(n int64) db.Issue {
		t.Helper()
		res, e := i.ImportBugSync(ctx, externalissue.BugSyncRequest{Payload: externalissue.BugSyncPayload{Source: "syndra", SourceEnv: "prod", Items: []externalissue.BugSyncItem{{BugID: n, Title: "自动修复", Status: "active", EntityType: "version_bug", VersionID: 22, Assignee: externalissue.BugSyncPerson{Name: &name}}}}})
		if e != nil {
			t.Fatal(e)
		}
		return res.Items[0].Issue
	}
	start := func(id string) {
		t.Helper()
		f.Exec(t, "UPDATE agent_task_queue SET status='dispatched',dispatched_at=now() WHERE id=$1", id)
		if _, err := tasks.StartTask(ctx, parseUUID(id)); err != nil {
			t.Fatal(err)
		}
	}
	drain := func() {
		t.Helper()
		for range 20 {
			more, err := c.deliverNextRepairStart(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			if !more {
				return
			}
		}
		t.Fatal("start queue did not drain")
	}
	for n, scenario := range []string{"normal", "reassigned", "closed", "muted", "delivery_retry", "unmarked", "retry_starts_first", "verified_owner_changed"} {
		t.Run(scenario, func(t *testing.T) {
			api.sent = nil
			bug := push(int64(100 + n))
			var id string
			f.QueryRow(t, "SELECT id::text FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2", bug.ID, expert).Scan(&id)
			f.InsertNoID(t, "local_syndra_feishu_issue_topic", testutil.Cols{"installation_id": bot.ID, "member_id": testUserID, "issue_id": bug.ID, "recipient_type": "open_id", "recipient_id": "ou_developer", "root_message_id": "om_original"}, "issue_id=$1", bug.ID)
			drain()
			f.Exec(t, "UPDATE agent_task_queue SET status='dispatched',dispatched_at=now() WHERE id=$1", id)
			drain()
			if len(api.sent) != 0 {
				t.Fatal("announced queued or dispatched work")
			}
			if scenario == "retry_starts_first" {
				f.Exec(t, "UPDATE agent_task_queue SET status='failed',completed_at=now() WHERE id=$1", id)
				child := f.Task(t, expert, testutil.Cols{"issue_id": bug.ID, "runtime_id": rt, "originator_user_id": testUserID, "accountable_user_id": testUserID, "retry_of_task_id": id})
				f.Exec(t, "UPDATE agent_task_queue SET context=(SELECT context FROM agent_task_queue WHERE id=$1) WHERE id=$2", id, child)
				start(child)
				drain()
				drain()
				if len(api.sent) != 1 || api.sent[0].ReplyTarget.MessageID != "om_original" {
					t.Fatal("first actual retry start not announced once")
				}
				return
			}
			if scenario == "unmarked" {
				f.Exec(t, "UPDATE agent_task_queue SET context=NULL WHERE id=$1", id)
			}
			start(id)
			switch scenario {
			case "verified_owner_changed":
				f.Exec(t, `UPDATE issue SET metadata=metadata||'{"sync_schema_version":"syndra.multica.version_bug.webhook.v2","bug_assignee_syndra_user_id":"42","bug_verified_member_id":"other-member"}' WHERE id=$1`, bug.ID)
			case "reassigned":
				f.Exec(t, `UPDATE issue SET metadata=metadata||'{"bug_assignee_name":"新的负责人"}' WHERE id=$1`, bug.ID)
			case "closed":
				f.Exec(t, "UPDATE issue SET status='done' WHERE id=$1", bug.ID)
			case "muted":
				f.Exec(t, `INSERT INTO notification_preference(workspace_id,user_id,preferences) VALUES ($1,$2,'{"agent_activity":{"lark":"muted"}}') ON CONFLICT(workspace_id,user_id) DO UPDATE SET preferences=excluded.preferences`, ws, testUserID)
			case "delivery_retry":
				api.replyErr = errors.New("temporary transport failure")
				if _, err := c.deliverNextRepairStart(ctx, cfg); err == nil || len(api.sent) != 1 {
					t.Fatal("expected failed send", err)
				}
				api.replyErr = nil
				firstKey := api.sent[0].IdempotencyKey
				drain()
				if len(api.sent) != 1 {
					t.Fatal("retried before lease expired")
				}
				f.Exec(t, "UPDATE agent_task_queue SET context=context-'syndra_start_next' WHERE id=$1", id)
				drain()
				if len(api.sent) != 2 || api.sent[1].IdempotencyKey != firstKey {
					t.Fatal("retry changed message identity")
				}
				return
			}
			drain()
			if scenario == "normal" {
				push(int64(100 + n))
				drain()
				// A retry that inherits the original run context must not repeat the notice.
				f.Exec(t, "UPDATE agent_task_queue SET status='failed',completed_at=now() WHERE id=$1", id)
				child := f.Task(t, expert, testutil.Cols{"issue_id": bug.ID, "runtime_id": rt, "originator_user_id": testUserID, "accountable_user_id": testUserID, "retry_of_task_id": id, "status": "running", "started_at": testutil.Raw("now()")})
				f.Exec(t, "UPDATE agent_task_queue SET context=(SELECT context-'syndra_start_finished' FROM agent_task_queue WHERE id=$1) WHERE id=$2", id, child)
				drain()
				if len(api.sent) != 1 || api.sent[0].ReplyTarget.MessageID != "om_original" || !api.sent[0].ReplyTarget.InThread || !strings.Contains(api.sent[0].Text, "我已开始排查 QTB-") || strings.Contains(api.sent[0].Text, "待办") || len(api.rootCards) != 0 || len(api.cards) != 0 {
					t.Fatalf("unexpected start delivery: %+v", api.sent)
				}
			} else if len(api.sent) != 0 {
				t.Fatal("stale or muted notice was sent")
			}
			if scenario == "muted" {
				f.Exec(t, "DELETE FROM notification_preference WHERE workspace_id=$1 AND user_id=$2", ws, testUserID)
			}
		})
	}
	t.Run("running event wakes sender without polling or an existing topic", func(t *testing.T) {
		api.sent = nil
		bug := push(200)
		var id string
		f.QueryRow(t, "SELECT id::text FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2", bug.ID, expert).Scan(&id)
		workerCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		workerCfg := cfg
		workerCfg.PollInterval = time.Hour
		go func() { defer close(done); c.RunRepairStarts(workerCtx, bus, workerCfg) }()
		defer func() { stop(); <-done }()
		deadline := time.Now().Add(5 * time.Second)
		for bus.SubscriberCount(protocol.EventTaskRunning) == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		start(id)
		for f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE id=$1 AND context ? 'syndra_start_finished'", id) == 0 {
			if time.Now().After(deadline) {
				t.Fatal("running event did not deliver within deadline")
			}
			time.Sleep(10 * time.Millisecond)
		}
		stop()
		<-done
		if len(api.sent) != 1 || len(api.rootCards) != 1 || api.rootCards[0].RecipientID != "ou_developer" || api.sent[0].ReplyTarget.MessageID != "om_card_"+api.rootCards[0].IdempotencyKey {
			t.Fatal("start was not sent from the expert in the owner's topic")
		}
		if f.Count(t, "SELECT count(*) FROM notification_delivery d JOIN inbox_item i ON i.id=d.inbox_item_id WHERE i.issue_id=$1", bug.ID) != 0 {
			t.Fatal("created an extra inbox notification delivery")
		}
	})
}
