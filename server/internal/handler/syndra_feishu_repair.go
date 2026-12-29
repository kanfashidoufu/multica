package handler

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/integrations/channel/engine"
	"github.com/multica-ai/multica/server/internal/integrations/lark"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type repairCandidate struct {
	Title string `json:"title"`
	Issue string `json:"issue"`
}

// Snapshots bind a model decision to the actual owner's turn, not to words
// supplied by the model. Each operation also pins the object it displayed.
func expertSnapshot(t branchChatTurn, m lark.LarkMessage, text string, scope ...string) string {
	v := append([]string{t.delivery.TaskID.String(), t.topicKey(), m.MessageID, m.ParentID, m.RootID, text}, scope...)
	b, _ := json.Marshal(v)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// Only expose titles the sender can already see. Include their ongoing manual
// repairs so repeating a request in a flat DM returns the original receipt.
func (h *Handler) repairCandidates(ctx context.Context, t branchChatTurn) ([]repairCandidate, bool, error) {
	member, err := h.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{WorkspaceID: t.ws.ID, UserID: t.user})
	if err != nil || projectaccess.IsGuestRole(member.Role) {
		return nil, false, err
	}
	hidden, err := projectaccess.ForMember(ctx, h.Queries, member)
	if err != nil {
		return nil, false, err
	}
	rows, err := h.Queries.ListFeishuRepairCandidates(ctx, db.ListFeishuRepairCandidatesParams{WorkspaceID: t.ws.ID, MemberID: t.user, AgentID: t.inst.AgentID, HiddenProjectIds: hidden.IDs()})
	if err != nil {
		return nil, false, err
	}
	items := make([]repairCandidate, 0, min(len(rows), 50))
	for _, row := range rows[:min(len(rows), 50)] {
		items = append(items, repairCandidate{Title: row.Title, Issue: service.IssueIdentifier(t.ws.IssuePrefix, row.Number)})
	}
	return items, len(rows) > 50, nil
}

// The expert interprets intent. This endpoint grounds its decision in the
// current human turn and can enqueue repair or forward follow-up instructions
// to the assigned bug task, never approving a PR or merge directly.
func (h *Handler) SyndraFeishuRepair(w http.ResponseWriter, r *http.Request) {
	t, ok := h.requireFeishuExpertTurn(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	m, creds, ok := h.currentExpertMessage(ctx, w, t)
	if !ok {
		return
	}
	text := lark.RepairRequestText(m, t.inst.BotOpenID)
	// Bind the read and write to the same words even if the message was edited.
	topic := t.topicKey()
	snapshot := expertSnapshot(t, m, text, "repair")
	var candidates []repairCandidate
	var more bool
	if topic == "" {
		var err error
		candidates, more, err = h.repairCandidates(ctx, t)
		if err != nil {
			writeError(w, 500, "暂时无法读取你负责的 Bug")
			return
		}
	}
	if r.Method == http.MethodGet {
		writeJSON(w, 200, struct {
			Topic      string            `json:"topic"`
			Text       string            `json:"text"`
			Snapshot   string            `json:"snapshot"`
			Candidates []repairCandidate `json:"candidates,omitempty"`
			Truncated  bool              `json:"truncated,omitempty"`
		}{topic, text, snapshot, candidates, more})
		return
	}
	var in struct{ Issue, Snapshot, Mode string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&in); err != nil {
		writeError(w, 400, "无法读取接单请求")
		return
	}
	if in.Mode != "" && in.Mode != "repair" && in.Mode != "followup" {
		writeError(w, 400, "无效的对话动作模式")
		return
	}
	if text == "" || in.Snapshot != snapshot {
		writeError(w, 409, "这条消息已更新，或没有本人写的文字，请重新核对")
		return
	}
	key := in.Issue
	if topic != "" {
		if key != "" && key != topic {
			writeError(w, 409, "当前话题属于 "+topic)
			return
		}
		key = topic
	}
	num, err := strconv.ParseInt(strings.TrimPrefix(key, t.ws.IssuePrefix+"-"), 10, 32)
	if err != nil || num < 1 || service.IssueIdentifier(t.ws.IssuePrefix, int32(num)) != key {
		writeError(w, 409, "还不能确定是哪张 Bug，请跟负责人核对")
		return
	}
	e := externalissue.FeishuBranchEvidence{IssueKey: key, UserText: strings.ToUpper(text)}
	if topic == "" && !e.AllowsIssue(t.ws.IssuePrefix, true) {
		writeError(w, 409, "这条消息提到了其他 Bug，请核对要处理的是哪张")
		return
	}
	if topic == "" && !slices.ContainsFunc(candidates, func(c repairCandidate) bool { return c.Issue == key }) {
		if !e.AllowsIssue(t.ws.IssuePrefix, false) {
			e.PriorOffer = strings.ToUpper(h.priorBranchOffer(ctx, t, creds, m))
			if !e.AllowsIssue(t.ws.IssuePrefix, false) {
				writeError(w, 409, "这轮私聊没有指向唯一的 Bug，请跟负责人核对")
				return
			}
		}
	}
	bug, err := h.Queries.GetIssueByNumber(ctx, db.GetIssueByNumberParams{WorkspaceID: t.ws.ID, Number: int32(num)})
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, 404, "没有找到可接手的 Bug")
		return
	}
	if err != nil {
		writeError(w, 500, "暂时无法读取 Bug")
		return
	}
	i := h.syndraBranchImporter(h.Queries)
	inst := engine.ResolvedInstallation{ID: t.inst.ID, WorkspaceID: t.ws.ID, AgentID: t.inst.AgentID}
	if in.Mode == "followup" {
		reply, fErr := h.forwardFeishuBugFollowup(ctx, t, inst, m.MessageID, bug, key, text)
		switch {
		case errors.Is(fErr, externalissue.ErrBranchInput):
			writeError(w, 409, "这张 Bug 不能同步补充说明，请核对当前负责人和任务状态")
		case errors.Is(fErr, errBranchChat), errors.Is(fErr, pgx.ErrNoRows):
			writeError(w, 409, "对话已更新，请按最新消息判断")
		case fErr != nil:
			writeError(w, 500, "暂时无法将说明同步到原 Bug")
		default:
			writeJSON(w, 200, map[string]any{"issue": key, "forwarded": true, "reply": reply})
		}
		return
	}
	updated, reply, err := i.DelegateManualRepair(ctx, bug, t.inst.AgentID, t.user, nil, &externalissue.RepairChatRequest{TaskID: t.delivery.TaskID, Text: text, CheckTurn: func(q *db.Queries) error {
		return validateBranchTurnWrite(ctx, q, inst, t.user, t.delivery.TaskID, m.MessageID)
	}})
	switch {
	case errors.Is(err, externalissue.ErrBranchInput):
		writeError(w, 409, "这张 Bug 不能接手，请核对当前负责人和任务状态")
	case errors.Is(err, errBranchChat), errors.Is(err, pgx.ErrNoRows):
		writeError(w, 409, "对话已更新，请按最新消息判断")
	case errors.Is(err, service.ErrDuplicatePendingTask):
		writeError(w, 409, "已有任务在排队，这次没有另外启动修复")
	case err != nil:
		writeError(w, 500, "暂时无法为这张 Bug 排队")
	default:
		if updated.Revision != bug.Revision {
			h.publishIssueSnapshots(ctx, []db.Issue{updated}, "member", uuidToString(t.user))
		}
		writeJSON(w, 200, map[string]string{"issue": key, "reply": reply})
	}
}

// forwardFeishuBugFollowup posts the owner's actual Feishu message as a member
// comment on the original Bug and wakes/steers the expert run so the user can
// steer, add context, retry, or refine a fix naturally from Feishu.
func (h *Handler) forwardFeishuBugFollowup(ctx context.Context, t branchChatTurn, inst engine.ResolvedInstallation, messageID string, original db.Issue, key, text string) (string, error) {
	if !externalissue.IsSyndraBug(original) || original.Status == "done" || original.Status == "cancelled" {
		return "", externalissue.ErrBranchInput
	}
	// If the bug is not yet delegated to the expert for this owner, start
	// delegation first so the follow-up message directly launches the repair.
	if original.AssigneeType.String != "agent" || original.AssigneeID != t.inst.AgentID {
		i := h.syndraBranchImporter(h.Queries)
		updated, reply, err := i.DelegateManualRepair(ctx, original, t.inst.AgentID, t.user, nil, &externalissue.RepairChatRequest{TaskID: t.delivery.TaskID, Text: text, CheckTurn: func(q *db.Queries) error {
			return validateBranchTurnWrite(ctx, q, inst, t.user, t.delivery.TaskID, messageID)
		}})
		if err != nil {
			return "", err
		}
		if updated.Revision != original.Revision {
			h.publishIssueSnapshots(ctx, []db.Issue{updated}, "member", uuidToString(t.user))
		}
		return reply, nil
	}

	// Ensure reassigned-owner takeover works seamlessly when a bug was still
	// sitting on the expert from an earlier pilot assignee (e.g. QTB-2365).
	i := h.syndraBranchImporter(h.Queries)
	if _, err := i.AutoDelegateFromOwnerComment(ctx, original, t.inst.AgentID, t.user); err != nil {
		return "", err
	}

	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	q := h.Queries.WithTx(tx)
	if err := validateBranchTurnWrite(ctx, q, inst, t.user, t.delivery.TaskID, messageID); err != nil {
		return "", err
	}
	bug, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{WorkspaceID: t.ws.ID, ID: original.ID})
	if err != nil {
		return "", err
	}
	if !externalissue.IsSyndraBug(bug) || bug.Status == "done" || bug.Status == "cancelled" || bug.AssigneeType.String != "agent" || bug.AssigneeID != t.inst.AgentID {
		return "", externalissue.ErrBranchInput
	}
	member, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{WorkspaceID: t.ws.ID, UserID: t.user})
	if err != nil {
		return "", err
	}
	if projectaccess.IsGuestRole(member.Role) {
		return "", externalissue.ErrBranchInput
	}
	vis, err := projectaccess.ForMember(ctx, q, member)
	if err != nil {
		return "", err
	}
	if !vis.CanSeeProject(bug.ProjectID) {
		return "", externalissue.ErrBranchInput
	}
	// Verify the sender is the current Syndra assignee via BranchScope check on a dummy repo URL.
	txImporter := h.syndraBranchImporter(q)
	scope, sErr := txImporter.BranchScope(ctx, bug, "https://gitee.com/example/check")
	if sErr != nil || scope.Member != uuidToString(t.user) {
		return "", externalissue.ErrBranchInput
	}

	commentID := pgtype.UUID{Bytes: uuid.NewSHA1(t.inst.ID.Bytes, []byte("syndra-followup:"+messageID)), Valid: true}
	prior, err := q.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{WorkspaceID: t.ws.ID, ID: commentID})
	if err == nil {
		if prior.IssueID != bug.ID || prior.AuthorType != "member" || prior.AuthorID != t.user || prior.DeletedAt.Valid {
			return "", externalissue.ErrBranchInput
		}
		return fmt.Sprintf("这条补充说明已同步到 %s，修复任务会按最新内容继续。", key), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	row, err := q.CreateComment(ctx, db.CreateCommentParams{
		ID: commentID, WorkspaceID: t.ws.ID, IssueID: bug.ID,
		AuthorType: "member", AuthorID: t.user, Content: text, Type: "comment", SourceTaskID: t.delivery.TaskID,
	})
	if err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	actor := uuidToString(t.user)
	comment := row.Comment()
	resp := commentToResponse(comment, nil, nil)
	resp.IssueRevision = row.IssueRevision
	h.publish(protocol.EventCommentCreated, uuidToString(t.ws.ID), "member", actor, map[string]any{
		"comment": resp, "issue_title": bug.Title, "issue_status": bug.Status, "issue_revision": row.IssueRevision,
	})
	outcomes, _ := h.triggerTasksForComment(ctx, bug, comment, nil, "member", actor, actor, nil, commentSteerRequest{})
	for _, out := range outcomes {
		if out.TargetType == "agent" && out.TargetID == uuidToString(t.inst.AgentID) && out.Status == DispatchBlocked {
			return fmt.Sprintf("已把你的要求记录到 %s，但修复专家当前未能启动（%s），请检查运行时状态或稍后重试。", key, out.ReasonCode), nil
		}
	}
	return fmt.Sprintf("已把你的要求同步到 %s，修复专家会按最新说明继续处理，完成后会在这里回复你。", key), nil
}
