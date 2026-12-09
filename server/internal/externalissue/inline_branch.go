package externalissue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/giteepr"
)

const ExpertWorkspace = giteepr.ExpertWorkspace

// A short name is only a selector. A write still elects one authenticated
// scope across all of the member's eligible waits before saving the receipt.
func branchRepoMatches(selector, repo string) bool {
	return selector == "" || selector == repo || selector == path.Base(repo)
}

func (i *Importer) NotifyBranchWait(ctx context.Context, bug db.Issue, scope BranchScope, waitID pgtype.UUID, issueKey string, replace bool, candidates []string) error {
	// A repeated resolve must not re-prompt; the wait row and the inbox item
	// share the same lifetime key even if the first delivery attempt failed.
	_, err := i.Queries.GetInboxItemInWorkspace(ctx, db.GetInboxItemInWorkspaceParams{WorkspaceID: bug.WorkspaceID, ID: waitID})
	if err == nil {
		return nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	memberID, err := util.ParseUUID(scope.Member)
	if err != nil {
		return err
	}
	member, err := i.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{WorkspaceID: bug.WorkspaceID, UserID: memberID})
	if err != nil {
		return err
	}
	visible, err := projectaccess.ForMember(ctx, i.Queries, member)
	if err != nil || !visible.CanSeeProject(bug.ProjectID) {
		return err
	}
	action := "确认"
	if replace {
		action = "重新确认"
	}
	body := fmt.Sprintf("%s 需要%s %s 的修复分支。直接回复分支名（或告诉我用哪条）即可，在飞书话题或原 Bug 评论区回复都会自动继续修复。", issueKey, action, scope.Repo)
	if len(candidates) > 0 {
		body += "\n候选：\n" + strings.Join(candidates, "\n")
	}
	item, err := i.Queries.CreateInboxItem(ctx, db.CreateInboxItemParams{ID: waitID, WorkspaceID: bug.WorkspaceID, IssueID: bug.ID, RecipientType: "member", RecipientID: memberID, Type: "agent_blocked", Severity: "action_required", Title: bug.Title, Body: util.StrToText(body), Details: []byte(`{"reason":"syndra_branch_confirmation"}`)})
	if isUniqueViolation(err, "inbox_item_pkey") {
		return nil
	}
	if err != nil {
		return err
	}
	i.publishInboxNew(item, bug.Status)
	return nil
}

// SyndraBugOriginID computes the deterministic origin_id for an imported Syndra bug.
func SyndraBugOriginID(env, entity, key string) pgtype.UUID {
	return sourceOriginID(defaultBugProvider, env, firstNonEmpty(entity, "version_bug"), key)
}

// The immutable import origin, not an editable title, label or metadata flag,
// distinguishes actual Syndra bugs from other external issues and branch anchors.
func IsSyndraBug(bug db.Issue) bool {
	var m struct {
		Source string `json:"external_source"`
		Env    string `json:"sync_source_env"`
		Entity string `json:"bug_entity_type"`
		Key    string `json:"external_key"`
	}
	return bug.OriginType.String == OriginType && json.Unmarshal(bug.Metadata, &m) == nil &&
		m.Source == defaultBugProvider && m.Env != "" && m.Key != "" &&
		bug.OriginID == SyndraBugOriginID(m.Env, m.Entity, m.Key)
}

// Optional middle argument is the canonical host/org/repo shown in the prompt.
func inlineChoice(content string) (kind, repo, branch string) {
	p := strings.Fields(content)
	if len(p) != 2 && len(p) != 3 || p[0] != "默认" && p[0] != "更换默认" {
		return "", "", ""
	}
	kind, branch = branchReply(p[0] + " " + p[len(p)-1])
	if len(p) == 3 {
		repo = p[1]
	}
	return
}

func IsInlineBranchCommand(content string) bool {
	p := strings.Fields(content)
	return len(p) > 0 && (p[0] == "默认" || p[0] == "更换默认")
}

// Older clients could close a ticket after the editor escaped its underscores.
// Only recover an unambiguous choice personally posted on that exact ticket.
func (i *Importer) RecoverClosedBranchTicket(ctx context.Context, ticket db.Issue, scope BranchScope) (db.Issue, error) {
	tx, err := i.IssueService.TxStarter.Begin(ctx)
	if err != nil {
		return ticket, err
	}
	defer tx.Rollback(ctx)
	q := i.Queries.WithTx(tx)
	ticket, err = q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{ID: ticket.ID, WorkspaceID: ticket.WorkspaceID})
	if err != nil {
		return ticket, err
	}
	branch, _, err := ConfirmedBranch(ctx, q, ticket, scope)
	if err != nil || branch != "" || ticket.Status != "done" {
		return ticket, err
	}
	rows, err := q.ListCommentsForIssue(ctx, db.ListCommentsForIssueParams{IssueID: ticket.ID, WorkspaceID: ticket.WorkspaceID, Limit: 101})
	if err != nil || len(rows) > 100 {
		return ticket, err
	}
	var chosen db.Comment
	for _, c := range rows {
		if c.AuthorType != "member" || util.UUIDToString(c.AuthorID) != scope.Member || c.DeletedAt.Valid {
			continue
		}
		kind, value := ticketReply(ticket, c.Content)
		if kind != "默认" && kind != "更换默认" {
			continue
		}
		if branch != "" && branch != value {
			return ticket, nil
		}
		chosen, branch = c, value
	}
	if !chosen.ID.Valid {
		return ticket, nil
	}
	ticket, _, err = ApplyBranchReply(ctx, q, ticket, chosen)
	if err != nil {
		return ticket, err
	}
	return ticket, tx.Commit(ctx)
}

type BranchConfirmResult struct {
	Scope        BranchScope
	Branch       string
	Once         bool
	Changed      bool
	LegacyTicket db.Issue
	Waiters      []db.LocalSyndraBranchWait
}

// ApplyInlineBranchReply runs in the transaction that inserted the original
// human comment (which locks the bug). It binds the reply to a real repository
// discovery and persists the personal default without creating a separate task card.
func (i *Importer) ApplyInlineBranchReply(ctx context.Context, bug db.Issue, c db.Comment) (BranchConfirmResult, error) {
	if c.AuthorType != "member" || c.IssueID != bug.ID || c.WorkspaceID != bug.WorkspaceID || !IsInlineBranchCommand(c.Content) || !IsSyndraBug(bug) || bug.AssigneeType.String != "agent" {
		return BranchConfirmResult{}, nil
	}
	if !bugAutomationEnrolled(bug.Metadata) {
		_, active, err := ManualRepair(ctx, i.Queries, bug)
		if err != nil || !active {
			return BranchConfirmResult{}, err
		}
	}
	kind, repo, branch := inlineChoice(c.Content)
	res, err := i.applyBranchChoice(ctx, bug, c, kind, false, repo, branch, nil, "issue_comment")
	if errors.Is(err, errInlineNotAvailable) {
		return BranchConfirmResult{}, nil
	}
	return res, err
}

var errInlineNotAvailable = errors.New("inline branch confirmation unavailable")

type BranchOption struct {
	Repo       string   `json:"repo"`
	Candidates []string `json:"candidates"`
	Default    string   `json:"current_default,omitempty"`
	Scope      string   `json:"-"`
}

func branchOptionScope(scope BranchScope, ticket db.Issue) string {
	return fmt.Sprintf("%s:%s:%d", scope.Marker(), ticket.ID.String(), ticket.Revision)
}

func personalBranchOptionScope(scope BranchScope, row db.LocalSyndraPersonalBranch) string {
	return fmt.Sprintf("%s:%s:%s:%s:%d", scope.Marker(), row.Status, row.Branch, row.DecisionID, row.UpdatedAt.Time.UnixNano())
}

type branchWait struct {
	BranchOption
	scope        BranchScope
	personal     *db.LocalSyndraPersonalBranch
	hasWait      bool
	legacyTicket db.Issue
	liveLegacy   bool
	restore      *db.ListIssueWakeupsRow
}

func branchCandidates(ticket db.Issue) []string {
	_, list, ok := strings.Cut(ticket.Description.String, "\n候选分支：\n")
	if !ok {
		return nil
	}
	var refs []string
	for _, line := range strings.Split(list, "\n") {
		ref, ok := strings.CutPrefix(line, "- ")
		if !ok || !ValidBranch(ref) {
			break
		}
		refs = append(refs, ref)
	}
	return refs
}

// Reads and writes share every scope, identity and wait-liveness check.
func (i *Importer) branchWaits(ctx context.Context, bug db.Issue, user pgtype.UUID, includeSatisfied bool) ([]*branchWait, error) {
	if !IsSyndraBug(bug) {
		return nil, nil
	}
	if !bugAutomationEnrolled(bug.Metadata) {
		_, active, err := ManualRepair(ctx, i.Queries, bug)
		if err != nil || !active {
			return nil, err
		}
	}
	q := i.Queries
	ws, err := q.GetWorkspace(ctx, bug.WorkspaceID)
	if err == nil && ws.Slug != ExpertWorkspace {
		return nil, errInlineNotAvailable
	}
	if err != nil {
		return nil, err
	}
	bug, err = q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: bug.ID, WorkspaceID: bug.WorkspaceID})
	if err != nil {
		return nil, err
	}
	if bug.Status == "done" || bug.Status == "cancelled" || bug.AssigneeType.String != "agent" {
		return nil, fmt.Errorf("%w: 当前 Bug 没有待确认的修复任务", ErrBranchInput)
	}
	member, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{WorkspaceID: ws.ID, UserID: user})
	if err != nil {
		return nil, err
	}
	visible, err := projectaccess.ForMember(ctx, q, member)
	if err != nil {
		return nil, err
	}
	if !visible.CanSeeProject(bug.ProjectID) {
		return nil, ErrBranchInput
	}
	targets := map[string]*branchWait{}
	var scopeFailure error

	// 1. Primary source: dedicated personal branch & wait tables (no separate task card).
	waitRows, err := q.ListSyndraBranchWaitsForIssue(ctx, db.ListSyndraBranchWaitsForIssueParams{
		WorkspaceID: ws.ID, IssueID: bug.ID, MemberID: user,
	})
	if err != nil {
		return nil, err
	}
	for _, w := range waitRows {
		if w.AgentID != bug.AssigneeID {
			continue
		}
		row, err := q.GetSyndraPersonalBranchByScopeID(ctx, db.GetSyndraPersonalBranchByScopeIDParams{
			WorkspaceID: ws.ID, ScopeID: w.ScopeID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		s := BranchScope{util.UUIDToString(ws.ID), row.SourceEnv, row.Repo, row.VersionID, util.UUIDToString(row.MemberID)}
		if s.Member != util.UUIDToString(user) || s.ScopeID() != w.ScopeID {
			continue
		}
		if !includeSatisfied && row.Status == "confirmed" && row.Branch != "" {
			continue
		}
		current, err := i.BranchScope(ctx, bug, "https://"+s.Repo)
		if errors.Is(err, ErrBranchInput) || err == nil && current != s {
			scopeFailure = fmt.Errorf("%w: 这条等待和 Bug 现在的负责人、版本或试用资格不再匹配，需要专家重新核对。", ErrBranchInput)
			continue
		}
		if err != nil {
			return nil, err
		}
		rowCopy := row
		opt := BranchOption{
			Repo:       s.Repo,
			Candidates: DecodeBranchCandidates(row.Candidates),
			Scope:      personalBranchOptionScope(s, row),
		}
		if row.Status == "confirmed" {
			opt.Default = row.Branch
		}
		targets[s.Repo] = &branchWait{BranchOption: opt, scope: s, personal: &rowCopy, hasWait: true}
	}

	// When the caller explicitly targets a Bug/repo (for replace or one-off
	// override), expose confirmed personal defaults for this member + version too.
	if includeSatisfied {
		var meta struct {
			Env     string `json:"sync_source_env"`
			Version int64  `json:"bug_version_id"`
		}
		if json.Unmarshal(bug.Metadata, &meta) == nil && meta.Env != "" && meta.Version > 0 {
			rows, err := q.ListSyndraPersonalBranchesForMemberVersion(ctx, db.ListSyndraPersonalBranchesForMemberVersionParams{
				WorkspaceID: ws.ID, SourceEnv: strings.TrimSpace(meta.Env), VersionID: meta.Version, MemberID: user,
			})
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				if _, exists := targets[row.Repo]; exists {
					continue
				}
				s := BranchScope{util.UUIDToString(ws.ID), row.SourceEnv, row.Repo, row.VersionID, util.UUIDToString(row.MemberID)}
				current, err := i.BranchScope(ctx, bug, "https://"+s.Repo)
				if errors.Is(err, ErrBranchInput) || err == nil && current != s {
					continue
				}
				if err != nil {
					return nil, err
				}
				rowCopy := row
				opt := BranchOption{
					Repo:       s.Repo,
					Candidates: DecodeBranchCandidates(row.Candidates),
					Scope:      personalBranchOptionScope(s, row),
				}
				if row.Status == "confirmed" {
					opt.Default = row.Branch
				}
				targets[s.Repo] = &branchWait{BranchOption: opt, scope: s, personal: &rowCopy}
			}
		}
	}

	// 2. Legacy compatibility: still honor in-flight issue_wakeup branch waits created before migration.
	waits, err := q.ListIssueWakeups(ctx, db.ListIssueWakeupsParams{WorkspaceID: ws.ID, IssueID: bug.ID, AgentIds: []pgtype.UUID{bug.AssigneeID}})
	if err != nil {
		return nil, err
	}
	for _, w := range waits {
		if w.DisabledAt.Valid || w.TimedOutAt.Valid || w.PausedReason.Valid || w.ExpiresAt.Valid && !w.ExpiresAt.Time.After(time.Now()) || w.AgentID != bug.AssigneeID || w.CreatedBy != user || !strings.HasPrefix(w.Instruction, BranchWaitInstruction) {
			continue
		}
		var cond service.WakeupCondition
		if json.Unmarshal(w.Condition, &cond) != nil || cond.Type != "other_issue" || cond.State != "done" {
			continue
		}
		id, err := util.ParseUUID(cond.IssueID)
		if err != nil {
			continue
		}
		ticket, err := q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: id, WorkspaceID: ws.ID})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		s, ok := choiceTicket(ticket)
		if !ok || !visible.CanSeeProject(ticket.ProjectID) || s.Member != util.UUIDToString(user) || w.Instruction != BranchWaitInstruction+s.Marker() {
			continue
		}
		if _, exists := targets[s.Repo]; exists {
			continue
		}
		if !w.Enabled {
			var m map[string]json.RawMessage
			if ticket.Status != "done" || !w.LastTaskID.Valid || !w.SourceTaskID.Valid || w.Kind != "event" || w.Mode != "once" || json.Unmarshal(ticket.Metadata, &m) != nil || m[BranchDecisionKey] != nil {
				continue
			}
		} else if !includeSatisfied && ticket.Status == "done" {
			var m map[string]json.RawMessage
			if json.Unmarshal(ticket.Metadata, &m) == nil && m[BranchDecisionKey] != nil {
				continue
			}
		}
		current, err := i.BranchScope(ctx, bug, "https://"+s.Repo)
		if errors.Is(err, ErrBranchInput) || err == nil && current != s {
			scopeFailure = fmt.Errorf("%w: 这条等待和 Bug 现在的负责人、版本或试用资格不再匹配，需要专家重新核对。", ErrBranchInput)
			continue
		}
		if err != nil {
			return nil, err
		}
		k := s.Repo
		if targets[k] == nil {
			targets[k] = &branchWait{BranchOption: BranchOption{Repo: s.Repo, Candidates: branchCandidates(ticket), Scope: branchOptionScope(s, ticket)}, legacyTicket: ticket, scope: s}
			if includeSatisfied && ticket.Status == "done" {
				def, _, err := ConfirmedBranch(ctx, q, ticket, s)
				if err != nil {
					return nil, err
				}
				targets[k].Default = def
			}
		}
		if w.Enabled {
			targets[k].liveLegacy = true
		} else {
			wCopy := w
			targets[k].restore = &wCopy
		}
	}
	if len(targets) == 0 && scopeFailure != nil {
		return nil, scopeFailure
	}
	out := make([]*branchWait, 0, len(targets))
	for _, item := range targets {
		out = append(out, item)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Repo < out[b].Repo })
	return out, nil
}

func (i *Importer) FeishuBranchOptions(ctx context.Context, bug db.Issue, user pgtype.UUID, includeSatisfied bool) ([]BranchOption, error) {
	targets, err := i.branchWaits(ctx, bug, user, includeSatisfied)
	if err != nil {
		return nil, err
	}
	out := make([]BranchOption, 0, len(targets))
	for _, v := range targets {
		out = append(out, v.BranchOption)
	}
	return out, nil
}

func (i *Importer) ApplyFeishuBranchChoice(ctx context.Context, bug db.Issue, c db.Comment, replace, once bool, repo, branch string, evidence *FeishuBranchEvidence) (BranchConfirmResult, error) {
	if evidence == nil {
		evidence = &FeishuBranchEvidence{}
	}
	if !ValidBranch(branch) || repo == "" {
		return BranchConfirmResult{}, ErrBranchInput
	}
	kind := "默认"
	if replace {
		kind = "更换默认"
	}
	return i.applyBranchChoice(ctx, bug, c, kind, once, repo, branch, evidence, "feishu")
}

func (i *Importer) applyBranchChoice(ctx context.Context, bug db.Issue, c db.Comment, kind string, once bool, repo, branch string, evidence *FeishuBranchEvidence, source string) (BranchConfirmResult, error) {
	if c.AuthorType != "member" || c.IssueID != bug.ID || c.WorkspaceID != bug.WorkspaceID {
		return BranchConfirmResult{}, ErrBranchInput
	}
	waits, err := i.branchWaits(ctx, bug, c.AuthorID, repo != "" || once || kind == "更换默认")
	if err != nil {
		return BranchConfirmResult{}, err
	}
	if kind == "" {
		return BranchConfirmResult{}, fmt.Errorf("%w: 分支名没有读完整，可以把完整名字发我吗？", ErrBranchInput)
	}
	var chosen *branchWait
	var known []string
	for _, w := range waits {
		known = append(known, w.Repo)
		if !branchRepoMatches(repo, w.Repo) {
			continue
		}
		if chosen != nil {
			return BranchConfirmResult{}, fmt.Errorf("%w: 有多个仓库在等，你指的是 %s 还是 %s？", ErrBranchInput, chosen.Repo, w.Repo)
		}
		chosen = w
	}
	if chosen == nil {
		if len(known) > 0 {
			return BranchConfirmResult{}, fmt.Errorf("%w: 这单正在等 %s 的分支，你想选的是哪个？", ErrBranchInput, strings.Join(known, "、"))
		}
		return BranchConfirmResult{}, fmt.Errorf("%w: 目前没找到这个账号在这单上待确认的分支，我不能替其他负责人选择。", ErrBranchInput)
	}
	q := i.Queries
	targetScope := chosen.scope
	if evidence != nil {
		candidates := chosen.Candidates
		if evidence.SourceTaskID.Valid && (evidence.Scope != chosen.Scope || !evidence.supports(branch, candidates)) {
			return BranchConfirmResult{}, fmt.Errorf("%w: 还不能把这条消息唯一对应到这个分支。请和本人核对具体候选，不要报告已确认。", ErrBranchInput)
		}
		if !evidence.SourceTaskID.Valid && len(candidates) > 0 && !slices.Contains(candidates, branch) && !evidence.supports(branch, candidates) {
			return BranchConfirmResult{}, fmt.Errorf("%w: 还不能把这条消息唯一对应到这个分支。请和本人核对具体候选，不要报告已确认。", ErrBranchInput)
		}
	}

	res := BranchConfirmResult{Scope: targetScope, Branch: branch, Once: once}
	if once {
		if _, err := ConfirmBugOverrideInTx(ctx, q, bug, targetScope, branch, util.UUIDToString(c.ID), c.ID); err != nil {
			return BranchConfirmResult{}, err
		}
		res.Changed = true
		res.Waiters = []db.LocalSyndraBranchWait{{
			WorkspaceID: bug.WorkspaceID, ScopeID: targetScope.ScopeID(), IssueID: bug.ID,
			AgentID: bug.AssigneeID, MemberID: c.AuthorID, Repo: targetScope.Repo,
		}}
		return res, nil
	}

	// Check existing personal default before overwriting unless explicitly replacing.
	wsID, err := util.ParseUUID(targetScope.Workspace)
	if err != nil {
		return BranchConfirmResult{}, err
	}
	existingRow, getErr := q.LockSyndraPersonalBranch(ctx, db.LockSyndraPersonalBranchParams{
		WorkspaceID: wsID, SourceEnv: targetScope.Env, Repo: targetScope.Repo, VersionID: targetScope.Version, MemberID: c.AuthorID,
	})
	if getErr != nil && !errors.Is(getErr, pgx.ErrNoRows) {
		return BranchConfirmResult{}, getErr
	}
	if getErr == nil && existingRow.Status == "confirmed" && existingRow.Branch != "" && kind != "更换默认" {
		if existingRow.Branch == branch {
			waiters, wErr := q.DeleteSyndraBranchWaitsByScope(ctx, db.DeleteSyndraBranchWaitsByScopeParams{
				WorkspaceID: wsID, ScopeID: targetScope.ScopeID(),
			})
			if wErr != nil {
				return BranchConfirmResult{}, wErr
			}
			res.Waiters = waiters
			return res, nil
		}
		return BranchConfirmResult{}, fmt.Errorf("%w: 已有个人默认分支 %s，请说明要更换默认分支", ErrBranchInput, existingRow.Branch)
	}

	_, waiters, err := ConfirmPersonalBranchInTx(ctx, q, targetScope, branch, chosen.Candidates, util.UUIDToString(c.ID), source, bug.ID, c.ID)
	if err != nil {
		return BranchConfirmResult{}, err
	}
	res.Changed = true
	res.Waiters = waiters
	// Always ensure the current bug resumes if it was waiting via legacy wakeup or
	// had not yet inserted a local_syndra_branch_wait row.
	if !slices.ContainsFunc(res.Waiters, func(w db.LocalSyndraBranchWait) bool { return w.IssueID == bug.ID }) {
		res.Waiters = append(res.Waiters, db.LocalSyndraBranchWait{
			WorkspaceID: bug.WorkspaceID, ScopeID: targetScope.ScopeID(), IssueID: bug.ID,
			AgentID: bug.AssigneeID, MemberID: c.AuthorID, Repo: targetScope.Repo,
		})
	}

	// Keep legacy anchor ticket consistent if one existed from before upgrade.
	if chosen.legacyTicket.ID.Valid {
		locked, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{ID: chosen.legacyTicket.ID, WorkspaceID: bug.WorkspaceID})
		if err != nil {
			return BranchConfirmResult{}, err
		}
		if s, ok := choiceTicket(locked); ok && s == targetScope && locked.Status != "cancelled" {
			updated, changed, err := saveBranchReceipt(ctx, q, locked, c, kind, branch)
			if err != nil {
				return BranchConfirmResult{}, err
			}
			if changed {
				res.LegacyTicket = updated
			}
			if !chosen.liveLegacy && chosen.restore != nil {
				_, err = q.CreateIssueWakeup(ctx, db.CreateIssueWakeupParams{ID: dbid.NewV7(), WorkspaceID: bug.WorkspaceID, IssueID: bug.ID, AgentID: bug.AssigneeID, CreatedBy: c.AuthorID, Instruction: chosen.restore.Instruction,
					Kind: "event", Mode: "once", EventTypes: chosen.restore.EventTypes, Condition: chosen.restore.Condition, Timezone: chosen.restore.Timezone, NextFireAt: pgtype.Timestamptz{Time: time.Now(), Valid: true}})
				if err != nil {
					return BranchConfirmResult{}, err
				}
			}
		}
	}
	return res, nil
}
