package externalissue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

// A native issue supplies both durable human comments and a condition that
// other issues can wait on. Its unique external origin elects one question
// even when several agents on different daemons reach discovery together.
type BranchScope struct {
	Workspace string `json:"workspace"`
	Env       string `json:"env"`
	Repo      string `json:"repo"`
	Version   int64  `json:"version"`
	Member    string `json:"member"`
}

const scopePrefix = "<!-- syndra-branch-scope:"
const BranchDecisionKey = "syndra_branch_decision"
const BranchWaitInstruction = "Resume the Syndra bug after personal branch confirmation. Re-read its current assignee and resolve the branch again before editing or merging. "

var ErrBranchInput = errors.New("invalid Syndra branch context")

// Withdraw only this integration's waits. The importer holds the issue lock
// while changing its source scope; unrelated user-created wakeups survive.
func cancelBranchWaits(ctx context.Context, tx pgx.Tx, issue db.Issue, marker string) ([]db.AgentTaskQueue, error) {
	q := db.New(tx)
	if marker == "" {
		if err := q.DeleteSyndraBranchWaitsForIssue(ctx, db.DeleteSyndraBranchWaitsForIssueParams{WorkspaceID: issue.WorkspaceID, IssueID: issue.ID}); err != nil {
			return nil, err
		}
	} else if id, ok := scopeIDFromMarker(marker); ok {
		if err := q.DeleteSyndraBranchWaitForIssueScope(ctx, db.DeleteSyndraBranchWaitForIssueScopeParams{WorkspaceID: issue.WorkspaceID, ScopeID: id, IssueID: issue.ID}); err != nil {
			return nil, err
		}
	}
	rows, err := tx.Query(ctx, `UPDATE issue_wakeup SET enabled=false,disabled_at=coalesce(disabled_at,now()),updated_at=now()
		WHERE workspace_id=$1 AND issue_id=$2 AND system_rule IS NULL AND condition->>'type'='other_issue'
		AND starts_with(instruction,$3) AND ($4='' OR instruction=$3||$4)
		AND (enabled OR last_task_id IS NOT NULL) RETURNING id`, issue.WorkspaceID, issue.ID, BranchWaitInstruction, marker)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[pgtype.UUID])
	if err != nil {
		return nil, err
	}
	var cancelled []db.AgentTaskQueue
	for _, id := range ids {
		if err := q.DiscardWakeupReceipts(ctx, id); err != nil {
			return nil, err
		}
		tasks, err := q.CancelUnstartedWakeupTasks(ctx, util.UUIDToString(id))
		if err != nil {
			return nil, err
		}
		cancelled = append(cancelled, tasks...)
	}
	return cancelled, nil
}

func scopeIDFromMarker(marker string) (pgtype.UUID, bool) {
	raw, ok := strings.CutPrefix(marker, "[syndra-branch:")
	if !ok {
		return pgtype.UUID{}, false
	}
	raw, ok = strings.CutSuffix(raw, "]")
	if !ok {
		return pgtype.UUID{}, false
	}
	id, err := util.ParseUUID(raw)
	return id, err == nil
}

func (i *Importer) EndBranchWait(ctx context.Context, issue db.Issue, scope BranchScope) error {
	tx, err := i.IssueService.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	cancelled, err := cancelBranchWaits(ctx, tx, issue, scope.Marker())
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	i.publishCancelledBugTasks(ctx, issue, cancelled)
	return nil
}

func (i *Importer) publishCancelledBugTasks(ctx context.Context, issue db.Issue, cancelled []db.AgentTaskQueue) {
	if len(cancelled) > 0 && i.IssueService.TaskService != nil {
		i.IssueService.TaskService.BroadcastCancelledTasks(ctx, util.UUIDToString(issue.WorkspaceID), cancelled)
	}
}

type mirroredBranchOwner struct {
	Schema         string `json:"sync_schema_version"`
	SyndraUserID   string `json:"bug_assignee_syndra_user_id"`
	VerifiedMember string `json:"bug_verified_member_id"`
	Name           string `json:"bug_assignee_name"`
	Env            string `json:"sync_source_env"`
	Version        int64  `json:"bug_version_id"`
}

func sourceBranchScopeChanged(before, after []byte) bool {
	var old, next mirroredBranchOwner
	return json.Unmarshal(before, &old) != nil || json.Unmarshal(after, &next) != nil || old != next
}

// A waiting run has nobody in the foreground to report a changed assignment.
// Make its handoff visible without starting the old agent or moving its PR.
func branchHandoffNotice(ctx context.Context, q *db.Queries, issue db.Issue, reviewerID pgtype.UUID) (db.InboxItem, error) {
	var kind, body string
	switch issue.Status {
	case "in_review":
		kind = "review_requested"
		body = "Syndra 负责人或版本已变更。请在任务中审核已有修改，确认后按新分支决定继续。"
	case "blocked":
		kind = "agent_blocked"
		body = "Syndra 负责人或版本已变更，原分支等待已停止。请在任务中接手并按当前负责人的分支决定恢复，已有提交和 PR 保留。"
	default:
		return db.InboxItem{}, nil
	}
	if !reviewerID.Valid {
		return db.InboxItem{}, nil
	}
	item, err := q.CreateInboxItem(ctx, db.CreateInboxItemParams{
		ID: dbid.NewV7(), WorkspaceID: issue.WorkspaceID, IssueID: issue.ID, RecipientType: "member", RecipientID: reviewerID,
		Type: kind, Severity: "action_required", Title: issue.Title,
		Body:    util.StrToText(body),
		Details: []byte(`{"reason":"syndra_branch_scope_changed"}`),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.InboxItem{}, nil
	}
	return item, err
}

func (s BranchScope) origin() pgtype.UUID {
	data, _ := json.Marshal(s)
	return sourceOriginID("multica:syndra:personal-branch:v1", "", "", string(data))
}

func (s BranchScope) ScopeID() pgtype.UUID { return s.origin() }

func (s BranchScope) Marker() string { return "[syndra-branch:" + util.UUIDToString(s.origin()) + "]" }

func EncodeBranchCandidates(candidates []string) []byte {
	seen := make(map[string]struct{}, len(candidates))
	clean := make([]string, 0, len(candidates))
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c == "" || !ValidBranch(c) {
			continue
		}
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		clean = append(clean, c)
	}
	raw, _ := json.Marshal(clean)
	return raw
}

func DecodeBranchCandidates(raw []byte) []string {
	var list []string
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, c := range list {
		if ValidBranch(c) {
			out = append(out, c)
		}
	}
	return out
}

// ResolveOrSeedPersonalBranch reads or initializes the personal version branch
// decision in local_syndra_personal_branch without creating a separate task card.
// Historical confirmed legacy tickets are transparently migrated on first read.
func (i *Importer) ResolveOrSeedPersonalBranch(ctx context.Context, bug db.Issue, s BranchScope, candidates []string, missingDecision string) (db.LocalSyndraPersonalBranch, bool, error) {
	wsID, err := util.ParseUUID(s.Workspace)
	if err != nil {
		return db.LocalSyndraPersonalBranch{}, false, err
	}
	memberID, err := util.ParseUUID(s.Member)
	if err != nil {
		return db.LocalSyndraPersonalBranch{}, false, err
	}
	encoded := EncodeBranchCandidates(candidates)
	row, err := i.Queries.GetSyndraPersonalBranch(ctx, db.GetSyndraPersonalBranchParams{
		WorkspaceID: wsID, SourceEnv: s.Env, Repo: s.Repo, VersionID: s.Version, MemberID: memberID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// Read-only compatibility migration for previously confirmed legacy confirmation tickets.
		if ticket, tErr := s.ExistingTicket(ctx, i.Queries, wsID); tErr == nil {
			branch, receipt, cErr := ConfirmedBranch(ctx, i.Queries, ticket, s)
			if cErr == nil && ticket.Status == "done" && branch == "" {
				if recovered, rErr := i.RecoverClosedBranchTicket(ctx, ticket, s); rErr == nil {
					ticket = recovered
					branch, receipt, cErr = ConfirmedBranch(ctx, i.Queries, ticket, s)
				}
			}
			legacyCandidates := branchCandidates(ticket)
			if len(candidates) == 0 && len(legacyCandidates) > 0 {
				encoded = EncodeBranchCandidates(legacyCandidates)
			}
			if cErr == nil && ticket.Status == "done" && branch != "" {
				var commentID pgtype.UUID
				if uid, pErr := util.ParseUUID(receipt); pErr == nil {
					commentID = uid
				}
				seeded, sErr := i.Queries.ConfirmSyndraPersonalBranch(ctx, db.ConfirmSyndraPersonalBranchParams{
					ScopeID: s.ScopeID(), WorkspaceID: wsID, SourceEnv: s.Env, Repo: s.Repo, VersionID: s.Version, MemberID: memberID,
					Branch: branch, Candidates: encoded, DecisionID: receipt, DecisionSource: "legacy_ticket",
					DecisionIssueID: ticket.ID, DecisionCommentID: commentID,
				})
				if sErr != nil {
					return db.LocalSyndraPersonalBranch{}, false, sErr
				}
				row = seeded
			} else {
				seeded, sErr := i.Queries.UpsertSyndraPersonalBranchPending(ctx, db.UpsertSyndraPersonalBranchPendingParams{
					ScopeID: s.ScopeID(), WorkspaceID: wsID, SourceEnv: s.Env, Repo: s.Repo, VersionID: s.Version, MemberID: memberID,
					Candidates: encoded,
				})
				return seeded, false, sErr
			}
		} else if !errors.Is(tErr, pgx.ErrNoRows) {
			return db.LocalSyndraPersonalBranch{}, false, tErr
		} else {
			seeded, sErr := i.Queries.UpsertSyndraPersonalBranchPending(ctx, db.UpsertSyndraPersonalBranchPendingParams{
				ScopeID: s.ScopeID(), WorkspaceID: wsID, SourceEnv: s.Env, Repo: s.Repo, VersionID: s.Version, MemberID: memberID,
				Candidates: encoded,
			})
			return seeded, false, sErr
		}
	} else if err != nil {
		return db.LocalSyndraPersonalBranch{}, false, err
	}

	if row.Status == "confirmed" && missingDecision != "" && missingDecision == row.DecisionID {
		reopened, rErr := i.Queries.ReopenSyndraPersonalBranch(ctx, db.ReopenSyndraPersonalBranchParams{
			WorkspaceID: wsID, SourceEnv: s.Env, Repo: s.Repo, VersionID: s.Version, MemberID: memberID,
			DecisionID: missingDecision, Candidates: encoded,
		})
		if errors.Is(rErr, pgx.ErrNoRows) {
			return db.LocalSyndraPersonalBranch{}, false, fmt.Errorf("%w: decision changed; resolve again", ErrBranchInput)
		}
		return reopened, rErr == nil, rErr
	}
	if row.Status == "pending" && len(candidates) > 0 {
		updated, uErr := i.Queries.UpsertSyndraPersonalBranchPending(ctx, db.UpsertSyndraPersonalBranchPendingParams{
			ScopeID: s.ScopeID(), WorkspaceID: wsID, SourceEnv: s.Env, Repo: s.Repo, VersionID: s.Version, MemberID: memberID,
			Candidates: encoded,
		})
		return updated, false, uErr
	}
	return row, false, nil
}

func (i *Importer) RegisterBranchWait(ctx context.Context, bug db.Issue, s BranchScope, agentID pgtype.UUID) (db.LocalSyndraBranchWait, error) {
	memberID, err := util.ParseUUID(s.Member)
	if err != nil {
		return db.LocalSyndraBranchWait{}, err
	}
	return i.Queries.UpsertSyndraBranchWait(ctx, db.UpsertSyndraBranchWaitParams{
		WaitID: dbid.NewV7(), WorkspaceID: bug.WorkspaceID, ScopeID: s.ScopeID(),
		IssueID: bug.ID, AgentID: agentID, MemberID: memberID, Repo: s.Repo,
	})
}

// ConfirmPersonalBranchInTx records a personal version default for s, clears
// all waiters on that scope (including legacy issue_wakeup rules), and returns
// the waiters so the caller can resume sibling bugs after commit.
func ConfirmPersonalBranchInTx(ctx context.Context, q *db.Queries, s BranchScope, branch string, candidates []string, decisionID, source string, issueID, commentID pgtype.UUID) (db.LocalSyndraPersonalBranch, []db.LocalSyndraBranchWait, error) {
	if !ValidBranch(branch) {
		return db.LocalSyndraPersonalBranch{}, nil, fmt.Errorf("%w: invalid branch", ErrBranchInput)
	}
	wsID, err := util.ParseUUID(s.Workspace)
	if err != nil {
		return db.LocalSyndraPersonalBranch{}, nil, err
	}
	memberID, err := util.ParseUUID(s.Member)
	if err != nil {
		return db.LocalSyndraPersonalBranch{}, nil, err
	}
	if decisionID == "" {
		if commentID.Valid {
			decisionID = util.UUIDToString(commentID)
		} else {
			decisionID = util.UUIDToString(dbid.NewV7())
		}
	}
	row, err := q.ConfirmSyndraPersonalBranch(ctx, db.ConfirmSyndraPersonalBranchParams{
		ScopeID: s.ScopeID(), WorkspaceID: wsID, SourceEnv: s.Env, Repo: s.Repo, VersionID: s.Version, MemberID: memberID,
		Branch: branch, Candidates: EncodeBranchCandidates(candidates), DecisionID: decisionID, DecisionSource: source,
		DecisionIssueID: issueID, DecisionCommentID: commentID,
	})
	if err != nil {
		return db.LocalSyndraPersonalBranch{}, nil, err
	}
	waiters, err := q.DeleteSyndraBranchWaitsByScope(ctx, db.DeleteSyndraBranchWaitsByScopeParams{
		WorkspaceID: wsID, ScopeID: s.ScopeID(),
	})
	return row, waiters, err
}

func ConfirmBugOverrideInTx(ctx context.Context, q *db.Queries, bug db.Issue, s BranchScope, branch, decisionID string, commentID pgtype.UUID) (db.LocalSyndraBranchOverride, error) {
	if !ValidBranch(branch) {
		return db.LocalSyndraBranchOverride{}, fmt.Errorf("%w: invalid branch", ErrBranchInput)
	}
	memberID, err := util.ParseUUID(s.Member)
	if err != nil {
		return db.LocalSyndraBranchOverride{}, err
	}
	if decisionID == "" {
		if commentID.Valid {
			decisionID = util.UUIDToString(commentID)
		} else {
			decisionID = util.UUIDToString(dbid.NewV7())
		}
	}
	row, err := q.UpsertSyndraBranchOverride(ctx, db.UpsertSyndraBranchOverrideParams{
		WorkspaceID: bug.WorkspaceID, IssueID: bug.ID, ScopeID: s.ScopeID(), MemberID: memberID,
		Branch: branch, DecisionID: decisionID, DecisionCommentID: commentID,
	})
	if err != nil {
		return db.LocalSyndraBranchOverride{}, err
	}
	err = q.DeleteSyndraBranchWaitForIssueScope(ctx, db.DeleteSyndraBranchWaitForIssueScopeParams{
		WorkspaceID: bug.WorkspaceID, ScopeID: s.ScopeID(), IssueID: bug.ID,
	})
	return row, err
}

// ResumeBranchWaiters enqueues continuation runs for bugs that were waiting on
// this personal branch scope (excluding excludeIssueID when the current issue
// run is continuing immediately in-place).
func (i *Importer) ResumeBranchWaiters(ctx context.Context, waiters []db.LocalSyndraBranchWait, s BranchScope, branch string, excludeIssueID pgtype.UUID) {
	if i.IssueService == nil || i.IssueService.TaskService == nil {
		return
	}
	handoff := fmt.Sprintf("负责人已确认仓库 %s 的版本分支 %s。请重新核对当前分支决定并直接继续修复、验证与评审。", s.Repo, branch)
	seen := map[pgtype.UUID]struct{}{}
	for _, w := range waiters {
		if excludeIssueID.Valid && w.IssueID == excludeIssueID {
			continue
		}
		if _, dup := seen[w.IssueID]; dup {
			continue
		}
		seen[w.IssueID] = struct{}{}
		bug, err := i.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: w.IssueID, WorkspaceID: w.WorkspaceID})
		if err != nil || bug.Status == "done" || bug.Status == "cancelled" || bug.AssigneeType.String != "agent" || bug.AssigneeID != w.AgentID {
			continue
		}
		current, err := i.BranchScope(ctx, bug, "https://"+s.Repo)
		if err != nil || current != s {
			continue
		}
		if _, err := i.IssueService.TaskService.EnqueueTaskForIssueWithHandoff(ctx, bug, handoff, w.MemberID); err != nil && !errors.Is(err, service.ErrDuplicatePendingTask) {
			i.warn("resume branch waiter failed", "issue_id", util.UUIDToString(bug.ID), "repo", s.Repo, "error", err)
		}
	}
}

// ExistingTicket reads an already established branch scope without creating or waking an issue.
func (s BranchScope) ExistingTicket(ctx context.Context, q *db.Queries, ws pgtype.UUID) (db.Issue, error) {
	return q.GetIssueByOrigin(ctx, db.GetIssueByOriginParams{WorkspaceID: ws, OriginType: pgtype.Text{String: OriginType, Valid: true}, OriginID: s.origin()})
}

func (s BranchScope) MatchesRepoURL(raw string) bool {
	key, err := canonicalBranchRepo(raw)
	return err == nil && key == s.Repo
}

var repoPath = regexp.MustCompile(`^[a-zA-Z0-9._-]+(/[a-zA-Z0-9._-]+)+$`)

func canonicalBranchRepo(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "git@") && !strings.Contains(raw, "://") {
		host, path, ok := strings.Cut(strings.TrimPrefix(raw, "git@"), ":")
		if ok {
			raw = "ssh://git@" + host + "/" + path
		}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "ssh") || u.Hostname() == "" ||
		u.RawQuery != "" || u.Fragment != "" || (u.User != nil && (u.Scheme != "ssh" || u.User.String() != "git")) {
		return "", fmt.Errorf("%w: supply a credential-free HTTPS or SSH repository URL", ErrBranchInput)
	}
	path := strings.TrimSuffix(strings.Trim(u.EscapedPath(), "/"), ".git")
	if !repoPath.MatchString(path) || len(raw) > 1024 {
		return "", fmt.Errorf("%w: invalid repository path", ErrBranchInput)
	}
	for _, part := range strings.Split(path, "/") {
		if part == "." || part == ".." {
			return "", fmt.Errorf("%w: invalid repository path", ErrBranchInput)
		}
	}
	host := strings.ToLower(u.Host)
	if (u.Port() == "22" && u.Scheme == "ssh") || (u.Port() == "443" && u.Scheme == "https") || (u.Port() == "80" && u.Scheme == "http") {
		host = strings.ToLower(u.Hostname())
	}
	if host == "github.com" {
		path = strings.ToLower(path)
	}
	return host + "/" + path, nil
}

// Resolve the current mirrored assignee, never the immutable issue creator
// or today's Multica agent assignee. Ambiguous names cannot share a record.
func (i *Importer) BranchScope(ctx context.Context, issue db.Issue, repo string) (BranchScope, error) {
	var m struct {
		Source  string `json:"external_source"`
		Enabled bool   `json:"multica_bug_automation"`
		mirroredBranchOwner
	}
	if issue.OriginType.String != OriginType || json.Unmarshal(issue.Metadata, &m) != nil ||
		m.Source != defaultBugProvider || m.Version <= 0 || strings.TrimSpace(m.Env) == "" {
		return BranchScope{}, fmt.Errorf("%w: missing enrollment, source environment or version ID", ErrBranchInput)
	}
	person, ok, err := i.lookupUniqueMemberByName(ctx, issue.WorkspaceID, m.Name)
	if err != nil {
		return BranchScope{}, err
	}
	if !ok || (m.Schema == syndraBugV2 && (m.VerifiedMember != util.UUIDToString(person.UserID) || m.SyndraUserID == "")) {
		return BranchScope{}, fmt.Errorf("%w: current assignee is missing or ambiguous", ErrBranchInput)
	}
	if _, pilot := configuredBugAutomationAssignees(i.Config.BugAutomationAssignees)[m.Name]; !m.Enabled || !pilot {
		grant, active, err := ManualRepair(ctx, i.Queries, issue)
		if err != nil {
			return BranchScope{}, err
		}
		if !active || grant.MemberID != person.UserID || projectaccess.IsGuestRole(person.Role) {
			return BranchScope{}, fmt.Errorf("%w: current assignee has not delegated this bug", ErrBranchInput)
		}
	}
	key, err := canonicalBranchRepo(repo)
	if err != nil {
		return BranchScope{}, err
	}
	return BranchScope{util.UUIDToString(issue.WorkspaceID), strings.TrimSpace(m.Env), key, m.Version, util.UUIDToString(person.UserID)}, nil
}

func (s BranchScope) question(candidates []string, bug db.Issue) string {
	data, _ := json.Marshal(s)
	var meta struct {
		VersionName string `json:"bug_version_name"`
	}
	_ = json.Unmarshal(bug.Metadata, &meta)
	proposal := ""
	if len(candidates) == 1 {
		proposal = "\n唯一候选：" + candidates[0] + "\n可以直接回复「确认」。"
	}
	options := "没有匹配项，请提供实际远端分支名。"
	if len(candidates) > 0 {
		options = "\n- " + strings.Join(candidates, "\n- ")
	}
	return fmt.Sprintf("仓库：%s；来源环境：%s；版本：%s（ID %d）。\n起始任务：[Bug #%d](mention://issue/%s)\n候选分支：%s%s\n请本人回复候选分支名，或「默认 分支名」。后续只对你在这个仓库和版本的 Bug 生效。修改请另发「更换默认 分支名」。仅本单例外请在原 Bug 的分支说明下直接回复「仅本单 分支名」。\n\n%s%s -->",
		s.Repo, s.Env, strings.Join(strings.Fields(meta.VersionName), " "), s.Version, bug.Number, util.UUIDToString(bug.ID), options, proposal, scopePrefix, data)
}

func choiceTicket(issue db.Issue) (BranchScope, bool) {
	var s BranchScope
	_, line, found := strings.Cut(issue.Description.String, "\n\n"+scopePrefix)
	raw, ok := strings.CutSuffix(line, " -->")
	if !found || !ok || issue.OriginType.String != OriginType || json.Unmarshal([]byte(raw), &s) != nil ||
		s.Workspace != util.UUIDToString(issue.WorkspaceID) || s.origin() != issue.OriginID {
		return s, false
	}
	return s, true
}

func (i *Importer) BranchTicket(ctx context.Context, bug db.Issue, s BranchScope, candidates []string, actorType string, actor pgtype.UUID, inline bool) (db.Issue, error) {
	find := db.GetIssueByOriginParams{WorkspaceID: bug.WorkspaceID, OriginType: pgtype.Text{String: OriginType, Valid: true}, OriginID: s.origin()}
	ticket, err := i.Queries.GetIssueByOrigin(ctx, find)
	if !errors.Is(err, pgx.ErrNoRows) {
		return ticket, err
	}
	member, err := util.ParseUUID(s.Member)
	if err != nil {
		return db.Issue{}, err
	}
	assignee := util.StrToText("member")
	if inline {
		// The shared issue is only the native wakeup anchor. The person acts on the bug.
		member, assignee = pgtype.UUID{}, pgtype.Text{}
	}
	res, err := i.IssueService.Create(ctx, service.IssueCreateParams{
		WorkspaceID: bug.WorkspaceID, ProjectID: bug.ProjectID,
		Title: fmt.Sprintf("确认个人版本分支：%s · %d", s.Repo, s.Version), Description: util.StrToText(s.question(candidates, bug)),
		Status: "todo", Priority: "none", AssigneeType: assignee, AssigneeID: member,
		CreatorType: actorType, CreatorID: actor, OriginType: find.OriginType, OriginID: find.OriginID, AllowDuplicate: true,
	}, service.IssueCreateOpts{Platform: "external_import:syndra_branch"})
	if isUniqueViolation(err, "idx_issue_external_origin_unique") {
		return i.Queries.GetIssueByOrigin(ctx, find)
	}
	if err != nil {
		return db.Issue{}, err
	}
	i.notifyAssignee(ctx, res.Issue, member, false)
	return res.Issue, nil
}

func ValidBranch(branch string) bool {
	if branch == "" || branch == "@" || branch == "HEAD" || len(branch) > 255 || strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "refs/") ||
		strings.HasSuffix(branch, ".") || strings.ContainsAny(branch, "~^:?*[\\") || strings.Contains(branch, "..") || strings.Contains(branch, "@{") ||
		strings.IndexFunc(branch, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return false
	}
	for _, part := range strings.Split(branch, "/") {
		if part == "" || part[0] == '.' || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func branchReply(content string) (kind, branch string) {
	parts := strings.Fields(strings.ReplaceAll(content, `\_`, "_"))
	if len(parts) != 2 || !ValidBranch(parts[1]) {
		return "", ""
	}
	switch parts[0] {
	case "默认", "更换默认", "仅本单":
		return parts[0], parts[1]
	}
	return "", ""
}

func ticketReply(ticket db.Issue, content string) (string, string) {
	content = strings.TrimSpace(strings.ReplaceAll(content, `\_`, "_"))
	if ValidBranch(content) && strings.Contains(ticket.Description.String, "\n- "+content+"\n") {
		return "默认", content
	}
	if content == "确认" {
		for _, line := range strings.Split(ticket.Description.String, "\n") {
			if name, ok := strings.CutPrefix(line, "唯一候选："); ok && ValidBranch(name) {
				return "默认", name
			}
		}
	}
	return branchReply(content)
}

// Store a reference to the real member comment, not an agent's interpretation
// of it. The caller already holds the issue row lock from inserting the comment.
func ApplyBranchReply(ctx context.Context, q *db.Queries, issue db.Issue, c db.Comment) (db.Issue, bool, error) {
	if c.AuthorType != "member" {
		return issue, false, nil
	}
	s, ok := choiceTicket(issue)
	if !ok || s.Member != util.UUIDToString(c.AuthorID) || c.IssueID != issue.ID || c.WorkspaceID != issue.WorkspaceID {
		return issue, false, nil
	}
	current, err := q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: issue.ID, WorkspaceID: issue.WorkspaceID})
	if err != nil {
		return issue, false, err
	}
	if locked, ok := choiceTicket(current); !ok || locked != s {
		return current, false, ErrBranchInput
	}
	kind, branch := ticketReply(current, c.Content)
	if kind != "默认" && kind != "更换默认" {
		return current, false, nil
	}
	return saveBranchReceipt(ctx, q, current, c, kind, branch)
}

func saveBranchReceipt(ctx context.Context, q *db.Queries, current db.Issue, c db.Comment, kind, branch string) (db.Issue, bool, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(current.Metadata, &m); err != nil {
		return current, false, err
	}
	if _, exists := m[BranchDecisionKey]; exists && kind != "更换默认" {
		scope, _ := choiceTicket(current)
		if old, _, err := ConfirmedBranch(ctx, q, current, scope); err == nil && old == branch && current.Status == "done" {
			return current, false, nil
		}
		return current, false, fmt.Errorf("%w: 已有个人默认分支，请回复「更换默认 分支名」修改", ErrBranchInput)
	}
	receipt := util.UUIDToString(c.ID) + " " + branch
	if c.IssueID != current.ID {
		receipt += " " + util.UUIDToString(c.IssueID)
	}
	value, _ := json.Marshal(receipt)
	if _, err := q.SetIssueMetadataKey(ctx, db.SetIssueMetadataKeyParams{ID: current.ID, WorkspaceID: current.WorkspaceID, Key: BranchDecisionKey, Value: value}); err != nil {
		return current, false, err
	}
	updated, err := q.UpdateIssueStatus(ctx, db.UpdateIssueStatusParams{ID: current.ID, WorkspaceID: current.WorkspaceID, Status: "done"})
	if err == nil {
		if scope, ok := choiceTicket(current); ok {
			if wsID, e1 := util.ParseUUID(scope.Workspace); e1 == nil {
				if memberID, e2 := util.ParseUUID(scope.Member); e2 == nil {
					_, _ = q.ConfirmSyndraPersonalBranch(ctx, db.ConfirmSyndraPersonalBranchParams{
						ScopeID: scope.ScopeID(), WorkspaceID: wsID, SourceEnv: scope.Env, Repo: scope.Repo, VersionID: scope.Version, MemberID: memberID,
						Branch: branch, Candidates: EncodeBranchCandidates(branchCandidates(current)), DecisionID: util.UUIDToString(c.ID),
						DecisionSource: "legacy_ticket", DecisionIssueID: c.IssueID, DecisionCommentID: c.ID,
					})
				}
			}
		}
	}
	return updated, true, err
}

func ConfirmedBranch(ctx context.Context, q *db.Queries, ticket db.Issue, s BranchScope) (string, string, error) {
	if got, ok := choiceTicket(ticket); !ok || got != s {
		return "", "", fmt.Errorf("%w: confirmation issue identity changed", ErrBranchInput)
	}
	var m map[string]json.RawMessage
	var receipt string
	if err := json.Unmarshal(ticket.Metadata, &m); err != nil {
		return "", "", err
	}
	raw, ok := m[BranchDecisionKey]
	if !ok {
		return "", "", nil
	}
	if json.Unmarshal(raw, &receipt) != nil {
		return "", "", fmt.Errorf("%w: malformed confirmation receipt", ErrBranchInput)
	}
	id, tail, _ := strings.Cut(receipt, " ")
	branch, original, inline := strings.Cut(tail, " ")
	uid, err := util.ParseUUID(id)
	if err != nil {
		return "", "", fmt.Errorf("%w: invalid confirmation receipt", ErrBranchInput)
	}
	c, err := q.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{ID: uid, WorkspaceID: ticket.WorkspaceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", fmt.Errorf("%w: confirmation deleted; member must post a new 更换默认 reply", ErrBranchInput)
	}
	if err != nil {
		return "", "", err
	}
	kind, value := ticketReply(ticket, c.Content)
	expectedIssue := util.UUIDToString(ticket.ID)
	if inline {
		expectedIssue = original
		var repo string
		kind, repo, value = inlineChoice(c.Content)
		if !branchRepoMatches(repo, s.Repo) {
			value = ""
		}
	}
	if util.UUIDToString(c.IssueID) != expectedIssue || c.AuthorType != "member" || util.UUIDToString(c.AuthorID) != s.Member || c.DeletedAt.Valid ||
		(kind != "默认" && kind != "更换默认") || value != branch {
		return "", "", fmt.Errorf("%w: confirmation changed; member must post a new 更换默认 reply", ErrBranchInput)
	}
	return branch, id, nil
}
