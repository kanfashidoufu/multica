package handler

import (
	"encoding/json"
	"fmt"
	"github.com/multica-ai/multica/server/pkg/giteepr"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func (h *Handler) SyndraGiteePR(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Actor-Source") != "task_token" {
		writeError(w, 403, "requires the assigned repair run")
		return
	}
	bug, ok := h.loadIssueForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	task, ok := h.taskFromRequestHeader(r)
	if !ok || task.Status != "running" || task.ChatSessionID.Valid || task.IssueID != bug.ID || r.Header.Get("X-Workspace-ID") != uuidToString(bug.WorkspaceID) || task.AgentID != bug.AssigneeID || bug.AssigneeType.String != "agent" || r.Header.Get("X-Agent-ID") != uuidToString(task.AgentID) || bug.Status == "done" || bug.Status == "cancelled" {
		writeError(w, 403, "not an active assigned issue run")
		return
	}
	h.syndraGiteeDelivery(w, r, bug, task, false)
}

// Only the bound runtime, after reading the resulting ref from Gitee, may
// record completion. The repair agent's task token can request checks, not
// manufacture a remote merge receipt.
func (h *Handler) RecordSyndraDirectMerge(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Actor-Source") == "task_token" {
		writeError(w, 403, "runtime verification required")
		return
	}
	task, ws, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "taskId"))
	if !ok {
		return
	}
	if !task.IssueID.Valid || task.ChatSessionID.Valid || task.Status != "running" {
		writeError(w, 403, "not an active issue run")
		return
	}
	bug, err := h.Queries.GetIssueInWorkspace(r.Context(), db.GetIssueInWorkspaceParams{WorkspaceID: parseUUID(ws), ID: task.IssueID})
	if err != nil || bug.AssigneeType.String != "agent" || bug.AssigneeID != task.AgentID || bug.Status == "done" || bug.Status == "cancelled" {
		writeError(w, 409, "repair assignment changed")
		return
	}
	h.syndraGiteeDelivery(w, r, bug, task, true)
}

func (h *Handler) syndraGiteeDelivery(w http.ResponseWriter, r *http.Request, bug db.Issue, task db.AgentTaskQueue, runtimeReceipt bool) {
	ctx := r.Context()
	ws, err := h.Queries.GetWorkspace(ctx, bug.WorkspaceID)
	if err != nil || ws.Slug != externalissue.ExpertWorkspace {
		writeError(w, 403, "not the expert workspace")
		return
	}
	agent, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{WorkspaceID: ws.ID, ID: task.AgentID})
	if err != nil {
		writeError(w, 403, "expert not found")
		return
	}
	ok, err := externalissue.IsWorkspaceBugExpert(ctx, h.Queries, agent, ws.ID)
	if err != nil || !ok {
		writeError(w, 403, "not the shared repair expert")
		return
	}
	var p giteepr.GiteePRRequest
	key := service.IssueIdentifier(ws.IssuePrefix, bug.Number)
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768)).Decode(&p) != nil || !p.Valid(key) || !externalissue.ValidBranch(p.Base) || (p.Operation != "proof" && !externalissue.ValidBranch(p.Head)) {
		writeError(w, 400, "invalid PR request or task branch")
		return
	}
	if runtimeReceipt != (p.Operation == "record-direct") {
		writeError(w, 403, "runtime verification required for a direct merge receipt")
		return
	}
	direct := p.Operation == "check-direct" || p.Operation == "verify-direct" || p.Operation == "record-direct"
	if !direct && p.Operation != "ensure" && p.Operation != "authorize" && p.Operation != "record-pr" {
		writeError(w, 400, "unsupported Gitee delivery operation")
		return
	}
	repoKey := "gitee.com/" + p.Repo
	if !slices.ContainsFunc(parseWorkspaceRepos(ws.Repos), func(repo RepoData) bool {
		return externalissue.BranchScope{Repo: repoKey}.MatchesRepoURL(repo.URL)
	}) {
		writeError(w, 403, "repository is not registered in this workspace")
		return
	}
	if externalissue.IsSyndraBug(bug) {
		i := h.syndraBranchImporter(h.Queries)
		scope, err := i.BranchScope(ctx, bug, "https://"+repoKey)
		if err != nil && task.OriginatorUserID.Valid {
			if _, okOwnerComment, cErr := h.findOwnerTriggerComment(ctx, bug, task, task.OriginatorUserID, true); cErr == nil && okOwnerComment {
				if delegated, dErr := i.AutoDelegateFromOwnerComment(ctx, bug, bug.AssigneeID, task.OriginatorUserID); dErr == nil && delegated {
					scope, err = i.BranchScope(ctx, bug, "https://"+repoKey)
				}
			}
		}
		if err != nil || scope.Member != uuidToString(task.OriginatorUserID) {
			writeError(w, 403, "enrollment or current assignee does not match")
			return
		}
	}
	if p.Operation == "record-direct" {
		if _, e := h.Queries.FinishBugReviewMerge(ctx, db.FinishBugReviewMergeParams{
			WorkspaceID: ws.ID, IssueID: bug.ID, Repo: repoKey, AgentID: agent.ID,
			Target: p.Base, Head: p.Head, Sha: p.SHA, MergeSha: p.Integrated,
		}); e != nil {
			branchError(w, e)
			return
		}
	}
	if p.Operation == "record-pr" {
		url := fmt.Sprintf("https://gitee.com/%s/pulls/%d", p.Repo, p.Number)
		if _, e := h.Queries.FinishBugReviewPR(ctx, db.FinishBugReviewPRParams{
			WorkspaceID: ws.ID, IssueID: bug.ID, Repo: repoKey, AgentID: agent.ID,
			Target: p.Base, Head: p.Head, Sha: p.SHA, PrUrl: url,
		}); e != nil {
			branchError(w, e)
			return
		}
	}
	returnedCode := p.ReviewCode
	if returnedCode == "" {
		if row, e := h.Queries.GetBugCodeReview(ctx, db.GetBugCodeReviewParams{WorkspaceID: ws.ID, IssueID: bug.ID, Repo: repoKey}); e == nil {
			var rev externalissue.BugReview
			if json.Unmarshal(row.Review, &rev) == nil && rev.Code != "" {
				returnedCode = rev.Code
			}
		}
	}
	writeJSON(w, 200, map[string]any{"authorized": true, "issue_key": key, "review_code": returnedCode})
}
