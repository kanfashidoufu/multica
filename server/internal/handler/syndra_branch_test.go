package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestSyndraDecisionReceiptIsNotPubliclyWritable(t *testing.T) {
	h := ProtectSyndraBranchReceipt(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	for _, method := range []string{"PUT", "DELETE"} {
		for key, status := range map[string]int{externalissue.BranchDecisionKey: 403, "waiting_on": 204} {
			req := withURLParam(newRequest(method, "/", nil), "key", key)
			testutil.Call(t, h.ServeHTTP, req).Want(status)
		}
	}
}

func TestSyndraPersonalBranchesAndWaiters(t *testing.T) {
	t.Setenv("MULTICA_EXTERNAL_BUG_AUTOMATION_ASSIGNEES", handlerTestName+",Branch tester")
	ws := dbfx.Workspace(t, "Branch choices", "branch-"+uuid.NewString(), testutil.Cols{"issue_prefix": "BC"})
	f := testutil.New(testPool, ws, testUserID)
	other := f.User(t, "Branch tester", uuid.NewString()+"@example.test")
	nonPilot := f.User(t, "NonPilot Owner", uuid.NewString()+"@example.test")
	f.Member(t, ws, testUserID, "owner")
	f.Member(t, ws, other, "member")
	f.Member(t, ws, nonPilot, "member")
	runtimeID := f.Runtime(t, "Branch runtime")
	agent := f.Agent(t, externalissue.BugExpertName, runtimeID, testutil.Cols{"visibility": "workspace", "permission_mode": "public_to"})
	f.Insert(t, "agent_invocation_target", testutil.Cols{"agent_id": agent, "target_type": "workspace", "target_id": ws})
	for _, table := range []string{"local_syndra_personal_branch", "local_syndra_branch_wait", "local_syndra_branch_override", "local_syndra_manual_repair", "issue", "inbox_item", "issue_wakeup", "comment", "activity_log"} {
		f.Cleanup(t, "DELETE FROM "+table+" WHERE workspace_id=$1", ws)
	}
	f.Cleanup(t, "DELETE FROM issue_subscriber WHERE issue_id IN (SELECT id FROM issue WHERE workspace_id=$1)", ws)
	f.Cleanup(t, "DELETE FROM agent_task_queue WHERE issue_id IN (SELECT id FROM issue WHERE workspace_id=$1)", ws)
	f.Cleanup(t, "DELETE FROM issue_wakeup_receipt WHERE wakeup_id IN (SELECT id FROM issue_wakeup WHERE workspace_id=$1)", ws)
	bug := func(name, assignee string, auto bool) string {
		key := "syndra:prod:version_bug:" + uuid.NewString()
		m := map[string]any{"external_source": "syndra", "external_key": key, "bug_entity_type": "version_bug", "bug_assignee_name": name, "sync_source_env": "prod", "bug_version_id": 42}
		if auto {
			m["multica_bug_automation"] = true
		}
		meta, _ := json.Marshal(m)
		originID := util.UUIDToString(externalissue.SyndraBugOriginID("prod", "version_bug", key))
		return f.Issue(t, "Imported", testutil.Cols{"origin_type": "external_issue", "origin_id": originID, "metadata": meta, "assignee_type": "agent", "assignee_id": assignee})
	}
	a, b, c := bug(handlerTestName, agent, true), bug(handlerTestName, agent, true), bug("Branch tester", agent, true)
	f.Exec(t, "UPDATE workspace SET issue_counter=(SELECT max(number) FROM issue WHERE workspace_id=$1) WHERE id=$1", ws)
	repo := "https://github.com/example/repo.git"
	type answer struct {
		State, Branch, Marker string
		Ticket                string   `json:"confirmation_issue_id"`
		WaitID                string   `json:"wait_id"`
		Wake                  string   `json:"wakeup_id"`
		Reply                 string   `json:"decision_comment_id"`
		Candidates            []string `json:"candidates"`
	}
	call := func(user, issue, task string, payload map[string]any, want int) answer {
		t.Helper()
		req := withURLParam(newRequestAs(user, "POST", "/", payload), "id", issue)
		req.Header.Set("X-Workspace-ID", ws)
		if task != "" {
			testutil.WithHeaders(req, "X-Actor-Source", "task_token", "X-Agent-ID", agent, "X-Task-ID", task)
		}
		var ans answer
		testutil.Call(t, testHandler.ResolveSyndraBranch, req).Want(want).JSON(&ans)
		return ans
	}
	start := func(issue, originator string, triggerComment string) string {
		cols := testutil.Cols{"runtime_id": runtimeID, "issue_id": issue, "originator_user_id": originator, "accountable_user_id": originator, "status": "running"}
		if triggerComment != "" {
			cols["trigger_comment_id"] = triggerComment
		}
		return f.Task(t, agent, cols)
	}

	// Probe first without candidates (reproducing QTB-2437), then resolve concurrently with candidates.
	ta, tb := start(a, testUserID, ""), start(b, testUserID, "")
	probe := call(testUserID, a, ta, map[string]any{"repo": repo}, 200)
	if probe.State != "waiting" || probe.Ticket != "" || probe.WaitID == "" {
		t.Fatalf("unexpected probe response (must not create confirmation issue): %+v", probe)
	}
	var wg sync.WaitGroup
	responses := make([]*httptest.ResponseRecorder, 2)
	for j, pair := range [][2]string{{a, ta}, {b, tb}} {
		req := withURLParam(newRequestAs(testUserID, "POST", "/", map[string]any{"repo": repo, "candidates": []string{"feature/v3_wn", "v3_wn"}}), "id", pair[0])
		req.Header.Set("X-Workspace-ID", ws)
		testutil.WithHeaders(req, "X-Actor-Source", "task_token", "X-Agent-ID", agent, "X-Task-ID", pair[1])
		responses[j] = httptest.NewRecorder()
		wg.Add(1)
		go func() { defer wg.Done(); testHandler.ResolveSyndraBranch(responses[j], req) }()
	}
	wg.Wait()
	var pending [2]answer
	for j, r := range responses {
		if r.Code != 200 {
			t.Fatalf("concurrent lookup %d: %d %s", j, r.Code, r.Body.String())
		}
		if err := json.Unmarshal(r.Body.Bytes(), &pending[j]); err != nil {
			t.Fatal(err)
		}
	}
	first, second := pending[0], pending[1]
	if first.State != "waiting" || first.Ticket != "" || second.Ticket != "" || first.WaitID != probe.WaitID || second.WaitID == "" || first.WaitID == second.WaitID {
		t.Fatalf("waiting scopes: %+v", pending)
	}
	if len(first.Candidates) != 2 {
		t.Fatalf("candidates were not updated after empty initial probe: %+v", first.Candidates)
	}
	// Verify ZERO extra confirmation issue cards were created.
	if n := f.Count(t, "SELECT count(*) FROM issue WHERE workspace_id=$1", ws); n != 3 {
		t.Fatalf("expected no separate confirmation issues, got %d total issues", n)
	}
	tc := start(c, other, "")
	separate := call(other, c, tc, map[string]any{"repo": repo, "candidates": []string{"v3_other"}}, 200)
	if separate.State != "waiting" || separate.WaitID == "" || separate.Marker == first.Marker {
		t.Fatalf("different members shared a scope: %+v", separate)
	}

	// Guard: initial direct run whose only member comment is "帮我完成修复" (no branch mentioned) cannot self-confirm.
	f.Comment(t, a, "帮我完成修复", testutil.Cols{"author_type": "member", "author_id": testUserID})
	call(testUserID, a, ta, map[string]any{"repo": repo, "candidates": []string{"feature/v3_wn", "v3_wn"}, "confirm_branch": "v3_wn"}, 409)

	// Let initial runs finish as blocked, then reproduce QTB-2410: owner replies "`v3_wn`" directly on Bug a.
	f.Exec(t, "UPDATE issue SET status='blocked' WHERE id IN ($1,$2,$3) AND workspace_id=$4", a, b, c, ws)
	f.Exec(t, "UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE id IN ($1,$2,$3)", ta, tb, tc)
	replyComment := f.Comment(t, a, "`v3_wn`", testutil.Cols{"author_type": "member", "author_id": testUserID})
	ta2 := start(a, testUserID, replyComment)
	confirmed := call(testUserID, a, ta2, map[string]any{"repo": repo, "candidates": []string{"feature/v3_wn", "v3_wn"}, "confirm_branch": "v3_wn"}, 200)
	if confirmed.State != "personal_default" || confirmed.Branch != "v3_wn" || confirmed.Reply != replyComment {
		t.Fatalf("in-task confirmation failed: %+v", confirmed)
	}
	// Sibling Bug b (same owner & version) was automatically queued to resume; Bug a continues in-place without duplicate queue; Bug c (other member) untouched.
	if n := f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND status='queued'", b); n != 1 {
		t.Fatalf("sibling bug b not woken: queued=%d", n)
	}
	if n := f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND status='queued'", a); n != 0 {
		t.Fatalf("current bug a should continue in-place without extra queued run, got %d", n)
	}
	if n := f.Count(t, "SELECT count(*) FROM agent_task_queue WHERE issue_id=$1 AND status='queued'", c); n != 0 {
		t.Fatalf("other member bug c was woken")
	}

	// Future Bug d for the same person + version reuses the personal default immediately without asking.
	d := bug(handlerTestName, agent, true)
	td := start(d, testUserID, "")
	reused := call(testUserID, d, td, map[string]any{"repo": repo, "candidates": []string{"feature/v3_wn", "v3_wn"}}, 200)
	if reused.State != "personal_default" || reused.Branch != "v3_wn" || reused.Reply != replyComment {
		t.Fatalf("subsequent bug did not reuse personal default: %+v", reused)
	}
	if v := call(other, c, "", map[string]any{"repo": repo}, 200); v.State != "waiting" {
		t.Fatal("other member inherited the default")
	}

	// Single-bug one-off override (--once) affects only Bug a, leaving Bug b on personal_default.
	overrideComment := f.Comment(t, a, "这单仅本单用 patch-wn 修", testutil.Cols{"author_type": "member", "author_id": testUserID})
	f.Exec(t, "UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE id=$1", ta2)
	ta3 := start(a, testUserID, overrideComment)
	over := call(testUserID, a, ta3, map[string]any{"repo": repo, "confirm_branch": "patch-wn", "once": true}, 200)
	if over.State != "issue_override" || over.Branch != "patch-wn" {
		t.Fatalf("one-off override failed: %+v", over)
	}
	if v := call(testUserID, b, "", map[string]any{"repo": repo}, 200); v.State != "personal_default" || v.Branch != "v3_wn" {
		t.Fatalf("one-off override leaked to sibling bug: %+v", v)
	}

	// Member direct replacement & missing_decision reopen semantics.
	rep := call(testUserID, b, "", map[string]any{"repo": repo, "confirm_branch": "release_wn"}, 200)
	if rep.State != "personal_default" || rep.Branch != "release_wn" {
		t.Fatalf("member replacement failed: %+v", rep)
	}
	if v := call(testUserID, b, "", map[string]any{"repo": repo, "missing_decision": confirmed.Reply}, 200); v.Branch != "release_wn" {
		t.Fatal("obsolete missing-branch report reopened new decision")
	}
	if v := call(testUserID, b, "", map[string]any{"repo": repo, "missing_decision": rep.Reply}, 200); v.State != "waiting" {
		t.Fatalf("deleted branch not reopened: %+v", v)
	}

	// Reproduce QTB-2365: pilot bug reassigned in Syndra to non-pilot owner who comments directly on the Bug.
	reassigned := bug(handlerTestName, agent, true)
	f.Exec(t, `UPDATE issue SET metadata=jsonb_set(metadata,'{bug_assignee_name}',to_jsonb($2::text)), status='blocked' WHERE id=$1 AND workspace_id=$3`, reassigned, "NonPilot Owner", ws)
	// Without a comment from NonPilot Owner, direct call still rejects.
	call(nonPilot, reassigned, "", map[string]any{"repo": repo}, 409)
	// When NonPilot Owner personally replies on the Bug confirming the branch, auto-delegation + branch confirm succeed in one turn!
	npComment := f.Comment(t, reassigned, "@bug修复专家 确定使用改分支进行修复", testutil.Cols{"author_type": "member", "author_id": nonPilot})
	tnp := start(reassigned, nonPilot, npComment)
	npRes := call(nonPilot, reassigned, tnp, map[string]any{"repo": repo, "candidates": []string{"feature/v3_reassigned"}, "confirm_branch": "feature/v3_reassigned"}, 200)
	if npRes.State != "personal_default" || npRes.Branch != "feature/v3_reassigned" {
		t.Fatalf("QTB-2365 reassigned owner comment did not auto-delegate and confirm: %+v", npRes)
	}

	// Reproduce QTB-2422: pilot bug reassigned to non-pilot owner can also be taken over cleanly via DelegateManualRepair in Feishu!
	reassignedFeishu := bug(handlerTestName, agent, true)
	f.Exec(t, `UPDATE issue SET metadata=jsonb_set(metadata,'{bug_assignee_name}',to_jsonb($2::text)), status='blocked' WHERE id=$1 AND workspace_id=$3`, reassignedFeishu, "NonPilot Owner", ws)
	bugRow, err := testHandler.Queries.GetIssueInWorkspace(t.Context(), db.GetIssueInWorkspaceParams{WorkspaceID: parseUUID(ws), ID: parseUUID(reassignedFeishu)})
	if err != nil {
		t.Fatal(err)
	}
	importer := testHandler.syndraBranchImporter(testHandler.Queries)
	chatTurn := f.Task(t, agent, testutil.Cols{"runtime_id": runtimeID, "status": "completed"})
	if _, _, err := importer.DelegateManualRepair(t.Context(), bugRow, parseUUID(agent), parseUUID(nonPilot), nil, &externalissue.RepairChatRequest{
		Text: "帮我继续修这个", TaskID: parseUUID(chatTurn), CheckTurn: func(*db.Queries) error { return nil },
	}); err != nil {
		t.Fatalf("QTB-2422 reassigned pilot takeover in Feishu failed: %v", err)
	}

	// Reassigning Bug a to another pilot member drops old member's override and blocks old member's run.
	call(other, c, "", map[string]any{"repo": repo, "confirm_branch": "v3_other"}, 200)
	oldRun := start(a, testUserID, "")
	f.Exec(t, `UPDATE issue SET metadata=jsonb_set(metadata,'{bug_assignee_name}',to_jsonb($2::text)) WHERE id=$1 AND workspace_id=$3`, a, "Branch tester", ws)
	if v := call(other, a, "", map[string]any{"repo": repo}, 200); v.Branch != "v3_other" || v.State != "personal_default" {
		t.Fatalf("previous member's override survived reassignment: %+v", v)
	}
	call(testUserID, a, "", map[string]any{"repo": repo}, 403)
	call(testUserID, a, oldRun, map[string]any{"repo": repo}, 409)
}
