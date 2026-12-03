package externalissue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const manualAcceptance = "\n\n本人委托修复：使用 multica-fixing-syndra-bugs 在本单确认分支、修复并交付到版本分支。向 test 创建 PR 后在原话题询问当前负责人；只有服务端确认本人同意该 PR 和提交后才可合入 test。"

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

// All callers are bound Feishu messages. A topic identifies the issue, not the actor.
func (i *Importer) DelegateManualRepair(ctx context.Context, original db.Issue, expert, user pgtype.UUID, approveCode string) (db.Issue, string, error) {
	target := original
	target.AssigneeType, target.AssigneeID = util.StrToText("agent"), expert
	note := ""
	result := original
	apply := func(q *db.Queries) error {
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
		if approveCode != "" {
			if !active || grant.MemberID != user || grant.AgentID != expert {
				return ErrBranchInput
			}
			reviews, err := DecodeTestReviews(grant)
			if err != nil {
				return err
			}
			for repo, r := range reviews {
				if r.Code != approveCode {
					continue
				}
				if r.Approved {
					note = "这个 test PR 已经确认过了，不会重复安排合入。"
					return errBugRouteChanged
				}
				r.Approved = true
				reviews[repo] = r
				if err = SaveTestReviews(ctx, q, grant, reviews); err != nil {
					return err
				}
				note = fmt.Sprintf("已确认 %s 的提交 %.12s。已安排专家复核检查并处理合入 test。", r.URL, r.SHA)
				return nil
			}
			return ErrBranchInput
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
		result, err = q.UpdateIssue(ctx, db.UpdateIssueParams{ID: bug.ID, Description: util.StrToText(strings.TrimSuffix(bug.Description.String, manualAcceptance) + manualAcceptance), AssigneeType: target.AssigneeType, AssigneeID: expert, StartDate: bug.StartDate, DueDate: bug.DueDate, ParentIssueID: bug.ParentIssueID, ProjectID: bug.ProjectID, Stage: bug.Stage})
		note = "我已接下这张 Bug，修复任务已排队。需要选分支时会在这里问你。"
		return err
	}
	enqueue := func() error {
		_, err := i.IssueService.TaskService.EnqueueAssignedIssueTask(ctx, target, user, "", apply)
		return err
	}
	err := enqueue()
	// Two repositories can be approved before the first continuation is claimed.
	// Keep both decisions on the same pending run, without racing its claim.
	if approveCode != "" && errors.Is(err, service.ErrDuplicatePendingTask) {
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

type ManualTestReview struct {
	Branch   string `json:"branch"`
	Decision string `json:"decision"`
	URL      string `json:"url"`
	SHA      string `json:"sha"`
	Code     string `json:"code"`
	Approved bool   `json:"approved"`
}

func DecodeTestReviews(grant db.LocalSyndraManualRepair) (map[string]ManualTestReview, error) {
	reviews := map[string]ManualTestReview{}
	err := json.Unmarshal(grant.Reviews, &reviews)
	return reviews, err
}

func SaveTestReviews(ctx context.Context, q *db.Queries, grant db.LocalSyndraManualRepair, reviews map[string]ManualTestReview) error {
	raw, err := json.Marshal(reviews)
	if err != nil {
		return err
	}
	return q.SaveManualBugReviews(ctx, db.SaveManualBugReviewsParams{WorkspaceID: grant.WorkspaceID, IssueID: grant.IssueID, Reviews: raw})
}
