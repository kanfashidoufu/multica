package handler

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/integrations/channel/engine"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func (h *Handler) recordFeishuBranch(ctx context.Context, inst engine.ResolvedInstallation, user pgtype.UUID, messageID string, ws db.Workspace, number int32, replace, once bool, repo, branch string, evidence *externalissue.FeishuBranchEvidence) (string, error) {
	const denied = "未找到你可确认的 Bug，请使用原 Bug 编号，并核对当前 Syndra 负责人。"
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	q := h.Queries.WithTx(tx)
	if evidence != nil {
		if err := validateBranchTurnWrite(ctx, q, inst, user, evidence.SourceTaskID, messageID); err != nil {
			return "", err
		}
	}
	bug, err := q.GetIssueByNumber(ctx, db.GetIssueByNumberParams{WorkspaceID: ws.ID, Number: number})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: %s", externalissue.ErrBranchInput, denied)
	}
	if err != nil {
		return "", err
	}
	if !externalissue.IsSyndraBug(bug) || bug.AssigneeID != inst.AgentID || bug.AssigneeType.String != "agent" {
		return "", fmt.Errorf("%w: %s", externalissue.ErrBranchInput, denied)
	}
	member, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{WorkspaceID: ws.ID, UserID: user})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("%w: %s", externalissue.ErrBranchInput, denied)
	}
	if err != nil {
		return "", err
	}
	vis, err := projectaccess.ForMember(ctx, q, member)
	if err != nil {
		return "", err
	}
	if !vis.CanSeeProject(bug.ProjectID) {
		return "", fmt.Errorf("%w: %s", externalissue.ErrBranchInput, denied)
	}
	// Serialize the receipt lookup with other deliveries of this message and
	// recheck the assignment after any concurrent Syndra sync.
	bug, err = q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{WorkspaceID: ws.ID, ID: bug.ID})
	if err != nil {
		return "", err
	}
	if bug.AssigneeType.String != "agent" || bug.AssigneeID != inst.AgentID || !vis.CanSeeProject(bug.ProjectID) || !externalissue.IsSyndraBug(bug) {
		return "", fmt.Errorf("%w: %s", externalissue.ErrBranchInput, denied)
	}
	text := branchComment(replace, once, repo+" "+branch)
	id := feishuBranchCommentID(inst.ID, messageID)
	ack := fmt.Sprintf("已在 %s 记下你选的分支 %s。修复任务会自动续跑，不用再去 Multica 操作。", service.IssueIdentifier(ws.IssuePrefix, number), branch)
	if once {
		ack = fmt.Sprintf("已在 %s 记下仅本单使用分支 %s（不影响你的默认版本分支）。修复任务会自动续跑。", service.IssueIdentifier(ws.IssuePrefix, number), branch)
	}
	prior, err := q.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{WorkspaceID: ws.ID, ID: id})
	if err == nil {
		if prior.IssueID != bug.ID || prior.AuthorType != "member" || prior.AuthorID != user || prior.Content != text || prior.DeletedAt.Valid {
			return "", fmt.Errorf("%w: %s", externalissue.ErrBranchInput, denied)
		}
		return ack, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var sourceTask pgtype.UUID
	if evidence != nil {
		sourceTask = evidence.SourceTaskID
	}
	row, err := q.CreateComment(ctx, db.CreateCommentParams{ID: id, WorkspaceID: ws.ID, IssueID: bug.ID, AuthorType: "member", AuthorID: user, Content: text, Type: "comment", SourceTaskID: sourceTask})
	if err != nil {
		return "", err
	}
	i := h.syndraBranchImporter(q)
	res, err := i.ApplyFeishuBranchChoice(ctx, bug, row.Comment(), replace, once, repo, branch, evidence)
	if err != nil {
		return "", err
	}
	if !res.Changed && len(res.Waiters) == 0 && !res.LegacyTicket.ID.Valid {
		return "", fmt.Errorf("%w: %s", externalissue.ErrBranchInput, denied)
	}
	var cancelled []db.AgentTaskQueue
	if res.LegacyTicket.ID.Valid {
		cancelled, err = service.StopClosedIssueWakeups(ctx, q, res.LegacyTicket)
		if err != nil {
			return "", err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	actor := uuidToString(user)
	resp := commentToResponse(row.Comment(), nil, nil)
	resp.IssueRevision = row.IssueRevision
	h.publish(protocol.EventCommentCreated, uuidToString(ws.ID), "member", actor, map[string]any{"comment": resp, "issue_title": bug.Title, "issue_status": bug.Status, "issue_revision": row.IssueRevision})
	if res.LegacyTicket.ID.Valid {
		h.publishIssueSnapshots(ctx, []db.Issue{res.LegacyTicket}, "member", actor)
	}
	if len(cancelled) > 0 {
		h.TaskService.BroadcastCancelledTasks(ctx, uuidToString(ws.ID), cancelled)
	}
	if len(res.Waiters) > 0 {
		importer := h.syndraBranchImporter(h.Queries)
		importer.ResumeBranchWaiters(ctx, res.Waiters, res.Scope, res.Branch, pgtype.UUID{})
	}
	return ack, nil
}

func branchComment(replace, once bool, choice string) string {
	if once {
		return "仅本单 " + choice
	}
	if replace {
		return "更换默认 " + choice
	}
	return "默认 " + choice
}

func feishuBranchCommentID(install pgtype.UUID, msg string) pgtype.UUID {
	return pgtype.UUID{Bytes: uuid.NewSHA1(install.Bytes, []byte("syndra-branch:"+msg)), Valid: true}
}
