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

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/integrations/channel/engine"
	"github.com/multica-ai/multica/server/internal/integrations/lark"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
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
// current human turn and can only enqueue repair, never approve a branch or PR.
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
	var in struct{ Issue, Snapshot string }
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&in); err != nil {
		writeError(w, 400, "无法读取接单请求")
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
