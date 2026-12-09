package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

func branchError(w http.ResponseWriter, err error) {
	if errors.Is(err, externalissue.ErrBranchInput) {
		writeError(w, 409, err.Error())
		return
	}
	writeError(w, 500, "could not resolve personal branch decision")
}

// The receipt is written together with its human comment. Public metadata
// edits must not replay a superseded reply or erase it to change the default.
func ProtectSyndraBranchReceipt(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if chi.URLParam(r, "key") == externalissue.BranchDecisionKey {
			writeError(w, 403, "use a member reply on the personal branch confirmation issue")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) syndraBranchImporter(q *db.Queries) externalissue.Importer {
	return externalissue.Importer{Queries: q, IssueService: h.IssueService, Bus: h.Bus, Config: externalissue.Config{BugAutomationAssignees: os.Getenv("MULTICA_EXTERNAL_BUG_AUTOMATION_ASSIGNEES")}}
}

// findOwnerTriggerComment returns the verified member comment authored by owner
// that triggered this run (or, for an initial delegated run with no trigger
// comment, the owner's latest non-deleted comment on the bug).
func (h *Handler) findOwnerTriggerComment(ctx context.Context, bug db.Issue, task db.AgentTaskQueue, owner pgtype.UUID, requireTrigger bool) (db.Comment, bool, error) {
	if task.TriggerCommentID.Valid {
		c, err := h.Queries.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{WorkspaceID: bug.WorkspaceID, ID: task.TriggerCommentID})
		if err == nil && c.IssueID == bug.ID && c.AuthorType == "member" && c.AuthorID == owner && !c.DeletedAt.Valid && strings.TrimSpace(c.Content) != "" {
			return c, true, nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return db.Comment{}, false, err
		}
	}
	if requireTrigger {
		return db.Comment{}, false, nil
	}
	rows, err := h.Queries.ListCommentsForIssue(ctx, db.ListCommentsForIssueParams{WorkspaceID: bug.WorkspaceID, IssueID: bug.ID, Limit: 50})
	if err != nil {
		return db.Comment{}, false, err
	}
	var latest db.Comment
	for _, c := range rows {
		if c.AuthorType != "member" || c.AuthorID != owner || c.DeletedAt.Valid || strings.TrimSpace(c.Content) == "" {
			continue
		}
		if !latest.ID.Valid || c.CreatedAt.Time.After(latest.CreatedAt.Time) {
			latest = c
		}
	}
	return latest, latest.ID.Valid, nil
}

func mergeUniqueBranches(groups ...[]string) []string {
	var out []string
	for _, g := range groups {
		for _, b := range g {
			if externalissue.ValidBranch(b) && !slices.Contains(out, b) {
				out = append(out, b)
			}
		}
	}
	return out
}

func (h *Handler) ResolveSyndraBranch(w http.ResponseWriter, r *http.Request) {
	bug, ok := h.loadIssueForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	var in struct {
		Repo            string
		Candidates      []string
		MissingDecision string                     `json:"missing_decision"`
		ConfirmBranch   string                     `json:"confirm_branch"`
		Once            bool                       `json:"once"`
		TestPR          string                     `json:"test_pr"`
		TestHead        string                     `json:"test_head"`
		Review          *externalissue.ReviewInput `json:"code_review"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&in); err != nil {
		writeError(w, 400, "invalid branch request")
		return
	}
	if in.TestPR != "" || in.TestHead != "" {
		writeError(w, 409, "test promotion retired; review the fix and ask the owner for a PR target")
		return
	}
	for _, c := range in.Candidates {
		if !externalissue.ValidBranch(c) {
			writeError(w, 400, "invalid candidate branch")
			return
		}
	}
	if in.ConfirmBranch != "" && !externalissue.ValidBranch(in.ConfirmBranch) {
		writeError(w, 400, "invalid confirm branch")
		return
	}
	ctx := r.Context()
	i := h.syndraBranchImporter(h.Queries)
	scope, err := i.BranchScope(ctx, bug, in.Repo)

	// Determine actor identity early so that when a reassigned Syndra owner
	// personally triggers the expert via a comment on the original Bug
	// (e.g. QTB-2365), we can transparently record their manual delegation.
	actorType, actorID := h.resolveActor(r, requestUserID(r), uuidToString(bug.WorkspaceID))
	var activeTask db.AgentTaskQueue
	var hasTask bool
	if actorType == "agent" {
		activeTask, hasTask = h.taskFromRequestHeader(r)
		if !hasTask || activeTask.IssueID != bug.ID || activeTask.AgentID != bug.AssigneeID || uuidToString(activeTask.AgentID) != actorID || bug.AssigneeType.String != "agent" || (in.Review != nil && (activeTask.Status != "running" || activeTask.ChatSessionID.Valid)) {
			writeError(w, 403, "not the assigned bug task")
			return
		}
		agent, aErr := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: bug.AssigneeID, WorkspaceID: bug.WorkspaceID})
		if aErr != nil {
			branchError(w, aErr)
			return
		}
		shared, sErr := externalissue.IsWorkspaceBugExpert(ctx, h.Queries, agent, bug.WorkspaceID)
		if sErr != nil {
			branchError(w, sErr)
			return
		}
		if !shared {
			writeError(w, 403, "assigned agent is not the workspace bug repair expert")
			return
		}
		if errors.Is(err, externalissue.ErrBranchInput) && !isTerminalTaskStatus(activeTask.Status) && !activeTask.ChatSessionID.Valid && activeTask.OriginatorUserID.Valid {
			if _, okOwnerComment, cErr := h.findOwnerTriggerComment(ctx, bug, activeTask, activeTask.OriginatorUserID, true); cErr == nil && okOwnerComment {
				if delegated, dErr := i.AutoDelegateFromOwnerComment(ctx, bug, bug.AssigneeID, activeTask.OriginatorUserID); dErr == nil && delegated {
					scope, err = i.BranchScope(ctx, bug, in.Repo)
				}
			}
		}
	}
	if err != nil {
		branchError(w, err)
		return
	}
	if actorType == "agent" {
		if isTerminalTaskStatus(activeTask.Status) || uuidToString(activeTask.OriginatorUserID) != scope.Member {
			writeError(w, 409, "Syndra assignee changed; preserve work and hand off to the current member")
			return
		}
	} else if actorID != scope.Member {
		writeError(w, 403, "not the current Syndra assignee")
		return
	}
	result := map[string]any{"scope": scope, "marker": scope.Marker()}
	_, manual, err := externalissue.ManualRepair(ctx, h.Queries, bug)
	if err != nil {
		branchError(w, err)
		return
	}
	if manual {
		result["manual_repair"] = true
	}
	if in.Review != nil && (actorType != "agent" || r.Header.Get("X-Actor-Source") != "task_token") {
		writeError(w, 403, "requires the assigned repair run")
		return
	}
	resolved := func(state, branch, decision string) {
		result["state"], result["branch"], result["decision_comment_id"] = state, branch, decision
		if manual && branch == "test" {
			writeError(w, 409, "choose a development branch distinct from test")
			return
		}
		if in.Review != nil {
			ws, e := h.Queries.GetWorkspace(ctx, bug.WorkspaceID)
			if e != nil {
				branchError(w, e)
				return
			}
			task, valid := h.taskFromRequestHeader(r)
			if !valid {
				writeError(w, 403, "missing review run")
				return
			}
			review, e := h.registerBugCodeReview(ctx, bug, scope, branch, decision, service.IssueIdentifier(ws.IssuePrefix, bug.Number), task.ID, *in.Review)
			if e != nil {
				branchError(w, e)
				return
			}
			result["code_review"] = review
		} else if review, ok, e := externalissue.ReadBugReview(ctx, h.Queries, bug, scope, branch, decision); e != nil {
			branchError(w, e)
			return
		} else if ok {
			result["code_review"] = review
		}
		writeJSON(w, 200, result)
	}

	// Read or seed personal version branch state from dedicated storage (never creating a separate task card).
	personal, reopened, err := i.ResolveOrSeedPersonalBranch(ctx, bug, scope, in.Candidates, in.MissingDecision)
	if err != nil {
		branchError(w, err)
		return
	}
	if reopened {
		result["reopened"] = true
	}

	// Same-task confirmation: when the current verified owner already confirmed
	// the branch in the Bug comment thread (or directly via member call), persist
	// it right here so this exact run can continue immediately without blocking.
	if in.ConfirmBranch != "" {
		if manual && in.ConfirmBranch == "test" {
			writeError(w, 409, "choose a development branch distinct from test")
			return
		}
		candidates := mergeUniqueBranches(externalissue.DecodeBranchCandidates(personal.Candidates), in.Candidates)
		var commentID pgtype.UUID
		decisionID := uuidToString(dbid.NewV7())
		decisionSource := "member_api"
		if actorType == "agent" {
			if activeTask.Status != "running" || activeTask.ChatSessionID.Valid {
				writeError(w, 403, "in-task branch confirmation requires an active issue run")
				return
			}
			ownerComment, found, cErr := h.findOwnerTriggerComment(ctx, bug, activeTask, parseUUID(scope.Member), false)
			if cErr != nil {
				branchError(w, cErr)
				return
			}
			if !found {
				writeError(w, 409, "未找到当前负责人在本单的分支确认回复，请先由负责人确认分支")
				return
			}
			ev := externalissue.FeishuBranchEvidence{UserText: ownerComment.Content}
			// A real human reply comment (TriggerCommentID) may pick any discovered
			// candidate semantically ("用第二个", "确定使用该分支") or name another ref;
			// an initial direct run without a trigger comment (e.g. "用 v3.1560 帮我修")
			// must explicitly contain the branch ref so "帮我修一下" cannot self-confirm.
			matchCandidates := candidates
			if !activeTask.TriggerCommentID.Valid || ownerComment.ID != activeTask.TriggerCommentID {
				matchCandidates = nil
			}
			if !ev.SupportsBranch(in.ConfirmBranch, matchCandidates) {
				writeError(w, 409, "当前负责人的回复尚未明确对应到该分支，请先核对后再确认")
				return
			}
			commentID = ownerComment.ID
			decisionID = uuidToString(ownerComment.ID)
			decisionSource = "issue_comment"
		}
		tx, tErr := h.TxStarter.Begin(ctx)
		if tErr != nil {
			branchError(w, tErr)
			return
		}
		defer tx.Rollback(ctx)
		q := h.Queries.WithTx(tx)
		var waiters []db.LocalSyndraBranchWait
		if in.Once {
			if _, oErr := externalissue.ConfirmBugOverrideInTx(ctx, q, bug, scope, in.ConfirmBranch, decisionID, commentID); oErr != nil {
				branchError(w, oErr)
				return
			}
		} else {
			var cErr error
			personal, waiters, cErr = externalissue.ConfirmPersonalBranchInTx(ctx, q, scope, in.ConfirmBranch, candidates, decisionID, decisionSource, bug.ID, commentID)
			if cErr != nil {
				branchError(w, cErr)
				return
			}
		}
		if err := tx.Commit(ctx); err != nil {
			branchError(w, err)
			return
		}
		if err := i.EndBranchWait(ctx, bug, scope); err != nil {
			branchError(w, err)
			return
		}
		if !in.Once && len(waiters) > 0 {
			i.ResumeBranchWaiters(ctx, waiters, scope, in.ConfirmBranch, bug.ID)
		}
		if in.Once {
			resolved("issue_override", in.ConfirmBranch, decisionID)
		} else {
			resolved("personal_default", personal.Branch, personal.DecisionID)
		}
		return
	}

	// Per-issue override takes precedence over personal version default.
	branchOverride, id, err := externalissue.BugBranchOverride(ctx, h.Queries, bug, scope)
	if err == nil {
		if !externalissue.ValidBranch(branchOverride) {
			writeError(w, 409, "invalid per-issue branch; ask the current assignee to correct it")
			return
		}
		if err := i.EndBranchWait(ctx, bug, scope); err != nil {
			branchError(w, err)
			return
		}
		resolved("issue_override", branchOverride, id)
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		branchError(w, err)
		return
	}

	if personal.Status == "confirmed" && personal.Branch != "" {
		resolved("personal_default", personal.Branch, personal.DecisionID)
		return
	}

	ws, err := h.Queries.GetWorkspace(ctx, bug.WorkspaceID)
	if err != nil {
		branchError(w, err)
		return
	}
	inline := ws.Slug == externalissue.ExpertWorkspace && externalissue.IsSyndraBug(bug)
	candidates := externalissue.DecodeBranchCandidates(personal.Candidates)
	result["state"] = "waiting"
	result["candidates"] = candidates
	if inline {
		result["reply_on_bug"] = true
	}
	if actorType == "agent" {
		originator := h.invokeOriginatorFromRequest(r, actorType, actorID)
		if originator == "" {
			writeError(w, 403, "a human originator is required to register a branch wait")
			return
		}
		wait, err := i.RegisterBranchWait(ctx, bug, scope, bug.AssigneeID)
		if err != nil {
			branchError(w, err)
			return
		}
		waitID := uuidToString(wait.WaitID)
		result["wait_id"] = waitID
		result["wakeup_id"] = waitID
		if inline {
			if err := i.NotifyBranchWait(ctx, bug, scope, wait.WaitID, service.IssueIdentifier(ws.IssuePrefix, bug.Number), reopened, candidates); err != nil {
				branchError(w, err)
				return
			}
		}
	}
	writeJSON(w, 200, result)
}
