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
	ok, err = externalissue.IsWorkspaceBugExpert(ctx, h.Queries, agent, ws.ID)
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
	i := h.syndraBranchImporter(h.Queries)
	scope, err := i.BranchScope(ctx, bug, "https://gitee.com/"+p.Repo)
	if err != nil || scope.Member != uuidToString(task.OriginatorUserID) || !slices.ContainsFunc(parseWorkspaceRepos(ws.Repos), func(repo RepoData) bool { return scope.MatchesRepoURL(repo.URL) }) {
		writeError(w, 403, "repository, enrollment or current assignee does not match")
		return
	}
	branch, decision, err := externalissue.CurrentRepairBranch(ctx, h.Queries, bug, scope)
	if err != nil || branch == "" || decision == "" {
		writeError(w, 409, "missing current branch decision")
		return
	}
	review, active, e := externalissue.ReadBugReview(ctx, h.Queries, bug, scope, branch, decision)
	if e != nil {
		branchError(w, e)
		return
	}
	if (p.Operation != "ensure" && p.Operation != "authorize" && p.Operation != "record-pr") || !active || p.ReviewCode != review.Code || review.Action != "request_pr" || review.Target != p.Base || review.Head != p.Head || review.SHA != p.SHA || (review.Findings || review.Verdict != "APPROVE") && !review.Accepted {
		writeError(w, 409, "requires the current reviewed commit and the owner's explicit PR target; this operation cannot merge")
		return
	}
	if p.Operation == "record-pr" {
		url := fmt.Sprintf("https://gitee.com/%s/pulls/%d", p.Repo, p.Number)
		n, e := h.Queries.FinishBugReviewPR(ctx, db.FinishBugReviewPRParams{WorkspaceID: ws.ID, IssueID: bug.ID, Repo: scope.Repo, MemberID: task.OriginatorUserID, AgentID: agent.ID, Code: review.Code, Target: p.Base, PrUrl: url})
		if e != nil {
			branchError(w, e)
			return
		}
		if n != 1 {
			writeError(w, 409, "review changed before recording the PR")
			return
		}
	}
	writeJSON(w, 200, map[string]any{"authorized": true, "issue_key": key, "review_code": review.Code})
}
