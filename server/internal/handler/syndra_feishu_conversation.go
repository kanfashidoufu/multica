package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/integrations/channel"
	"github.com/multica-ai/multica/server/internal/integrations/channel/engine"
	"github.com/multica-ai/multica/server/internal/integrations/lark"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type branchChatTurn struct {
	ws       db.Workspace
	user     pgtype.UUID
	inst     lark.Installation
	delivery db.ChannelTaskDelivery
}

func (t branchChatTurn) topicKey() string {
	var scope struct {
		Key string `json:"syndra_issue"`
	}
	_ = json.Unmarshal(t.delivery.Config, &scope)
	return scope.Key
}

var errBranchChat = errors.New("这项操作只适用于负责人本人和修复专家的当前飞书私聊")

// Fence a slow interpretation (including the source-message HTTP read) against
// rebinding, /clear, or a newer message before it writes a human receipt.
func validateBranchTurnWrite(ctx context.Context, q *db.Queries, inst engine.ResolvedInstallation, actor, taskID pgtype.UUID, message string) error {
	task, err := q.GetAgentTask(ctx, taskID)
	if err != nil {
		return err
	}
	if task.Status != "running" || task.OriginatorUserID != actor || task.AgentID != inst.AgentID || !task.ChatSessionID.Valid {
		return errBranchChat
	}
	d, err := q.GetChannelTaskDelivery(ctx, taskID)
	if err != nil {
		return err
	}
	b, err := q.LockChannelChatSessionBindingForContext(ctx, task.ChatSessionID)
	if err != nil {
		return err
	}
	if b.RetiredAt.Valid || b.ID != d.BindingID || b.InstallationID != inst.ID || d.InstallationID != inst.ID || d.ChatType != "p2p" || d.ChannelType != "feishu" || b.LastMessageID.String != message || d.ChannelMessageID.String != message || d.RouteRevision != b.RouteRevision || task.ChannelContextRevision.Int64 != b.ContextRevision {
		return errBranchChat
	}
	app, err := q.GetChannelInstallationInWorkspace(ctx, db.GetChannelInstallationInWorkspaceParams{WorkspaceID: inst.WorkspaceID, ID: inst.ID, ChannelType: "feishu"})
	if err != nil {
		return err
	}
	if app.AgentID != inst.AgentID || app.Status != "active" {
		return errBranchChat
	}
	u, err := q.GetChannelUserBindingByUserID(ctx, db.GetChannelUserBindingByUserIDParams{InstallationID: inst.ID, ChannelUserID: d.ChannelSenderID.String})
	if err != nil {
		return err
	}
	if u.WorkspaceID != inst.WorkspaceID || u.MulticaUserID != actor {
		return errBranchChat
	}
	return nil
}

// Neither an agent-owned web chat nor a previous DM establishes authority for
// this turn. Use the task token and its immutable Feishu delivery, then verify
// the current installation and binding before accepting an interpreted choice.
func (h *Handler) branchChatTurn(r *http.Request) (t branchChatTurn, err error) {
	ctx := r.Context()
	if r.Header.Get("X-Actor-Source") != "task_token" || h.LarkInstallations == nil || h.LarkAPIClient == nil {
		return t, errBranchChat
	}
	task, ok := h.taskFromRequestHeader(r)
	if !ok || task.Status != "running" || !task.ChatSessionID.Valid || !task.ChatInputTaskID.Valid || !task.OriginatorUserID.Valid || uuidToString(task.AgentID) != r.Header.Get("X-Agent-ID") {
		return t, errBranchChat
	}
	ws, err := h.Queries.GetWorkspaceBySlug(ctx, externalissue.ExpertWorkspace)
	if err != nil {
		return t, err
	}
	if uuidToString(ws.ID) != r.Header.Get("X-Workspace-ID") {
		return t, errBranchChat
	}
	ingested, err := h.Queries.TaskHasChannelIngestedMessages(ctx, task.ChatInputTaskID)
	if err != nil {
		return t, err
	}
	if !ingested {
		return t, errBranchChat
	}
	d, err := h.Queries.GetChannelTaskDelivery(ctx, task.ID)
	if err != nil {
		return t, err
	}
	if d.ChannelType != string(channel.TypeFeishu) || d.ChatType != string(channel.ChatTypeP2P) || d.ChannelMessageID.String == "" || d.ChannelSenderID.String == "" {
		return t, errBranchChat
	}
	b, err := h.Queries.GetChannelChatSessionBindingBySession(ctx, db.GetChannelChatSessionBindingBySessionParams{ChatSessionID: task.ChatSessionID, ChannelType: d.ChannelType})
	if err != nil {
		return t, err
	}
	if b.RetiredAt.Valid || b.ID != d.BindingID || b.InstallationID != d.InstallationID || b.RouteRevision != d.RouteRevision || !task.ChannelContextRevision.Valid || task.ChannelContextRevision.Int64 != b.ContextRevision || b.LastMessageID.String != d.ChannelMessageID.String {
		return t, errBranchChat
	}
	inst, err := h.LarkInstallations.GetInWorkspace(ctx, d.InstallationID, ws.ID)
	if err != nil {
		return t, err
	}
	if inst.Status != string(lark.InstallationActive) || inst.AgentID != task.AgentID {
		return t, errBranchChat
	}
	a, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{WorkspaceID: ws.ID, ID: inst.AgentID})
	if err != nil {
		return t, err
	}
	expert, err := externalissue.IsWorkspaceBugExpert(ctx, h.Queries, a, ws.ID)
	if err != nil {
		return t, err
	}
	if !expert {
		return t, errBranchChat
	}
	u, err := h.Queries.GetChannelUserBindingByUserID(ctx, db.GetChannelUserBindingByUserIDParams{InstallationID: inst.ID, ChannelUserID: d.ChannelSenderID.String})
	if err != nil {
		return t, err
	}
	if u.WorkspaceID != ws.ID || u.MulticaUserID != task.OriginatorUserID || u.ChannelType != d.ChannelType {
		return t, errBranchChat
	}
	if _, err = h.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{WorkspaceID: ws.ID, UserID: u.MulticaUserID}); err != nil {
		return t, err
	}
	return branchChatTurn{ws, u.MulticaUserID, inst, d}, nil
}

type branchChatOption struct {
	Snapshot string `json:"snapshot,omitempty"`
	Issue    string `json:"issue"`
	Title    string `json:"title"`
	externalissue.BranchOption
}

func (h *Handler) branchChatOptions(ctx context.Context, t branchChatTurn, specific string) ([]branchChatOption, bool, error) {
	if topic := t.topicKey(); topic != "" {
		if specific != "" && specific != topic {
			return nil, false, externalissue.ErrBranchInput
		}
		specific = topic
	}
	// Bound discovery to the member's own native waits; include consumed
	// one-shots because a manually closed legacy anchor may still lack a receipt.
	var ids []pgtype.UUID
	if specific != "" {
		n, err := strconv.ParseInt(strings.TrimPrefix(specific, t.ws.IssuePrefix+"-"), 10, 32)
		if err != nil || n < 1 || service.IssueIdentifier(t.ws.IssuePrefix, int32(n)) != specific {
			return nil, false, externalissue.ErrBranchInput
		}
		bug, err := h.Queries.GetIssueByNumber(ctx, db.GetIssueByNumberParams{WorkspaceID: t.ws.ID, Number: int32(n)})
		if errors.Is(err, pgx.ErrNoRows) {
			return []branchChatOption{}, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		if bug.AssigneeType.String == "agent" && bug.AssigneeID == t.inst.AgentID {
			ids = []pgtype.UUID{bug.ID}
		}
	} else {
		// Primary source: dedicated local_syndra_branch_wait rows.
		waitIDs, err := h.Queries.ListSyndraBranchWaitIssueIDsForMember(ctx, db.ListSyndraBranchWaitIssueIDsForMemberParams{
			WorkspaceID: t.ws.ID, AgentID: t.inst.AgentID, MemberID: t.user,
		})
		if err != nil {
			return nil, false, err
		}
		ids = append(ids, waitIDs...)
		// Legacy fallback: include any pre-upgrade issue_wakeup branch waits.
		rows, err := h.DB.Query(ctx, `SELECT i.id FROM issue i JOIN issue_wakeup w ON w.issue_id=i.id AND w.workspace_id=i.workspace_id
		WHERE i.workspace_id=$1 AND i.assignee_type='agent' AND i.assignee_id=$2 AND w.agent_id=$2 AND w.created_by=$3
		AND i.status NOT IN ('done','cancelled') AND w.disabled_at IS NULL AND w.paused_reason IS NULL AND w.timed_out_at IS NULL
		AND (w.enabled OR w.last_task_id IS NOT NULL) AND starts_with(w.instruction,$4)
		GROUP BY i.id ORDER BY max(w.created_at) DESC,i.id LIMIT 51`, t.ws.ID, t.inst.AgentID, t.user, externalissue.BranchWaitInstruction)
		if err != nil {
			return nil, false, err
		}
		legacyIDs, err := pgx.CollectRows(rows, pgx.RowTo[pgtype.UUID])
		if err != nil {
			return nil, false, err
		}
		for _, lid := range legacyIDs {
			if !slices.Contains(ids, lid) {
				ids = append(ids, lid)
			}
		}
	}
	truncated := len(ids) > 50
	i := h.syndraBranchImporter(h.Queries)
	out := []branchChatOption{}
	for _, id := range ids[:min(50, len(ids))] {
		bug, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: t.ws.ID, ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		opts, err := i.FeishuBranchOptions(ctx, bug, t.user, specific != "")
		if errors.Is(err, externalissue.ErrBranchInput) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		for _, o := range opts {
			out = append(out, branchChatOption{Issue: service.IssueIdentifier(t.ws.IssuePrefix, bug.Number), Title: bug.Title, BranchOption: o})
		}
	}
	return out, truncated, nil
}

// priorBranchOffer only reads an immediately preceding, recent message by
// this bot in the same DM. An old offer, another sender or a forwarded card
// must not turn a context-free "yes" into a branch decision.
func (h *Handler) priorBranchOffer(ctx context.Context, t branchChatTurn, creds lark.InstallationCredentials, current lark.LarkMessage) string {
	ms, err := strconv.ParseInt(current.CreateTime, 10, 64)
	if err != nil || ms <= 0 {
		return ""
	}
	params := lark.ListMessagesParams{ChatID: lark.ChatID(t.delivery.ChannelChatID), PageSize: 8, EndTime: ms/1000 + 1}
	if t.topicKey() != "" {
		source := lark.TaskSource(t.delivery)
		if source == nil || source.ThreadID == "" {
			return "" // A flat quote cannot prove the preceding offer in a particular topic.
		}
		params.ChatID, params.ThreadID = lark.ChatID(source.ChatID), source.ThreadID
	}
	quote := current.ParentID
	if quote == current.RootID {
		quote = ""
	}
	return h.recentFeishuOffer(ctx, creds, params, t.inst, current.MessageID, ms, quote)
}

func (h *Handler) recentFeishuOffer(ctx context.Context, creds lark.InstallationCredentials, params lark.ListMessagesParams, bot lark.Installation, messageID string, ms int64, quoted string) string {
	items, err := h.LarkAPIClient.ListChatMessages(ctx, creds, params)
	if err != nil {
		return ""
	}
	idx := slices.IndexFunc(items, func(m lark.LarkMessage) bool { return m.MessageID == messageID })
	if idx < 0 || idx+1 >= len(items) {
		return ""
	}
	prev := items[idx+1]
	at, err := strconv.ParseInt(prev.CreateTime, 10, 64)
	if err != nil || at > ms || ms-at > int64(30*time.Minute/time.Millisecond) || (quoted != "" && prev.MessageID != quoted) || prev.Deleted || prev.UpperMessageID != "" || prev.SenderType != "app" || prev.SenderID == "" || (prev.SenderID != bot.AppID && prev.SenderID != bot.BotOpenID) {
		return ""
	}
	text, _ := lark.PriorBranchOfferText(prev.MessageType, prev.Content)
	return text
}

func (h *Handler) requireFeishuExpertTurn(w http.ResponseWriter, r *http.Request) (branchChatTurn, bool) {
	t, err := h.branchChatTurn(r)
	if err != nil {
		if errors.Is(err, errBranchChat) || errors.Is(err, pgx.ErrNoRows) || errors.Is(err, lark.ErrInstallationNotFound) {
			writeError(w, 403, errBranchChat.Error())
		} else {
			writeError(w, 500, "无法核对飞书私聊身份")
		}
		return t, false
	}
	return t, true
}

func (h *Handler) SyndraFeishuConversation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	t, ok := h.requireFeishuExpertTurn(w, r)
	if !ok {
		return
	}
	var in struct {
		Issue, Repo, Branch, Snapshot string
		Replace, Once                 bool
	}
	in.Issue = r.URL.Query().Get("issue")
	if r.Method != http.MethodGet {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&in); err != nil || in.Snapshot == "" || !externalissue.ValidBranch(in.Branch) {
			writeError(w, 400, "缺少本轮选择或有效分支")
			return
		}
	}
	if topic := t.topicKey(); topic != "" && in.Issue != "" && in.Issue != topic {
		writeError(w, 409, "当前讨论属于 "+topic)
		return
	}
	m, creds, ok := h.currentExpertMessage(ctx, w, t)
	if !ok {
		return
	}
	text := lark.RepairRequestText(m, t.inst.BotOpenID)
	options, more, err := h.branchChatOptions(ctx, t, in.Issue)
	if err != nil {
		branchError(w, err)
		return
	}
	prior := h.priorBranchOffer(ctx, t, creds, m)
	for i := range options {
		o := &options[i]
		o.Snapshot = expertSnapshot(t, m, text, "branch", o.Issue, o.Repo, o.Scope, strings.Join(o.Candidates, "\x00"), prior)
	}
	if r.Method == http.MethodGet {
		writeJSON(w, 200, map[string]any{"text": text, "prior_offer": prior, "topic": t.topicKey(), "options": options, "truncated": more})
		return
	}
	num, err := strconv.ParseInt(strings.TrimPrefix(in.Issue, t.ws.IssuePrefix+"-"), 10, 32)
	if err != nil || num < 1 || service.IssueIdentifier(t.ws.IssuePrefix, int32(num)) != in.Issue || text == "" {
		writeError(w, 409, "没有可核对的原单或本人消息")
		return
	}
	e := &externalissue.FeishuBranchEvidence{UserText: text, IssueKey: in.Issue, SourceTaskID: t.delivery.TaskID}
	if t.topicKey() == "" && !e.AllowsIssue(t.ws.IssuePrefix, true) {
		writeError(w, 409, "消息与所选任务不一致")
		return
	}
	for _, o := range options {
		if o.Issue == in.Issue && o.Repo == in.Repo && o.Snapshot == in.Snapshot {
			e.Scope = o.Scope
			break
		}
	}
	if e.Scope == "" {
		// A successful first write can consume the wait before the caller gets
		// its response. Only replay this exact turn's already-written receipt.
		bug, err := h.Queries.GetIssueByNumber(ctx, db.GetIssueByNumberParams{WorkspaceID: t.ws.ID, Number: int32(num)})
		if err == nil {
			c, err := h.Queries.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{WorkspaceID: t.ws.ID, ID: feishuBranchCommentID(t.inst.ID, m.MessageID)})
			if err == nil && c.IssueID == bug.ID && c.AuthorType == "member" && c.AuthorID == t.user && c.SourceTaskID == t.delivery.TaskID && !c.DeletedAt.Valid && c.Content == branchComment(in.Replace, in.Once, in.Repo+" "+in.Branch) {
				writeJSON(w, 200, map[string]any{"confirmed": true, "reply": "这条分支选择已经记录。"})
				return
			}
		}
		writeError(w, 409, "候选或本轮消息已更新，请重新读取")
		return
	}
	reply, err := h.recordFeishuBranch(ctx, engine.ResolvedInstallation{ID: t.inst.ID, WorkspaceID: t.ws.ID, AgentID: t.inst.AgentID, Active: true}, t.user, m.MessageID, t.ws, int32(num), in.Replace, in.Once, in.Repo, in.Branch, e)
	if err != nil {
		if errors.Is(err, errBranchChat) {
			writeError(w, 409, "对话已更新，请根据最新的本人消息重新判断")
			return
		}
		branchError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"confirmed": true, "reply": reply})
}

func (h *Handler) currentExpertMessage(ctx context.Context, w http.ResponseWriter, t branchChatTurn) (lark.LarkMessage, lark.InstallationCredentials, bool) {
	var rows []lark.LarkMessage
	creds, err := t.inst.Credentials(h.LarkInstallations)
	if err == nil {
		rows, err = h.LarkAPIClient.GetMessage(ctx, creds, t.delivery.ChannelMessageID.String)
	}
	if err != nil {
		writeError(w, 503, "暂时无法核实这条飞书消息，请稍后重试")
		return lark.LarkMessage{}, creds, false
	}
	if len(rows) == 1 {
		m := rows[0]
		if m.MessageID == t.delivery.ChannelMessageID.String && !m.Deleted && m.UpperMessageID == "" && m.SenderType == "user" && m.SenderID == t.delivery.ChannelSenderID.String {
			return m, creds, true
		}
	}
	writeError(w, 403, errBranchChat.Error())
	return lark.LarkMessage{}, creds, false
}
