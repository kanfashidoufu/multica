package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
)

var testedHead = regexp.MustCompile(`^[0-9a-f]{40}$`)
var prNumber = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)

func (h *Handler) registerManualTestReview(ctx context.Context, bug db.Issue, scope externalissue.BranchScope, branch, decision, pr, sha string) (externalissue.ManualTestReview, error) {
	var none externalissue.ManualTestReview
	prefix := ""
	switch {
	case strings.HasPrefix(scope.Repo, "gitee.com/"):
		prefix = "https://" + scope.Repo + "/pulls/"
	case strings.HasPrefix(scope.Repo, "github.com/"):
		prefix = "https://" + scope.Repo + "/pull/"
	}
	if prefix == "" || !strings.HasPrefix(pr, prefix) || !prNumber.MatchString(strings.TrimPrefix(pr, prefix)) || !testedHead.MatchString(sha) || decision == "" {
		return none, fmt.Errorf("%w: expected a canonical PR URL and validated version head", externalissue.ErrBranchInput)
	}
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return none, err
	}
	defer tx.Rollback(ctx)
	q := h.Queries.WithTx(tx)
	current, err := q.LockIssueForDescriptionUpdate(ctx, db.LockIssueForDescriptionUpdateParams{WorkspaceID: bug.WorkspaceID, ID: bug.ID})
	if err != nil {
		return none, err
	}
	ws, err := q.GetWorkspace(ctx, bug.WorkspaceID)
	if err != nil {
		return none, err
	}
	grant, ok, err := externalissue.ManualRepair(ctx, q, current)
	if err != nil {
		return none, err
	}
	if !ok || grant.MemberID.String() != scope.Member || grant.AgentID != bug.AssigneeID || current.Revision != bug.Revision || !slices.ContainsFunc(parseWorkspaceRepos(ws.Repos), func(r RepoData) bool { return scope.MatchesRepoURL(r.URL) }) {
		return none, externalissue.ErrBranchInput
	}
	reviews, err := externalissue.DecodeTestReviews(grant)
	if err != nil {
		return none, err
	}
	old := reviews[scope.Repo]
	if old.Branch == branch && old.Decision == decision && old.URL == pr && old.SHA == sha {
		return old, nil
	}
	review := externalissue.ManualTestReview{Branch: branch, Decision: decision, URL: pr, SHA: sha, Code: strings.ReplaceAll(uuid.NewString(), "-", "")[:12]}
	reviews[scope.Repo] = review
	if err = externalissue.SaveTestReviews(ctx, q, grant, reviews); err != nil {
		return none, err
	}
	changed := current.Status != "in_review"
	if changed {
		current, err = q.UpdateIssue(ctx, db.UpdateIssueParams{
			ID: current.ID, Status: util.StrToText("in_review"), AssigneeType: current.AssigneeType, AssigneeID: current.AssigneeID,
			StartDate: current.StartDate, DueDate: current.DueDate, ParentIssueID: current.ParentIssueID, ProjectID: current.ProjectID, Stage: current.Stage,
		})
		if err != nil {
			return none, err
		}
	}
	body := fmt.Sprintf("版本分支 %s 的修改已准备好。要把这次提交合入 test 吗？\nPR：%s\n提交：%s\n引用本条回复“同意”，或在这个话题回复：同意合入 test %s", branch, pr, sha, review.Code)
	var notify inbox.Deferred
	details, _ := json.Marshal(map[string]string{"reason": "syndra_test_review", "repo": scope.Repo, "code": review.Code})
	_, inserted, err := inbox.Deliver(ctx, q, &notify, inbox.Notification{IssueStatus: &current.Status, Params: db.CreateInboxItemParams{ID: dbid.NewV7(), WorkspaceID: bug.WorkspaceID, IssueID: bug.ID, RecipientType: "member", RecipientID: grant.MemberID, Type: "mentioned", Severity: "action_required", Title: bug.Title, Body: util.StrToText(body), ActorType: util.StrToText("agent"), ActorID: grant.AgentID, Details: details}})
	if err != nil {
		return none, err
	}
	if !inserted {
		return none, fmt.Errorf("%w: could not deliver test review to the current member", externalissue.ErrBranchInput)
	}
	if err = tx.Commit(ctx); err != nil {
		return none, err
	}
	if changed {
		h.publishIssueSnapshots(ctx, []db.Issue{current}, "agent", uuidToString(grant.AgentID))
	}
	notify.Flush(h.Bus)
	return review, nil
}
