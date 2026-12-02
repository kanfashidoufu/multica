package handler

import (
	"encoding/json"
	"errors"
	"github.com/multica-ai/multica/server/pkg/giteepr"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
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
	base, _, err := h.syndraIssueBranchOverride(ctx, bug, scope)
	if errors.Is(err, pgx.ErrNoRows) {
		ticket, e := scope.ExistingTicket(ctx, h.Queries, ws.ID)
		if e != nil || ticket.Status != "done" {
			writeError(w, 409, "confirm the current version branch first")
			return
		}
		base, _, err = externalissue.ConfirmedBranch(ctx, h.Queries, ticket, scope)
	}
	target := p.Base
	testPR := p.Operation == "ensure-test" || p.Operation == "check-test"
	if testPR || base == "test" {
		_, active, e := externalissue.ManualRepair(ctx, h.Queries, bug)
		if e != nil || (testPR && !active) || (active && base == "test") {
			writeError(w, 403, "test promotion requires a manual repair and a distinct confirmed version branch")
			return
		}
	}
	if testPR {
		target = p.Head
	}
	if err != nil || base != target {
		writeError(w, 409, "base is not the current confirmed version branch")
		return
	}
	writeJSON(w, 200, map[string]any{"authorized": true, "issue_key": key})
}
