package externalissue

import (
	"errors"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestSyndraManualRepairMirrorLifecycle(t *testing.T) {
	ctx := t.Context()
	pool := openTestPool(t, ctx)
	q := db.New(pool)
	fx := createImporterFixture(t, ctx, pool, q)
	ws := util.UUIDToString(fx.Workspace.ID)
	expert := createImporterSharedExpert(t, ctx, pool, q, fx.Workspace.ID, fx.User.ID)
	owner := createImporterWorkspaceMember(t, ctx, pool, q, fx.Workspace.ID, "名单外开发", "")
	createImporterWorkspaceMember(t, ctx, pool, q, fx.Workspace.ID, "另一开发", "")
	f := testutil.New(pool, ws, util.UUIDToString(fx.User.ID))
	bus := events.New()
	i := Importer{Queries: q, IssueService: service.NewIssueService(q, pool, bus, analytics.NoopClient{}, service.NewTaskService(q, pool, nil, bus)), Config: Config{BugWorkspaceID: ws, WebhookToken: "fixture", BugAutomationAssignees: "only pilot"}}
	for _, change := range []string{"resolved", "closed", "owner", "version", "reopened"} {
		t.Run(change, func(t *testing.T) {
			req := BugSyncRequest{Payload: BugSyncPayload{Source: "syndra", SourceEnv: "prod", Items: []BugSyncItem{{BugID: 42, ExternalKey: "manual:" + change, EntityType: "version_bug", Title: "manual repair", Status: "active", VersionID: 42, Assignee: BugSyncPerson{Name: strPtr("名单外开发")}}}}}
			push := func() db.Issue {
				t.Helper()
				r, err := i.ImportBugSync(ctx, req)
				if err != nil {
					t.Fatal(err)
				}
				return r.Items[0].Issue
			}
			bug := push()
			if bug.AssigneeID != owner.User.ID || bugAutomationEnrolled(bug.Metadata) {
				t.Fatal("import auto-started repair")
			}
			turn := f.Task(t, util.UUIDToString(expert.ID), testutil.Cols{"runtime_id": expert.RuntimeID, "status": "completed"})
			if _, _, err := i.DelegateManualRepair(ctx, bug, expert.ID, owner.User.ID, nil, &RepairChatRequest{Text: "处理这个问题", TaskID: util.MustParseUUID(turn), CheckTurn: func(*db.Queries) error { return nil }}); err != nil {
				t.Fatal(err)
			}
			f.Exec(t, "UPDATE issue SET status='in_review' WHERE id=$1", bug.ID)
			saved := push()
			if saved.Status != "in_review" || saved.AssigneeID != expert.ID || bugAutomationEnrolled(saved.Metadata) || !strings.Contains(saved.Description.String, manualAcceptance) {
				t.Fatal("sync lost manual repair or enabled automatic pilot")
			}
			if err := q.PutBugCodeReview(ctx, db.PutBugCodeReviewParams{WorkspaceID: fx.Workspace.ID, IssueID: bug.ID, Repo: "gitee.com/example/r", MemberID: owner.User.ID, AgentID: expert.ID, Review: []byte(`{"action":"request_pr","target":"test"}`)}); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "owner":
				req.Payload.Items[0].Assignee.Name = strPtr("另一开发")
			case "version":
				req.Payload.Items[0].VersionID++
			case "reopened":
				req.Payload.Items[0].BugDetail.ReopenCount++
			default:
				req.Payload.Items[0].Status = change
			}
			after := push()
			if f.Count(t, "SELECT count(*) FROM local_syndra_code_review WHERE issue_id=$1", bug.ID) != 0 {
				t.Fatal("source change retained the old PR permission")
			}
			if after.AssigneeType.String != "member" || f.Count(t, "SELECT count(*) FROM local_syndra_manual_repair WHERE issue_id=$1", bug.ID) != 0 || f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND status='cancelled'", bug.ID) != 1 {
				t.Fatal("old manual authority/run survived", after.Status, after.AssigneeType)
			}
			if _, err := i.BranchScope(ctx, after, "git@gitee.com:example/r.git"); !errors.Is(err, ErrBranchInput) {
				t.Fatal("old owner scope remained valid", err)
			}
			if (change == "closed" || change == "resolved") && after.Status != "done" {
				t.Fatal("terminal manual Bug not closed")
			}
			req.Payload.Items[0].Status = "active"
			req.Payload.Items[0].VersionID = 42
			req.Payload.Items[0].Assignee.Name = strPtr("名单外开发")
			back := push()
			if back.AssigneeID != owner.User.ID || f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1", bug.ID) != 1 {
				t.Fatal("reopened or returned scope revived old grant")
			}
		})
	}
}
