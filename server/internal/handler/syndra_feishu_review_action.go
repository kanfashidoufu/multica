package handler

import (
	"encoding/json"
	"errors"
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
)

type expertReviewChoice struct {
	Issue      string `json:"issue"`
	Snapshot   string `json:"snapshot"`
	Action     string `json:"action"`
	Target     string `json:"target"`
	AcceptRisk bool   `json:"accept_risk"`
}

type expertReviewOption struct {
	Code     string `json:"code"`
	Repo     string `json:"repo"`
	Branch   string `json:"version_branch"`
	SHA      string `json:"sha"`
	Summary  string `json:"summary"`
	Verdict  string `json:"verdict"`
	Findings bool   `json:"findings"`
	Action   string `json:"action"`
	Target   string `json:"target"`
	Snapshot string `json:"snapshot,omitempty"`
	Accepted bool   `json:"risk_accepted"`
	PRURL    string `json:"pr_url,omitempty"`
	MergeSHA string `json:"merge_sha,omitempty"`
}

func (in expertReviewChoice) decision(v externalissue.BugReview, text string) (*externalissue.ReviewReply, bool) {
	d := &externalissue.ReviewReply{Code: v.Code, Action: in.Action}
	switch in.Action {
	case "revise", "hold", "accept":
		if in.Target != "" || in.AcceptRisk {
			return nil, false
		}
		if in.Action == "revise" {
			if len(text) > 4000 {
				return nil, false
			}
			d.Text = text
		}
	case "request_pr", "direct_merge":
		d.Target = in.Target
		if d.Target == "@version" {
			d.Target = v.Branch
		}
		if !externalissue.ValidBranch(d.Target) || d.Target == v.Head || (in.Action == "direct_merge" && d.Target != "test" && d.Target != v.Branch) {
			return nil, false
		}
		if in.AcceptRisk {
			if in.Action == "direct_merge" {
				d.Action = "accept_merge"
			} else {
				d.Action = "accept_pr"
			}
		}
	default:
		return nil, false
	}
	return d, true
}

var errRecordedReview = errors.New("review reply already recorded")

// No natural-language command is parsed here. The agent interprets its
// current Feishu turn; the server owns identity, scope and the write receipt.
func (h *Handler) SyndraFeishuReview(w http.ResponseWriter, r *http.Request) {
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
	var in expertReviewChoice
	if r.Method == http.MethodGet {
		in.Issue = r.URL.Query().Get("issue")
	} else if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil || text == "" || in.Snapshot == "" {
		writeError(w, 400, "缺少本轮本人消息或评审快照")
		return
	}
	if topic := t.topicKey(); topic != "" {
		if in.Issue != "" && in.Issue != topic {
			writeError(w, 409, "当前话题属于 "+topic)
			return
		}
		in.Issue = topic
	}
	num, e := strconv.ParseInt(strings.TrimPrefix(in.Issue, t.ws.IssuePrefix+"-"), 10, 32)
	if e != nil || num < 1 || service.IssueIdentifier(t.ws.IssuePrefix, int32(num)) != in.Issue {
		writeError(w, 409, "请先确定是哪张 Bug")
		return
	}
	ev := externalissue.FeishuBranchEvidence{UserText: strings.ToUpper(text), IssueKey: in.Issue}
	if t.topicKey() == "" && !ev.AllowsIssue(t.ws.IssuePrefix, true) {
		writeError(w, 409, "当前消息指向其他任务")
		return
	}
	bug, e := h.Queries.GetIssueByNumber(ctx, db.GetIssueByNumberParams{WorkspaceID: t.ws.ID, Number: int32(num)})
	if errors.Is(e, pgx.ErrNoRows) || e == nil && (!externalissue.IsSyndraBug(bug) || bug.AssigneeType.String != "agent" || bug.AssigneeID != t.inst.AgentID || bug.Status == "done" || bug.Status == "cancelled") {
		writeError(w, 409, "没有可处理的评审")
		return
	}
	if e != nil {
		branchError(w, e)
		return
	}
	member, e := h.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{WorkspaceID: t.ws.ID, UserID: t.user})
	if e != nil {
		branchError(w, e)
		return
	}
	vis, e := projectaccess.ForMember(ctx, h.Queries, member)
	if e != nil {
		branchError(w, e)
		return
	}
	if projectaccess.IsGuestRole(member.Role) || !vis.CanSeeProject(bug.ProjectID) {
		writeError(w, 403, "不能访问当前评审")
		return
	}
	rows, e := h.Queries.ListBugCodeReviews(ctx, db.ListBugCodeReviewsParams{WorkspaceID: t.ws.ID, IssueID: bug.ID, MemberID: t.user, AgentID: t.inst.AgentID})
	if e != nil {
		branchError(w, e)
		return
	}
	i := h.syndraBranchImporter(h.Queries)
	prior := h.priorBranchOffer(ctx, t, creds, m)
	var selected externalissue.BugReview
	var selectedNotice string
	options := []expertReviewOption{}
	var binding struct {
		Root string `json:"syndra_root"`
	}
	_ = json.Unmarshal(t.delivery.Config, &binding)
	for _, row := range rows {
		if row.InstallationID != t.inst.ID || !row.MessageID.Valid {
			continue
		}
		var v externalissue.BugReview
		if err := json.Unmarshal(row.Review, &v); err != nil {
			branchError(w, err)
			return
		}
		scope, err := i.BranchScope(ctx, bug, "https://"+row.Repo)
		if errors.Is(err, externalissue.ErrBranchInput) {
			continue
		}
		if err != nil {
			branchError(w, err)
			return
		}
		if scope.Member != uuidToString(t.user) || scope != v.Scope {
			continue
		}
		branch, id, err := externalissue.CurrentRepairBranch(ctx, h.Queries, bug, scope)
		if errors.Is(err, externalissue.ErrBranchInput) || errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			branchError(w, err)
			return
		}
		if branch != v.Branch || id != v.BranchDecision {
			continue
		}
		o := expertReviewOption{Code: v.Code, Repo: row.Repo, Branch: branch, SHA: v.SHA, Summary: v.Summary, Verdict: v.Verdict, Findings: v.Findings, Action: v.Action, Target: v.Target, Accepted: v.Accepted, PRURL: v.PRURL, MergeSHA: v.MergeSHA}
		// A stale quote of a previous review notice stays read-only for clarification.
		// Normal replies in the Bug's own topic thread, direct DMs, quotes of the
		// current review notice, or replies to a verified recent bot follow-up can act.
		recentNonReviewFollowup := t.topicKey() != "" && binding.Root != "" && m.RootID == binding.Root && prior != "" && !strings.Contains(prior, "评审编号：")
		if text != "" && (m.ParentID == "" || m.ParentID == binding.Root || m.ParentID == row.MessageID.String || strings.Contains(prior, v.Code) || recentNonReviewFollowup) {
			o.Snapshot = expertSnapshot(t, m, text, "review", in.Issue, row.Repo, v.Code, v.SHA, id, row.MessageID.String, v.Action, v.Target, strconv.FormatBool(v.Accepted), prior)
		}
		options = append(options, o)
		if o.Snapshot != "" && o.Snapshot == in.Snapshot {
			selected = v
			selectedNotice = row.MessageID.String
		}
	}
	if r.Method == http.MethodGet {
		writeJSON(w, 200, map[string]any{"text": text, "prior_offer": prior, "issue": in.Issue, "reviews": options})
		return
	}
	// Persist exactly one interpretation of a message even across retries or
	// conflicting tool calls. Never store model-authored text as a member quote.
	receipt := pgtype.UUID{Bytes: uuid.NewSHA1(t.inst.ID.Bytes, []byte("syndra-review:"+m.MessageID)), Valid: true}
	raw, _ := json.Marshal(in)
	labels := map[string]string{"revise": "继续修改", "hold": "暂缓", "accept": "仅接受风险", "request_pr": "提 PR", "direct_merge": "直接合入"}
	label := labels[in.Action]
	if in.Target == "@version" {
		label += "：本单版本分支"
	} else if in.Target != "" {
		label += "：" + in.Target
	}
	if in.AcceptRisk {
		label += "（接受当前风险）"
	}
	content := "飞书评审决定：" + label + "\n负责人原话：" + text + "\n\n<!-- syndra-review-turn:" + expertSnapshot(t, m, text, string(raw)) + " -->"
	checkReceipt := func(q *db.Queries) error {
		c, err := q.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{WorkspaceID: t.ws.ID, ID: receipt})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if c.IssueID == bug.ID && c.SourceTaskID == t.delivery.TaskID && c.AuthorType == "system" && !c.DeletedAt.Valid && c.Content == content {
			return errRecordedReview
		}
		return errBranchChat
	}
	ack := func() {
		writeJSON(w, 200, map[string]any{"recorded": true, "reply": "这条评审决定已记录，不会重复执行。"})
	}
	if e := checkReceipt(h.Queries); e != nil {
		if errors.Is(e, errRecordedReview) {
			ack()
		} else if errors.Is(e, errBranchChat) {
			writeError(w, 409, "这条消息已用于另一项决定")
		} else {
			branchError(w, e)
		}
		return
	}
	if selected.Code == "" {
		writeError(w, 409, "评审或消息已变化，请重新核对当前评审")
		return
	}
	d, ok := in.decision(selected, text)
	if !ok {
		writeError(w, 400, "评审动作和目标不匹配")
		return
	}
	d.Expected, d.Notice = &selected, selectedNotice
	// A stale message sent before this review was delivered is not a decision
	// about it, even if the chat worker happened to run later.
	notice, err := h.LarkAPIClient.GetMessage(ctx, creds, selectedNotice)
	if err != nil {
		writeError(w, 503, "暂时无法核实评审通知")
		return
	}
	sent, e := strconv.ParseInt(m.CreateTime, 10, 64)
	if e != nil || len(notice) != 1 || notice[0].MessageID != selectedNotice || notice[0].Deleted || notice[0].SenderType != "app" || notice[0].SenderID == "" || !slices.Contains([]string{t.inst.AppID, t.inst.BotOpenID}, notice[0].SenderID) {
		writeError(w, 409, "无法核实本轮评审通知")
		return
	}
	at, e := strconv.ParseInt(notice[0].CreateTime, 10, 64)
	if e != nil || at <= 0 || sent < at {
		writeError(w, 409, "这条消息早于当前评审")
		return
	}
	inst := engine.ResolvedInstallation{ID: t.inst.ID, WorkspaceID: t.ws.ID, AgentID: t.inst.AgentID}
	_, reply, err := i.DelegateManualRepair(ctx, bug, t.inst.AgentID, t.user, d, &externalissue.RepairChatRequest{TaskID: t.delivery.TaskID, Text: text, CheckTurn: func(q *db.Queries) error {
		if err := validateBranchTurnWrite(ctx, q, inst, t.user, t.delivery.TaskID, m.MessageID); err != nil {
			return err
		}
		if err := checkReceipt(q); err != nil {
			return err
		}
		_, err := q.CreateComment(ctx, db.CreateCommentParams{ID: receipt, WorkspaceID: t.ws.ID, IssueID: bug.ID, AuthorType: "system", AuthorID: pgtype.UUID{Valid: true}, Type: "comment", Content: content, SourceTaskID: t.delivery.TaskID})
		return err
	}})
	if errors.Is(err, errRecordedReview) {
		ack()
		return
	}
	if err != nil {
		if errors.Is(err, errBranchChat) || errors.Is(err, externalissue.ErrBranchInput) || errors.Is(err, service.ErrDuplicatePendingTask) {
			writeError(w, 409, "当前决定未生效，请重新核对原话题、负责人和评审")
		} else {
			branchError(w, err)
		}
		return
	}
	receiptState := checkReceipt(h.Queries)
	if receiptState != nil && !errors.Is(receiptState, errRecordedReview) {
		branchError(w, receiptState)
		return
	}
	writeJSON(w, 200, map[string]any{"issue": in.Issue, "recorded": errors.Is(receiptState, errRecordedReview), "reply": reply})
}
