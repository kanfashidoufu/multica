package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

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
		json.NewEncoder(w).Encode(map[string]any{"authorized": true, "issue_key": "QTB-1"})
	}))
	defer srv.Close()
	d := &Daemon{client: NewClient(srv.URL)}
	call := func(token string, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/repo/syndra-gitee-pr", strings.NewReader(`{"issue":"QTB-1","operation":"ensure","repo":"example/work","base":"v1","head":"bug/QTB-1-fix","sha":"`+sha+`","title":"fix"}`))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		d.giteeRepairPRHandler()(w, r)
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
