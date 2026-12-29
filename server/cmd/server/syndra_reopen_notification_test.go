package main

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/handler"
	"github.com/multica-ai/multica/server/internal/notifications"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Only replace workspace discovery; exercise the expert channel's real queue
// policy without sharing the qtb-fe slug with other packages' DB fixtures.
type reopenExpertChannel struct {
	handler.SyndraExpertNotifications
}

func (reopenExpertChannel) MatchesIssue(context.Context, pgtype.UUID, pgtype.UUID) (bool, error) {
	return true, nil
}

func TestSyndraReopenedAssignmentNotifiesTopicOnce(t *testing.T) {
	q := db.New(testPool)
	bus := newNotificationBus(t, q)
	f := workspaceFixture(t)
	expert := reopenExpertChannel{}
	notifications.NewDispatcher(q, notifications.Config{Enabled: true}, expert, testNotificationChannel{}).RegisterInboxListener(bus)
	devName, qaName := "Reopen Developer", "Reopen Tester"
	dev := f.User(t, devName, "reopen-dev@example.test")
	qa := f.User(t, qaName, "reopen-qa@example.test")
	f.Member(t, testWorkspaceID, dev, "member")
	f.Member(t, testWorkspaceID, qa, "member")
	enableStatusChanges(t, dev)
	enableStatusChanges(t, testUserID)
	i := externalissue.Importer{Queries: q, Bus: bus, IssueService: service.NewIssueService(q, testPool, bus, analytics.NoopClient{}, nil),
		Config: externalissue.Config{BugWorkspaceID: testWorkspaceID, WebhookToken: "fixture"},
		BroadcastPayload: func(_ context.Context, i db.Issue, _ []db.Attachment) map[string]any {
			return map[string]any{"issue": handler.IssueResponse{ID: util.UUIDToString(i.ID), WorkspaceID: testWorkspaceID, Title: i.Title, Status: i.Status, AssigneeID: util.UUIDToPtr(i.AssigneeID), AssigneeType: util.TextToPtr(i.AssigneeType), CreatorType: i.CreatorType, CreatorID: util.UUIDToString(i.CreatorID)}}
		}}
	sync := func(name, status, at string) string {
		t.Helper()
		r, err := i.ImportBugSync(t.Context(), externalissue.BugSyncRequest{Payload: externalissue.BugSyncPayload{Source: "syndra", SourceEnv: "test", Items: []externalissue.BugSyncItem{{BugID: 12752, Event: "upsert", Role: "backend", Title: "QTB-2123 regression", Status: status, UpdatedAt: at, Assignee: externalissue.BugSyncPerson{Name: &name}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return util.UUIDToString(r.Items[0].Issue.ID)
	}
	id := sync(devName, "active", "2026-12-01T22:35:15+08:00")
	f.Cleanup(t, "DELETE FROM issue WHERE id=$1", id)
	addTestSubscriber(t, id, "member", testUserID, "manual")
	count := func(user, channel string) int {
		return f.Count(t, `SELECT count(*) FROM notification_delivery d JOIN inbox_item i ON i.id=d.inbox_item_id WHERE i.issue_id=$1 AND d.recipient_user_id=$2 AND d.channel=$3 AND i.type IN ('issue_assigned','status_changed')`, id, user, channel)
	}
	if got := count(dev, expert.Name()); got != 1 {
		t.Fatalf("first assignment: %d deliveries", got)
	}
	sync(qaName, "resolved", "2026-12-01T23:37:07+08:00")
	before := count(dev, expert.Name())
	allExpert := func() int {
		return f.Count(t, `SELECT count(*) FROM notification_delivery d JOIN inbox_item i ON i.id=d.inbox_item_id WHERE i.issue_id=$1 AND d.recipient_user_id=$2 AND d.channel=$3`, id, dev, expert.Name())
	}
	totalBefore := allExpert()
	watchBefore := count(testUserID, expert.Name())
	unifiedBefore := count(dev, "lark")
	for range 2 {
		sync(devName, "active", "2026-12-02T10:40:36+08:00")
	}
	if got := count(dev, expert.Name()) - before; got != 1 {
		t.Errorf("reopen + reassign + replay: got %d topic deliveries, want 1", got)
	}
	if got := allExpert() - totalBefore; got != 1 {
		t.Fatalf("unexpected additional notifications in the developer's topic: %d", got)
	}
	marked := func(kind string) int {
		return f.Count(t, `SELECT count(*) FROM notification_delivery d JOIN inbox_item i ON i.id=d.inbox_item_id WHERE i.issue_id=$1 AND d.recipient_user_id=$2 AND d.channel=$3 AND i.type=$4 AND i.details ? 'syndra_reopen_assignment'`, id, dev, expert.Name(), kind)
	}
	if marked("issue_assigned") != 1 {
		t.Error("the surviving alert lost the reopen context")
	}
	if got := count(testUserID, expert.Name()) - watchBefore; got != 0 {
		t.Errorf("bystander watcher should not receive legacy status_changed in expert topic: %d", got)
	}
	if got := count(dev, "lark") - unifiedBefore; got != 2 {
		t.Errorf("unified channel should retain distinct assignment and opted-in status: %d", got)
	}
	if got := f.Count(t, "SELECT count(*) FROM inbox_item WHERE issue_id=$1 AND recipient_id=$2 AND type='issue_assigned'", id, dev); got != 2 {
		t.Errorf("expected one initial and one return assignment, got %d", got)
	}
	// Another genuine reopen is a new notice. If only status pushes are
	// enabled, the status item must win instead of being suppressed.
	sync(qaName, "resolved", "2026-12-02T10:41:00+08:00")
	setNotificationPref(t, dev, "assignments", "muted")
	totalBefore = allExpert()
	sync(devName, "active", "2026-12-02T10:41:10+08:00")
	if allExpert()-totalBefore != 1 || marked("status_changed") != 1 || marked("issue_assigned") != 1 {
		t.Fatal("second reopen lost or duplicated its status-only delivery")
	}
	if f.Count(t, "SELECT count(*) FROM issue_subscriber WHERE issue_id=$1 AND user_id=$2", id, dev) != 1 {
		t.Fatal("assignee subscription lost")
	}
	// Reassigning a still-open Bug is a single ordinary assignment, not a reopen.
	qaBefore := count(qa, expert.Name())
	sync(qaName, "active", "2026-12-02T10:42:00+08:00")
	if count(qa, expert.Name())-qaBefore != 1 || f.Count(t, `SELECT count(*) FROM inbox_item WHERE issue_id=$1 AND recipient_id=$2 AND details ? 'syndra_reopen_assignment'`, id, qa) != 0 {
		t.Fatal("ordinary reassignment lost or mislabeled")
	}
}
