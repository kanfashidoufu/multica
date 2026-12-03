package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/giteepr"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func (h *Handler) registerBugCodeReview(ctx context.Context, bug db.Issue, scope externalissue.BranchScope, branch, decision, key string, taskID pgtype.UUID, in externalissue.ReviewInput) (externalissue.BugReview, error) {
	var none externalissue.BugReview
	verdict, findings, err := in.Result()
	if err != nil {
		return none, err
	}
	if decision == "" || in.Head == branch || !giteepr.IsTaskBranch(in.Head, key) {
		return none, externalissue.ErrBranchInput
	}
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return none, err
	}
	defer tx.Rollback(ctx)
	q := h.Queries.WithTx(tx)
	current, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{WorkspaceID: bug.WorkspaceID, ID: bug.ID})
	if err != nil {
		return none, err
	}
	ws, err := q.GetWorkspace(ctx, bug.WorkspaceID)
	if err != nil {
		return none, err
	}
	if ws.Slug != externalissue.ExpertWorkspace || current.Revision != bug.Revision || current.AssigneeID != bug.AssigneeID || current.Status == "done" || current.Status == "cancelled" || !externalissue.IsSyndraBug(current) || !slices.ContainsFunc(parseWorkspaceRepos(ws.Repos), func(r RepoData) bool { return scope.MatchesRepoURL(r.URL) }) {
		return none, externalissue.ErrBranchInput
	}
	task, err := q.GetAgentTask(ctx, taskID)
	if err != nil {
		return none, err
	}
	if task.Status != "running" || task.IssueID != current.ID || task.AgentID != current.AssigneeID || task.OriginatorUserID.String() != scope.Member {
		return none, externalissue.ErrBranchInput
	}
	b, id, err := externalissue.CurrentRepairBranch(ctx, q, current, scope)
	if err != nil {
		return none, err
	}
	if b != branch || id != decision {
		return none, externalissue.ErrBranchInput
	}
	old, ok, err := externalissue.ReadBugReview(ctx, q, current, scope, branch, decision)
	if err != nil {
		return none, err
	}
	if ok && old.ReviewInput == in {
		return old, nil
	}
	if (ok && (old.Action != "revise" || in.Supersedes != old.Code)) || (!ok && in.Supersedes != "") {
		return none, fmt.Errorf("%w: a changed candidate needs the owner's revision instruction for the current review", externalissue.ErrBranchInput)
	}
	r := externalissue.BugReview{ReviewInput: in, Scope: scope, Branch: branch, BranchDecision: decision, Code: strings.ReplaceAll(uuid.NewString(), "-", "")[:12], Verdict: verdict, Findings: findings}
	member := parseUUID(scope.Member)
	changed := current.Status != "in_review"
	if changed {
		current, err = q.UpdateIssue(ctx, db.UpdateIssueParams{ID: current.ID, Status: util.StrToText("in_review"), AssigneeType: current.AssigneeType, AssigneeID: current.AssigneeID, StartDate: current.StartDate, DueDate: current.DueDate, ParentIssueID: current.ParentIssueID, ProjectID: current.ProjectID, Stage: current.Stage})
		if err != nil {
			return none, err
		}
	}
	next := "没有待改项。需要提 PR 时告诉我目标，比如“提 PR 到 test”。"
	if findings || verdict != "APPROVE" {
		next = "你可以回复“按评审修”“我的改法：……”或“暂不改”。如果决定保留这些风险，只提 PR，可以说“接受风险，提 PR 到 release”（换成实际目标）。没有你的决定，不会修改或提 PR。"
	}
	body := fmt.Sprintf("**代码评审：%s**\n%s · 提交 %s\n\n%s\n\n%s\n评审编号：%s", verdict, scope.Repo, in.SHA[:12], in.Summary, next, r.Code)
	// A platform receipt is visible in the issue timeline without the normal
	// comment fanout parsing mentions in potentially untrusted review output.
	row, err := q.CreateComment(ctx, db.CreateCommentParams{ID: dbid.NewV7(), WorkspaceID: ws.ID, IssueID: bug.ID, AuthorType: "system", AuthorID: pgtype.UUID{Valid: true}, Type: "comment", SourceTaskID: taskID, Content: fmt.Sprintf("代码评审记录 %s · %s · %s\n\n%s", r.Code, scope.Repo, in.SHA, in.Report)})
	if err != nil {
		return none, err
	}
	details, _ := json.Marshal(map[string]string{"reason": "syndra_code_review", "repo": scope.Repo, "code": r.Code, "comment_id": uuidToString(row.ID)})
	var notify inbox.Deferred
	_, inserted, err := inbox.Deliver(ctx, q, &notify, inbox.Notification{IssueStatus: &current.Status, Params: db.CreateInboxItemParams{ID: dbid.NewV7(), WorkspaceID: ws.ID, IssueID: bug.ID, RecipientType: "member", RecipientID: member, Type: "mentioned", Severity: "action_required", Title: bug.Title, Body: util.StrToText(body), ActorType: util.StrToText("agent"), ActorID: bug.AssigneeID, Details: details}})
	if err != nil {
		return none, err
	}
	r.NoticeQueued = inserted
	raw, err := json.Marshal(r)
	if err != nil {
		return none, err
	}
	if err = q.PutBugCodeReview(ctx, db.PutBugCodeReviewParams{WorkspaceID: ws.ID, IssueID: bug.ID, Repo: scope.Repo, MemberID: member, AgentID: bug.AssigneeID, Review: raw}); err != nil {
		return none, err
	}
	if err = tx.Commit(ctx); err != nil {
		return none, err
	}
	if changed {
		current.Revision = row.IssueRevision
		h.publishIssueSnapshots(ctx, []db.Issue{current}, "agent", uuidToString(bug.AssigneeID))
	}
	resp := commentToResponse(row.Comment(), nil, nil)
	resp.IssueRevision = row.IssueRevision
	h.publish(protocol.EventCommentCreated, uuidToString(ws.ID), "system", "", map[string]any{"comment": resp, "issue_title": bug.Title, "issue_status": current.Status, "issue_revision": row.IssueRevision})
	notify.Flush(h.Bus)
	return r, nil
}
