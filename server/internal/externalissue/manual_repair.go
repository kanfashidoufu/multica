package externalissue

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

const manualAcceptance = "\n\n本人委托修复：" + reviewAcceptance

type manualScope struct {
	mirroredBranchOwner
	Mate     int64  `json:"bug_assignee_mate_id"`
	Reopens  int64  `json:"bug_reopen_count"`
	Fallback string `json:"bug_assignee_fallback_reason"`
}

func (s manualScope) matches(data []byte) bool {
	var other manualScope
	return json.Unmarshal(data, &other) == nil && s == other
}

func ManualRepair(ctx context.Context, q *db.Queries, bug db.Issue) (db.LocalSyndraManualRepair, bool, error) {
	r, err := q.GetManualBugRepair(ctx, db.GetManualBugRepairParams{WorkspaceID: bug.WorkspaceID, IssueID: bug.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false, nil
	}
	var scope manualScope
	return r, err == nil && IsSyndraBug(bug) && bug.Status != "done" && bug.Status != "cancelled" &&
		bug.AssigneeType.String == "agent" && bug.AssigneeID == r.AgentID && json.Unmarshal(r.SourceScope, &scope) == nil && scope.matches(bug.Metadata), err
}

type RepairChatRequest struct {
	Text      string
	TaskID    pgtype.UUID
	CheckTurn func(*db.Queries) error
}

// All callers are bound Feishu messages. A topic identifies the issue, not the actor.
func (i *Importer) DelegateManualRepair(ctx context.Context, original db.Issue, expert, user pgtype.UUID, reviewReply *ReviewReply, request *RepairChatRequest) (db.Issue, string, error) {
	if (reviewReply == nil) == (request == nil) || request != nil && (request.CheckTurn == nil || !request.TaskID.Valid || strings.TrimSpace(request.Text) == "") {
		return original, "", ErrBranchInput
	}
	target := original
	target.AssigneeType, target.AssigneeID = util.StrToText("agent"), expert
	note := ""
	result := original
	apply := func(q *db.Queries) error {
		if request != nil {
			if err := request.CheckTurn(q); err != nil {
				return err
			}
		}
		bug, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{WorkspaceID: original.WorkspaceID, ID: original.ID})
		if err != nil {
			return err
		}
		var s manualScope
		var status struct {
			Code string `json:"bug_status"`
			Name string `json:"bug_status_name"`
		}
		_ = json.Unmarshal(bug.Metadata, &status)
		source := BugSyncItem{Status: status.Code, StatusName: status.Name}
		if !IsSyndraBug(bug) || bug.Status == "done" || bug.Status == "cancelled" || bugStateForSync(defaultBugProvider, source).terminalBySyndra || json.Unmarshal(bug.Metadata, &s) != nil || s.Version < 1 || s.Fallback != "" {
			return ErrBranchInput
		}
		txImporter := Importer{Queries: q}
		member, ok, err := txImporter.lookupUniqueMemberByName(ctx, bug.WorkspaceID, s.Name)
		if err != nil {
			return err
		}
		if !ok || member.UserID != user || projectaccess.IsGuestRole(member.Role) || (s.Schema == syndraBugV2 && (s.VerifiedMember != util.UUIDToString(user) || s.SyndraUserID == "")) {
			return ErrBranchInput
		}
		vis, err := projectaccess.ForMember(ctx, q, member)
		if err != nil {
			return err
		}
		if !vis.CanSeeProject(bug.ProjectID) {
			return ErrBranchInput
		}
		agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{WorkspaceID: bug.WorkspaceID, ID: expert})
		if err != nil {
			return err
		}
		shared, err := IsWorkspaceBugExpert(ctx, q, agent, bug.WorkspaceID)
		if err != nil {
			return err
		}
		if !shared {
			return ErrBranchInput
		}
		grant, active, err := ManualRepair(ctx, q, bug)
		if err != nil {
			return err
		}
		if reviewReply != nil {
			_, pilot := configuredBugAutomationAssignees(i.Config.BugAutomationAssignees)[s.Name]
			if !(active && grant.MemberID == user && grant.AgentID == expert) && !(pilot && bugAutomationEnrolled(bug.Metadata)) {
				return ErrBranchInput
			}
			note, err = applyReviewReply(ctx, q, bug, user, expert, *reviewReply)
			return err
		}
		if (active && grant.MemberID == user && grant.AgentID == expert) || (bugAutomationEnrolled(bug.Metadata) && bug.AssigneeType.String == "agent" && bug.AssigneeID == expert) {
			note = "专家已接手这张 Bug，不会重复启动修复。"
			return errBugRouteChanged
		}
		if bug.AssigneeType.String != "member" || bug.AssigneeID != user || bugAutomationEnrolled(bug.Metadata) {
			return ErrBranchInput
		}
		busy, err := q.HasConflictingBugRepairTask(ctx, db.HasConflictingBugRepairTaskParams{IssueID: bug.ID})
		if err != nil {
			return err
		}
		if busy {
			note = "这张 Bug 已有任务在执行，我没有另起一次修复。"
			return errBugRouteChanged
		}
		if grant.IssueID.Valid {
			if err := q.ForgetManualBugRepair(ctx, db.ForgetManualBugRepairParams{WorkspaceID: bug.WorkspaceID, IssueID: bug.ID}); err != nil {
				return err
			}
		}
		raw, err := json.Marshal(s)
		if err != nil {
			return err
		}
		if err = q.StartManualBugRepair(ctx, db.StartManualBugRepairParams{WorkspaceID: bug.WorkspaceID, IssueID: bug.ID, AgentID: expert, MemberID: user, SourceScope: raw}); err != nil {
			return err
		}
		_, err = q.CreateComment(ctx, db.CreateCommentParams{ID: dbid.NewV7(), WorkspaceID: bug.WorkspaceID, IssueID: bug.ID, AuthorType: "member", AuthorID: user, Type: "comment", Content: request.Text, SourceTaskID: request.TaskID})
		if err != nil {
			return err
		}
		result, err = q.UpdateIssue(ctx, db.UpdateIssueParams{ID: bug.ID, Description: util.StrToText(strings.TrimSuffix(bug.Description.String, manualAcceptance) + manualAcceptance), AssigneeType: target.AssigneeType, AssigneeID: expert, StartDate: bug.StartDate, DueDate: bug.DueDate, ParentIssueID: bug.ParentIssueID, ProjectID: bug.ProjectID, Stage: bug.Stage})
		note = "我已接下这张 Bug，修复任务已排队。需要选分支时会在这里问你。"
		return err
	}
	enqueue := func() error {
		_, err := i.IssueService.TaskService.EnqueueAssignedIssueTask(ctx, target, user, "", apply)
		return err
	}
	if reviewReply != nil && (reviewReply.Action == "accept" || reviewReply.Action == "hold") {
		tx, e := i.IssueService.TxStarter.Begin(ctx)
		if e != nil {
			return result, "", e
		}
		defer tx.Rollback(ctx)
		e = apply(i.Queries.WithTx(tx))
		if errors.Is(e, errBugRouteChanged) {
			return result, note, nil
		}
		if e != nil {
			return result, "", e
		}
		return result, note, tx.Commit(ctx)
	}
	err := enqueue()
	// Two repositories can be approved before the first continuation is claimed.
	// Keep both decisions on the same pending run, without racing its claim.
	if reviewReply != nil && errors.Is(err, service.ErrDuplicatePendingTask) {
		err = func() error {
			tx, err := i.IssueService.TxStarter.Begin(ctx)
			if err != nil {
				return err
			}
			defer tx.Rollback(ctx)
			q := i.Queries.WithTx(tx)
			if _, err = q.LockAgentForTaskEnqueue(ctx, expert); err != nil {
				return err
			}
			if err = apply(q); err != nil {
				return err
			}
			if _, err = q.LockQueuedManualRepair(ctx, db.LockQueuedManualRepairParams{IssueID: target.ID, AgentID: expert, OriginatorUserID: user}); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}()
		if errors.Is(err, pgx.ErrNoRows) {
			err = enqueue()
		}
	}
	if errors.Is(err, errBugRouteChanged) {
		return result, note, nil
	}
	return result, note, err
}
