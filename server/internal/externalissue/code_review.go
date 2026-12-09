package externalissue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const reviewAcceptance = "使用 multica-fixing-syndra-bugs。在独立 SSH worktree 的本单分支修复和验证，先通过 qtb-tech-design 调用 qtb-local-code-review 独立评审该提交。发现问题先在原飞书话题等当前负责人决定；按本人意见改后重新评审。由负责人选择交付方式：指定目标可提 PR；明确要求直合才可把本次已评审提交直接合入已确认的版本分支或 test。未选择时不发布。"

type ReviewInput struct {
	Supersedes   string `json:"supersedes,omitempty"`
	SkillVersion string `json:"skill_version"`
	Files        int    `json:"reviewable_files"`
	Head         string `json:"head"`
	SHA          string `json:"sha"`
	BaseSHA      string `json:"base_sha"`
	Report       string `json:"report"`
	Summary      string `json:"summary"`
}
type BugReview struct {
	ReviewInput
	Code           string      `json:"code"`
	Scope          BranchScope `json:"scope"`
	Branch         string      `json:"branch"`
	BranchDecision string      `json:"branch_decision"`
	Verdict        string      `json:"verdict"`
	Findings       bool        `json:"findings"`
	Action         string      `json:"action,omitempty"`
	Instruction    string      `json:"instruction,omitempty"`
	Target         string      `json:"target,omitempty"`
	Accepted       bool        `json:"risk_accepted,omitempty"`
	PRURL          string      `json:"pr_url,omitempty"`
	MergeSHA       string      `json:"merge_sha,omitempty"`
	NoticeQueued   bool        `json:"notice_queued"`
}

var reviewSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)
var conclusion = regexp.MustCompile(`(?m)^[\t *]*(?:✅|💬|❌) (APPROVE|COMMENT|REQUEST CHANGES)[\t *]*$`)
var totals = regexp.MustCompile(`Critical\s+(\d+)\s*/\s*(?:🟠 )?High\s+(\d+)\s*/\s*(?:🟡 )?Medium\s+(\d+)\s*/\s*(?:🟢 )?Low\s+(\d+)`)
var reviewSkillVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
var coverage = regexp.MustCompile("\\*\\*已审查：\\*\\*\\s*`?(\\d+)\\s*/\\s*(\\d+)")

func (in ReviewInput) Result() (string, bool, error) {
	if !reviewSHA.MatchString(in.SHA) || !reviewSHA.MatchString(in.BaseSHA) || in.SHA == in.BaseSHA || !ValidBranch(in.Head) || strings.TrimSpace(in.Summary) == "" || len(in.Summary) > 2000 || len(in.Report) > 180000 || !reviewSkillVersion.MatchString(in.SkillVersion) || !strings.Contains(in.Report, "qtb-local-code-review v"+in.SkillVersion) || !strings.HasPrefix(in.Report, "## 🔍 本地代码改动审查报告") || in.Files <= 0 {
		return "", false, ErrBranchInput
	}
	for _, section := range []string{"### 整体评价", "### 变更概要", "### 问题清单", "### 验证结果", "### 覆盖范围", "### ✅ 亮点", "**团队规范：**"} {
		if !strings.Contains(in.Report, section) {
			return "", false, ErrBranchInput
		}
	}
	_, tail, ok := strings.Cut(in.Report, "### 📊 结论")
	v := conclusion.FindAllStringSubmatch(tail, -1)
	counts := totals.FindAllStringSubmatch(tail, -1)
	c := coverage.FindStringSubmatch(in.Report)
	if !ok || len(v) != 1 || len(counts) != 1 || len(c) != 3 || c[1] != strconv.Itoa(in.Files) || c[1] != c[2] {
		return "", false, fmt.Errorf("%w: missing complete QTB review report, coverage or conclusion", ErrBranchInput)
	}
	found := false
	for _, n := range counts[0][1:] {
		value, e := strconv.Atoi(n)
		if e != nil {
			return "", false, ErrBranchInput
		}
		found = found || value > 0
	}
	return v[0][1], found, nil
}

func ReadBugReview(ctx context.Context, q *db.Queries, bug db.Issue, scope BranchScope, branch, decision string) (BugReview, bool, error) {
	var v BugReview
	row, e := q.GetBugCodeReview(ctx, db.GetBugCodeReviewParams{WorkspaceID: bug.WorkspaceID, IssueID: bug.ID, Repo: scope.Repo})
	if errors.Is(e, pgx.ErrNoRows) {
		return v, false, nil
	}
	if e != nil {
		return v, false, e
	}
	if err := json.Unmarshal(row.Review, &v); err != nil {
		return v, false, err
	}
	return v, row.AgentID == bug.AssigneeID && row.MemberID.String() == scope.Member && v.Scope == scope && v.Branch == branch && v.BranchDecision == decision, nil
}

type ReviewReply struct {
	Code, Action, Text, Target string
	Expected                   *BugReview
	Notice                     string
}

func (r BugReview) NeedsRiskAcceptance(direct bool) bool {
	return r.Findings || (r.Verdict != "APPROVE" && !(direct && r.Verdict == "COMMENT"))
}

func BugBranchOverride(ctx context.Context, q *db.Queries, bug db.Issue, s BranchScope) (string, string, error) {
	if row, err := q.GetSyndraBranchOverride(ctx, db.GetSyndraBranchOverrideParams{WorkspaceID: bug.WorkspaceID, IssueID: bug.ID, ScopeID: s.ScopeID()}); err == nil {
		if util.UUIDToString(row.MemberID) == s.Member && ValidBranch(row.Branch) {
			return row.Branch, row.DecisionID, nil
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", "", err
	}
	member, err := util.ParseUUID(s.Member)
	if err != nil {
		return "", "", err
	}
	row, err := q.GetBugBranchOverride(ctx, db.GetBugBranchOverrideParams{WorkspaceID: bug.WorkspaceID, IssueID: bug.ID, AuthorID: member, Marker: s.Marker()})
	return strings.ReplaceAll(strings.TrimSpace(strings.TrimPrefix(row.Content, "仅本单 ")), `\_`, "_"), row.ID.String(), err
}

func CurrentRepairBranch(ctx context.Context, q *db.Queries, bug db.Issue, s BranchScope) (string, string, error) {
	b, id, err := BugBranchOverride(ctx, q, bug, s)
	if !errors.Is(err, pgx.ErrNoRows) {
		return b, id, err
	}
	member, err := util.ParseUUID(s.Member)
	if err != nil {
		return "", "", err
	}
	if row, err := q.GetSyndraPersonalBranch(ctx, db.GetSyndraPersonalBranchParams{
		WorkspaceID: bug.WorkspaceID, SourceEnv: s.Env, Repo: s.Repo, VersionID: s.Version, MemberID: member,
	}); err == nil {
		if row.Status == "confirmed" && row.Branch != "" && row.DecisionID != "" {
			return row.Branch, row.DecisionID, nil
		}
		return "", "", ErrBranchInput
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", "", err
	}
	t, err := s.ExistingTicket(ctx, q, bug.WorkspaceID)
	if err != nil {
		return "", "", err
	}
	if t.Status != "done" {
		return "", "", ErrBranchInput
	}
	return ConfirmedBranch(ctx, q, t, s)
}

func applyReviewReply(ctx context.Context, q *db.Queries, bug db.Issue, user, expert pgtype.UUID, d ReviewReply) (string, error) {
	if bug.AssigneeType.String != "agent" || bug.AssigneeID != expert {
		return "", ErrBranchInput
	}
	rows, e := q.ListBugCodeReviews(ctx, db.ListBugCodeReviewsParams{WorkspaceID: bug.WorkspaceID, IssueID: bug.ID, MemberID: user, AgentID: expert})
	if e != nil {
		return "", e
	}
	if len(rows) == 0 {
		return "这张 Bug 还没有你的有效评审，不会推代码或提 PR。", errBugRouteChanged
	}
	if d.Code == "" || d.Expected == nil || d.Notice == "" {
		return "", ErrBranchInput
	}
	for _, row := range rows {
		var r BugReview
		if e := json.Unmarshal(row.Review, &r); e != nil {
			return "", e
		}
		if r.Code != d.Code {
			continue
		}
		if r != *d.Expected || !row.MessageID.Valid || row.MessageID.String != d.Notice {
			return "", ErrBranchInput
		}
		b, id, e := CurrentRepairBranch(ctx, q, bug, r.Scope)
		if e != nil && !errors.Is(e, pgx.ErrNoRows) && !errors.Is(e, ErrBranchInput) {
			return "", e
		}
		if e != nil || b != r.Branch || id != r.BranchDecision {
			return "开发分支已经变了，请在新分支上重新评审。旧决定未生效。", errBugRouteChanged
		}
		next := r
		direct := d.Action == "direct_merge" || d.Action == "accept_merge"
		if direct && (d.Target != r.Branch && d.Target != "test") {
			return "直合仅限本单已确认的版本分支或 test；其他目标请提 PR。", errBugRouteChanged
		}
		if direct && r.Action == "merged" && r.Target == d.Target {
			return fmt.Sprintf("本次修复已合入 %s：%s。", r.Target, r.MergeSHA), errBugRouteChanged
		}
		if r.Action == "opened" && (d.Action == "accept_pr" || d.Action == "request_pr") && r.Target == d.Target {
			return "这个 PR 已创建：" + r.PRURL, errBugRouteChanged
		}
		next.PRURL = ""
		next.MergeSHA = ""
		switch d.Action {
		case "hold", "accept":
			next.Action, next.Target, next.Instruction, next.Accepted = d.Action, "", "", d.Action == "accept"
		case "revise":
			if strings.TrimSpace(d.Text) == "" || len(d.Text) > 4000 {
				return "", ErrBranchInput
			}
			next.Action, next.Instruction, next.Target, next.Accepted = "revise", d.Text, "", false
		case "request_pr", "accept_pr", "direct_merge", "accept_merge":
			if !ValidBranch(d.Target) || d.Target == r.Head {
				return "", ErrBranchInput
			}
			if r.Action == "revise" {
				return "已收到修改决定，请等这轮修改重新评审后再指定 PR 分支。", errBugRouteChanged
			}
			if r.NeedsRiskAcceptance(direct) && !r.Accepted && d.Action != "accept_pr" && d.Action != "accept_merge" {
				return "这次评审有待处理事项。可以回复“按评审修”、告诉我你的改法，或明确接受风险后指定 PR 目标。", errBugRouteChanged
			}
			next.Action, next.Target = "request_pr", d.Target
			if direct {
				next.Action = "direct_merge"
			}
			next.Accepted = r.Accepted || d.Action == "accept_pr" || d.Action == "accept_merge"
		default:
			return "", ErrBranchInput
		}
		if next == r {
			if d.Action == "hold" || d.Action == "accept" {
				return "已记下，不会修改代码或提 PR。", nil
			}
			busy, e := q.HasActiveTaskForIssueAndAgent(ctx, db.HasActiveTaskForIssueAndAgentParams{IssueID: bug.ID, AgentID: expert})
			if e != nil {
				return "", e
			}
			if busy {
				return "这条决定已经记下，不会重复启动任务。", errBugRouteChanged
			}
			return "已按这条决定重新安排任务，会先检查远端是否已交付。", nil
		}
		raw, e := json.Marshal(next)
		if e != nil {
			return "", e
		}
		err := q.SetBugCodeDecision(ctx, db.SetBugCodeDecisionParams{WorkspaceID: bug.WorkspaceID, IssueID: bug.ID, Repo: row.Repo, Review: raw})
		if next.Action == "accept" {
			return "已记下你接受本次评审的风险。尚未指定目标分支，不会提 PR。", err
		}
		if next.Action == "hold" {
			return "暂不修改，也不会提 PR。", err
		}
		if next.Action == "request_pr" {
			return fmt.Sprintf("已记下：从 %s 向 %s 提 PR，只创建请求，不合并。", r.Head, d.Target), err
		}
		if next.Action == "direct_merge" {
			return fmt.Sprintf("已记下：将本次评审的提交直接合入 %s，不创建 PR。完成后回报远端结果。", d.Target), err
		}
		return "已记下你的改法，修改后会重新评审；不会自动提 PR。", err
	}
	return "", ErrBranchInput
}
