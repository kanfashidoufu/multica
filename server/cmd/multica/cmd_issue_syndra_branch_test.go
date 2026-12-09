package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestRunIssueSyndraBranchFlags(t *testing.T) {
	var mu sync.Mutex
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/issues/QTB-2410":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "issue-2410", "identifier": "QTB-2410"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/issues/issue-2410/syndra-branch":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode body: %v", err)
			}
			mu.Lock()
			gotBody = body
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "personal_default", "branch": body["confirm_branch"]})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	setCLITestServerEnv(t, srv.URL)
	t.Setenv("MULTICA_TOKEN", "mat_test-token")

	// --once without --confirm must fail before calling the server.
	bad := newIssueSyndraBranchCmd()
	_ = bad.Flags().Set("repo", "git@gitee.com:qtb/app.git")
	_ = bad.Flags().Set("once", "true")
	if err := runIssueSyndraBranch(bad, []string{"QTB-2410"}); err == nil || !strings.Contains(err.Error(), "--once requires --confirm") {
		t.Fatalf("expected --once validation error, got %v", err)
	}

	// --confirm with --once sends confirm_branch and once: true.
	cmd := newIssueSyndraBranchCmd()
	_ = cmd.Flags().Set("repo", "git@gitee.com:qtb/app.git")
	_ = cmd.Flags().Set("candidate", "v3.1560")
	_ = cmd.Flags().Set("confirm", "v3.1560")
	_ = cmd.Flags().Set("once", "true")
	if err := runIssueSyndraBranch(cmd, []string{"QTB-2410"}); err != nil {
		t.Fatalf("runIssueSyndraBranch: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotBody["confirm_branch"] != "v3.1560" || gotBody["once"] != true || gotBody["repo"] != "git@gitee.com:qtb/app.git" {
		t.Fatalf("unexpected request payload: %+v", gotBody)
	}
}
