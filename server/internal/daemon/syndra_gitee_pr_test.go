package daemon

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type repairPRTransport func(*http.Request) (*http.Response, error)

func (f repairPRTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGiteeDirectMergeReceiptComesFromRuntime(t *testing.T) {
	const issue = "00000000-0000-4000-8000-000000000001"
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	calls := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p struct{ Operation string }
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
		}
		calls <- r.Header.Get("Authorization") + " " + r.URL.Path + " " + p.Operation
		_ = json.NewEncoder(w).Encode(map[string]any{"authorized": true, "issue_key": "QTB-1", "review_code": "0123456789ab"})
	}))
	defer srv.Close()
	d := &Daemon{client: NewClient(srv.URL)}
	d.client.SetToken("runtime-fixture")
	d.registerActiveRepoCheckoutTask("mat_a", activeRepoCheckoutTask{TaskID: "task-a", IssueID: issue, giteePRToken: "provider-fixture"})
	c := http.Client{Transport: repairPRTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.Path != "/api/v5/repos/example/work/branches/test" || r.Header.Get("Authorization") != "Bearer provider-fixture" {
			t.Fatal("unexpected Gitee request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"name":"test","protected":false,"commit":{"sha":"` + sha + `"}}`)), Header: make(http.Header)}, nil
	})}
	req := httptest.NewRequest("POST", "/repo/syndra-gitee-pr", strings.NewReader(`{"issue":"QTB-1","operation":"verify-direct","review_code":"0123456789ab","repo":"example/work","head":"bug/QTB-1-fix","base":"test","sha":"`+sha+`","integrated":"`+sha+`","target_before":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}`))
	req.Header.Set("Authorization", "Bearer mat_a")
	w := httptest.NewRecorder()
	d.giteeRepairPRHandler(c)(w, req)
	if w.Code != 200 || len(calls) != 2 {
		t.Fatal(w.Code, w.Body.String(), len(calls))
	}
	if <-calls != "Bearer mat_a /api/issues/"+issue+"/syndra-gitee-pr verify-direct" || <-calls != "Bearer runtime-fixture /api/daemon/tasks/task-a/syndra-direct-receipt record-direct" {
		t.Fatal("wrong receipt authority")
	}
}

func TestGiteeRepairUsesClaimedAgentIdentity(t *testing.T) {
	const issue = "00000000-0000-4000-8000-000000000001"
	const code = "0123456789ab"
	const personal = "fixture-agent-private"
	const host = "fixture-service-private"
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const pull = `{"number":7,"html_url":"https://gitee.com/example/work/pulls/7","state":"open","head":{"ref":"bug/QTB-1-fix","sha":"` + sha + `","repo":{"full_name":"example/work"}},"base":{"ref":"v1","repo":{"full_name":"example/work"}}}`
	t.Setenv("PATH", t.TempDir())
	t.Setenv("GITEE_ACCESS_TOKEN", "")
	t.Setenv("GITEE_TOKEN", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), personal) || strings.Contains(string(b), host) || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer mat_") {
			t.Error("provider credential reached Multica")
		}
		if r.Header.Get("Authorization") == "Bearer mat_denied" {
			w.WriteHeader(403)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"authorized": true, "issue_key": "QTB-1", "review_code": code})
	}))
	defer srv.Close()
	d := &Daemon{client: NewClient(srv.URL)}
	agent := &AgentData{Name: "bug修复专家", CustomEnv: map[string]string{"GITEE_TOKEN": "  " + personal + "  ", "OTHER": "kept"}}
	claim := Task{ID: "turn-a", WorkspaceSlug: "qtb-fe", IssueID: issue, Agent: agent}
	scope := activeRepoCheckoutTask{TaskID: claim.ID, IssueID: issue, giteePRToken: takeRepairPRToken(&claim)}
	if claim.Agent.CustomEnv["GITEE_TOKEN"] != "  "+personal+"  " || claim.Agent.CustomEnv["OTHER"] != "kept" || scope.giteePRToken != personal {
		t.Fatal("expected broker token extracted while preserving CustomEnv for runtime Gitee operations")
	}
	d.registerActiveRepoCheckoutTask("mat_a", scope)
	d.registerActiveRepoCheckoutTask("mat_denied", scope)
	claim.IssueID = ""
	claim.Agent = agent
	if takeRepairPRToken(&claim) != "" || claim.Agent.CustomEnv["GITEE_TOKEN"] == "" {
		t.Fatal("chat should keep CustomEnv while not populating issue broker token")
	}
	for _, peer := range []Task{{WorkspaceSlug: "other", IssueID: issue, Agent: agent}, {WorkspaceSlug: "qtb-fe", IssueID: issue, Agent: &AgentData{Name: "another agent", CustomEnv: agent.CustomEnv}}} {
		if takeRepairPRToken(&peer) != "" || peer.Agent.CustomEnv["GITEE_TOKEN"] == "" {
			t.Fatal("other agents' environment changed")
		}
	}
	d.registerActiveRepoCheckoutTask("mat_b", activeRepoCheckoutTask{TaskID: "turn-b", IssueID: issue})
	wantToken := personal
	status, calls, creates := 200, 0, 0
	client := http.Client{Transport: repairPRTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Scheme != "https" || r.URL.Host != "gitee.com" || r.Header.Get("Authorization") != "Bearer "+wantToken || strings.Contains(r.URL.String(), wantToken) {
			t.Fatal("wrong credential or destination")
		}
		body := ""
		switch {
		case status != 200:
			body = "private provider diagnostic: " + wantToken
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/pulls"):
			body = "[]"
			if creates > 0 {
				body = "[" + pull + "]"
			}
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/branches/bug/QTB-1-fix"):
			body = `{"commit":{"sha":"` + sha + `"}}`
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/pulls"):
			creates++
			body = pull
		default:
			t.Fatal("unexpected provider call")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	call := func(mat, op string, want int) string {
		t.Helper()
		req := httptest.NewRequest("POST", "/repo/syndra-gitee-pr", strings.NewReader(`{"issue":"QTB-1","operation":"`+op+`","review_code":"`+code+`","repo":"example/work","head":"bug/QTB-1-fix","base":"v1","sha":"`+sha+`","title":"fix","GITEE_TOKEN":"body-must-not-set-identity"}`))
		req.Header.Set("Authorization", "Bearer "+mat)
		w := httptest.NewRecorder()
		d.giteeRepairPRHandler(client)(w, req)
		body := w.Body.String()
		if w.Code != want || strings.Contains(body, personal) || strings.Contains(body, host) {
			t.Fatalf("unexpected PR response (HTTP %d); body omitted", w.Code)
		}
		return body
	}
	call("mat_denied", "ensure", 403)
	call("mat_a", "authorize", 200)
	call("mat_b", "ensure", 502) // No host identity, and cannot borrow turn-a's token.
	if calls != 0 {
		t.Fatal("provider reached before authorization or without credentials")
	}
	call("mat_a", "ensure", 200) // Agent setting alone, no daemon env or CLI.
	// Also works without a formal review_code (direct user PR request).
	noCodeReq := httptest.NewRequest("POST", "/repo/syndra-gitee-pr", strings.NewReader(`{"issue":"QTB-1","operation":"authorize","repo":"example/work","head":"fix/custom","base":"v1","sha":"`+sha+`","title":"fix"}`))
	noCodeReq.Header.Set("Authorization", "Bearer mat_a")
	noCodeW := httptest.NewRecorder()
	d.giteeRepairPRHandler(client)(noCodeW, noCodeReq)
	if noCodeW.Code != 200 {
		t.Fatalf("expected PR authorize without review_code to succeed, got %d %s", noCodeW.Code, noCodeW.Body.String())
	}
	t.Setenv("GITEE_TOKEN", host)
	call("mat_a", "ensure", 200)
	if creates != 1 || calls != 4 {
		t.Fatal("did not create then reuse a single PR")
	}
	status = 403
	if b := call("mat_a", "ensure", 502); !strings.Contains(b, "Gitee HTTP 403") || calls != 5 {
		t.Fatal("provider refusal lost or retried as another account")
	}
	status = 200
	wantToken = host
	call("mat_b", "ensure", 200) // No agent override: existing host fallback remains.
	d.clearActiveRepoCheckoutTask("mat_a")
	call("mat_a", "ensure", 401)
	if calls != 6 {
		t.Fatal("inactive turn reached provider")
	}
}

func TestGiteeRepairUsesHostCLIOnlyAfterActiveTaskAuthorization(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixture")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("GITEE_TOKEN", "")
	t.Setenv("GITEE_ACCESS_TOKEN", "")
	log := filepath.Join(dir, "calls")
	t.Setenv("FIXTURE_CALLS", log)
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	script := `#!/bin/sh
echo call >> "$FIXTURE_CALLS"
case "$2" in
 *"?"*) echo '[]';;
 */branches/*) echo '{"commit":{"sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}';;
 */pulls) echo '{"number":7,"html_url":"https://gitee.com/example/work/pulls/7","state":"open","head":{"ref":"bug/QTB-1-fix","sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","repo":{"full_name":"example/work"}},"base":{"ref":"v1","repo":{"full_name":"example/work"}}}';;
 *) exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gitee"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	const issue = "00000000-0000-4000-8000-000000000001"
	allowed := false
	authCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authCalls++
		if r.URL.Path != "/api/issues/"+issue+"/syndra-gitee-pr" || r.Header.Get("Authorization") != "Bearer mat_fixture" || !allowed {
			w.WriteHeader(403)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"authorized": true, "issue_key": "QTB-1", "review_code": "0123456789ab"})
	}))
	defer srv.Close()
	d := &Daemon{client: NewClient(srv.URL)}
	call := func(token string, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/repo/syndra-gitee-pr", strings.NewReader(`{"issue":"QTB-1","operation":"ensure","review_code":"0123456789ab","repo":"example/work","base":"v1","head":"bug/QTB-1-fix","sha":"`+sha+`","title":"fix"}`))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		d.giteeRepairPRHandler(http.Client{})(w, r)
		if w.Code != want {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		if want == 200 && !strings.Contains(w.Body.String(), "https://gitee.com/example/work/pulls/7") {
			t.Fatal(w.Body.String())
		}
	}
	call("mat_unknown", 401)
	d.registerActiveRepoCheckoutTask("mat_fixture", activeRepoCheckoutTask{TaskID: "task"})
	call("mat_fixture", 403)
	if authCalls != 0 {
		t.Fatal("chat reached issue authorization")
	}
	d.registerActiveRepoCheckoutTask("mat_fixture", activeRepoCheckoutTask{TaskID: "task", IssueID: issue})
	call("mat_fixture", 403)
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatal("unauthorized caller used the host identity")
	}
	allowed = true
	call("mat_fixture", 200)
	b, err := os.ReadFile(log)
	if err != nil || strings.Count(string(b), "call") != 3 {
		t.Fatal("expected scoped lookup, branch check and one create", err)
	}
}
