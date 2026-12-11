package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/multica-ai/multica/server/pkg/agent"
)

func TestSyndraFeishuBranchSkillHelper(t *testing.T) {
	script := syndraSkillScript(t, "feishu-branch.sh")
	type choiceReq struct {
		Issue, Repo, Branch, Snapshot string
		Replace, Once                 bool
	}
	seen := make(chan choiceReq, 4)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/issues/syndra-feishu-branches" || r.Header.Get("Authorization") != "Bearer mat_test_fixture" {
			t.Error("wrong endpoint or task authorization")
		}
		if r.Method == "POST" {
			var got choiceReq
			if json.NewDecoder(r.Body).Decode(&got) != nil || got.Issue != "QTB-1974" || got.Repo != "example.org/team/repo" || got.Branch != "feature/v3_一二期" || got.Snapshot != "turn-snapshot" {
				t.Error("wrong choice payload", got)
			}
			seen <- got
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	})
	srv := httptest.NewServer(handler)
	defer srv.Close()
	t.Setenv("MULTICA_TOKEN", "mat_test_fixture")
	t.Setenv(agent.TaskEnvFileEnv, "")
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	for _, tc := range []struct {
		args          []string
		replace, once bool
	}{
		{[]string{"options"}, false, false},
		{[]string{"replace", "QTB-1974", "example.org/team/repo", "feature/v3_一二期", "turn-snapshot"}, true, false},
		{[]string{"override", "QTB-1974", "example.org/team/repo", "feature/v3_一二期", "turn-snapshot"}, false, true},
	} {
		c := exec.Command("bash", append([]string{script}, tc.args...)...)
		if out, err := c.CombinedOutput(); err != nil || string(out) != `{"ok":true}` {
			t.Fatalf("helper: %s, %v", out, err)
		}
		if tc.args[0] != "options" {
			got := <-seen
			if got.Replace != tc.replace || got.Once != tc.once {
				t.Fatalf("%s: got replace=%v once=%v", tc.args[0], got.Replace, got.Once)
			}
		}
	}
	t.Setenv("MULTICA_TOKEN", "personal-test")
	if err := exec.Command("bash", script, "options").Run(); err == nil {
		t.Fatal("accepted non-task credentials")
	}
}

func TestSyndraRepairHelper(t *testing.T) {
	script := syndraSkillScript(t, "feishu-branch.sh")
	seen := make(chan map[string]string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/issues/syndra-feishu-repair" || r.Header.Get("Authorization") != "Bearer mat_test_fixture" {
			t.Error("unexpected repair endpoint or actor")
		}
		if r.Method == "POST" {
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["snapshot"] != "snap" || (body["issue"] != "" && body["issue"] != "QTB-2206") {
				t.Error("unexpected repair arguments", body)
			}
			seen <- body
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	t.Setenv(agent.TaskEnvFileEnv, "")
	t.Setenv("MULTICA_TOKEN", "mat_test_fixture")
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	for _, args := range [][]string{{"repair-context"}, {"repair", "snap"}, {"repair", "snap", "QTB-2206"}, {"followup", "snap", "QTB-2206"}} {
		if out, err := exec.Command("bash", append([]string{script}, args...)...).CombinedOutput(); err != nil || string(out) != `{"ok":true}` {
			t.Fatal(args, err, string(out))
		}
		if args[0] != "repair-context" {
			got := <-seen
			if args[0] == "followup" && got["mode"] != "followup" {
				t.Fatal("missing followup mode", got)
			}
		}
	}
}

func TestSyndraReviewChoiceHelper(t *testing.T) {
	script := syndraSkillScript(t, "feishu-branch.sh")
	calls := make(chan string, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/issues/syndra-feishu-review" || r.Header.Get("Authorization") != "Bearer mat_fixture" {
			t.Error("wrong endpoint or identity")
		}
		if r.Method == "GET" && r.URL.Query().Get("issue") != "QTB-42" {
			t.Error("missing scope")
		}
		if r.Method == "POST" {
			var d struct {
				Issue, Snapshot, Action, Target string
				Risk                            bool `json:"accept_risk"`
			}
			if json.NewDecoder(r.Body).Decode(&d) != nil || d.Issue != "QTB-42" || d.Snapshot != "snapshot" || d.Action != "direct_merge" || d.Target != "@version" || !d.Risk {
				t.Error("incorrect decision payload")
			}
		}
		calls <- r.Method
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	t.Setenv(agent.TaskEnvFileEnv, "")
	t.Setenv("MULTICA_TOKEN", "mat_fixture")
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	for _, args := range [][]string{{"reviews", "QTB-42"}, {"decide", "QTB-42", "snapshot", "direct_merge", "@version", "accept-risk"}} {
		if out, err := exec.Command("bash", append([]string{script}, args...)...).CombinedOutput(); err != nil || string(out) != `{"ok":true}` {
			t.Fatalf("%v: %s", err, out)
		}
	}
	if len(calls) != 2 || <-calls != "GET" || <-calls != "POST" {
		t.Fatal("wrong tool calls")
	}
}

func TestSyndraFeishuBranchHelperUsesOnlyActiveTurn(t *testing.T) {
	script := syndraSkillScript(t, "feishu-branch.sh")
	headers := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/issues/syndra-feishu-branches" {
			t.Error("unexpected endpoint")
		}
		headers <- r.Header.Get("Authorization")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	overlay := filepath.Join(dir, "task-env.json")
	turn := map[string]string{"MULTICA_TOKEN": "mat_first_fixture", "MULTICA_TASK_ID": "first", "MULTICA_SERVER_URL": srv.URL}
	pooled := agent.PreparePooledChildEnv(turn, overlay, dir)
	if _, ok := pooled["MULTICA_TOKEN"]; ok {
		t.Fatal("invalid fixture: pooled shell must not inherit the bearer")
	}
	run := func(want string, args ...string) {
		t.Helper()
		cmd := exec.Command("bash", append([]string{script}, args...)...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
		for k, v := range pooled {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		out, err := cmd.CombinedOutput()
		if strings.Contains(string(out), "mat_") || strings.Contains(string(out), "mul_") {
			t.Fatal("credential leaked to helper output")
		}
		if want == "" {
			if err == nil {
				t.Fatal("invalid task credential accepted")
			}
			select {
			case <-headers:
				t.Fatal("request made with unavailable task credential")
			default:
			}
			return
		}
		if err != nil {
			t.Fatalf("valid pooled turn rejected: %v: %s", err, out)
		}
		if string(out) != `{"ok":true}` {
			t.Fatal("unexpected response")
		}
		select {
		case auth := <-headers:
			if auth != "Bearer "+want {
				t.Fatal("wrong turn authenticated")
			}
		default:
			t.Fatal("missing request")
		}
	}
	if err := agent.WriteTaskEnvFile(overlay, turn); err != nil {
		t.Fatal(err)
	}
	run("mat_first_fixture", "options", "QTB-1974")
	turn["MULTICA_TOKEN"], turn["MULTICA_TASK_ID"] = "mat_second_fixture", "second"
	if err := agent.WriteTaskEnvFile(overlay, turn); err != nil {
		t.Fatal(err)
	}
	pooled["MULTICA_TOKEN"] = "mat_stale_fixture"
	run("mat_second_fixture", "choose", "QTB-1974", "example.org/repo", "feature/v3_一二期", "turn-snapshot")
	if err := agent.ClearTaskEnvFile(overlay); err != nil {
		t.Fatal(err)
	}
	run("", "options")
	for _, data := range []string{`not json`, `{"active":"true","env":{"MULTICA_TOKEN":"mat_wrong_fixture"}}`, `{"active":true,"env":{"MULTICA_TOKEN":"mul_personal_fixture"}}`, `{"active":true,"env":{"MULTICA_TOKEN":"mat_fixture\nX-Extra: invalid"}}`, `{"active":true,"env":{}}`} {
		if err := os.WriteFile(overlay, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		run("", "options")
	}
	pooled[agent.TaskEnvFileEnv] = filepath.Join(dir, "missing")
	run("", "options")
}

func syndraSkillScript(t *testing.T, name string) string {
	t.Helper()
	skill, ok := findSkill(t, "multica-fixing-syndra-bugs")
	if !ok {
		t.Fatal("Syndra skill missing")
	}
	for _, f := range skill.Files {
		if f.Path == "scripts/"+name {
			path := filepath.Join(t.TempDir(), name)
			if err := os.WriteFile(path, []byte(f.Content), 0700); err != nil {
				t.Fatal(err)
			}
			return path
		}
	}
	t.Fatalf("script %s missing", name)
	return ""
}

func syndraGit(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func syndraTestRepo(t *testing.T) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	repo, remote := filepath.Join(dir, "checkout"), filepath.Join(dir, "remote.git")
	syndraGit(t, "init", "--initial-branch=main", repo)
	syndraGit(t, "-C", repo, "config", "user.name", "Multica Test")
	syndraGit(t, "-C", repo, "config", "user.email", "multica-test@example.test")
	syndraGit(t, "-C", repo, "commit", "--allow-empty", "-m", "base")
	syndraGit(t, "init", "--bare", remote)
	syndraGit(t, "-C", repo, "remote", "add", "origin", remote)
	syndraGit(t, "-C", repo, "push", "origin", "HEAD:refs/heads/main")
	syndraGit(t, "-C", remote, "symbolic-ref", "HEAD", "refs/heads/main")
	// Real Git protocol against a local fixture; never resolve a host or use
	// the developer's SSH credentials. The fake transport accepts only this repo.
	ssh := filepath.Join(dir, "fixture-ssh")
	if err := os.WriteFile(ssh, []byte(`#!/usr/bin/env bash
set -eu
case "${!#}" in
  "git-upload-pack 'example/repo.git'") exec git-upload-pack "$SYNDRA_TEST_REMOTE" ;;
  "git-receive-pack 'example/repo.git'") exec git-receive-pack "$SYNDRA_TEST_REMOTE" ;;
  *) exit 1 ;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSH_COMMAND", ssh)
	t.Setenv("GIT_SSH_VARIANT", "ssh")
	t.Setenv("SYNDRA_TEST_REMOTE", remote)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	syndraGit(t, "-C", repo, "remote", "set-url", "origin", "git@fixture.invalid:example/repo.git")
	return repo, remote, syndraGit(t, "-C", repo, "rev-parse", "HEAD")
}

func TestSyndraSSHWorktree(t *testing.T) {
	_, _, base := syndraTestRepo(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "multica"), []byte("#!/bin/sh\nprintf '%s\\n' '[{\"url\":\"https://fixture.invalid/example/repo.git\"}]'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := syndraSkillScript(t, "ssh-worktree.sh")
	run := func(registry, slot string) error {
		cmd := exec.Command("bash", script, registry, slot)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		t.Log(string(out))
		return err
	}
	const registered = "https://fixture.invalid/example/repo.git"
	if err := run(registered, "QTB-1-repo"); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(dir, "QTB-1-repo", "worktree")
	if got := syndraGit(t, "-C", tree, "rev-parse", "HEAD"); got != base {
		t.Fatalf("unexpected checkout %s", got)
	}
	if got := syndraGit(t, "-C", tree, "remote", "get-url", "--push", "origin"); got != "git@fixture.invalid:example/repo.git" {
		t.Fatal(got)
	}
	if err := run(registered, "QTB-1-repo"); err == nil {
		t.Fatal("overwrote a previous checkout")
	}
	if err := run("https://unlisted.invalid/example/repo.git", "QTB-2"); err == nil {
		t.Fatal("accepted unregistered repository")
	}
	if err := run(registered, "QTB-2-repo"); err != nil {
		t.Fatal(err)
	}
	if got := syndraGit(t, "-C", tree, "worktree", "list", "--porcelain"); strings.Contains(got, "QTB-2-repo") {
		t.Fatal("bugs share Git metadata")
	}
	// A runtime rewrite back to HTTPS must fail closed even on the initial clone.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.https://fixture.invalid/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "git@fixture.invalid:")
	if err := run(registered, "QTB-3"); err == nil {
		t.Fatal("HTTPS fallback")
	}
}

func TestFindVersionBranchesUsesLiveRemoteAndCompleteVersions(t *testing.T) {
	script := syndraSkillScript(t, "find-version-branches.sh")
	repo, remote, base := syndraTestRepo(t)
	for _, branch := range []string{
		"v2.91.56", "release/v2.91.56_wn", "release/v2.91.56_merge",
		"hotfix/patch-v2.91.56", "release/v2.91.560", "release/v2.91.57",
		"release/v2.91.56.1", "release/v12.91.56", "release/v1.2.91.56",
	} {
		syndraGit(t, "-C", remote, "update-ref", "refs/heads/"+branch, base)
	}
	// Neither stale tracking refs nor tags may become candidates.
	syndraGit(t, "-C", repo, "update-ref", "refs/remotes/origin/deleted-v2.91.56", base)
	syndraGit(t, "-C", remote, "update-ref", "refs/tags/tag-v2.91.56", base)
	for _, tc := range []struct {
		name, version, want string
		fail                bool
	}{
		{"variants", "v2.91.56-企业看板", "version_token=2.91.56\nmatch_count=4\nbranch=hotfix/patch-v2.91.56\nbranch=release/v2.91.56_merge\nbranch=release/v2.91.56_wn\nbranch=v2.91.56\n", false},
		{"none", "v3.0.0", "version_token=3.0.0\nmatch_count=0\n", false},
		{"full version", "v2.91.56.1", "version_token=2.91.56.1\nmatch_count=1\nbranch=release/v2.91.56.1\n", false},
		{"missing", "版本待定", "", true},
		{"ambiguous", "v2.91.56 -> v2.91.57", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command("bash", script, tc.version, repo).CombinedOutput()
			if (err != nil) != tc.fail || (!tc.fail && string(out) != tc.want) {
				t.Fatalf("result=%s error=%v, want=%s fail=%v", out, err, tc.want, tc.fail)
			}
		})
	}
	syndraGit(t, "-C", repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
	out, err := exec.Command("bash", script, "v2.91.56", repo).CombinedOutput()
	if err == nil || strings.Contains(string(out), "match_count=") {
		t.Fatalf("remote failure presented as discovery: %s, %v", out, err)
	}
}

func TestVerifyVersionDeliveryRequiresMergedValidatedHeadInRemoteTarget(t *testing.T) {
	script := syndraSkillScript(t, "verify-version-delivery.sh")
	repo, remote, base := syndraTestRepo(t)
	const branch = "release/v2.91.56"
	const prURL = "https://github.com/example/repo/pull/1"
	// Model a squash: the original PR head is not an ancestor of the merge.
	syndraGit(t, "-C", repo, "commit", "--allow-empty", "-m", "PR fix")
	prHead := syndraGit(t, "-C", repo, "rev-parse", "HEAD")
	syndraGit(t, "-C", repo, "checkout", "--detach", base)
	syndraGit(t, "-C", repo, "commit", "--allow-empty", "-m", "squashed fix")
	merge := syndraGit(t, "-C", repo, "rev-parse", "HEAD")
	syndraGit(t, "-C", repo, "commit", "--allow-empty", "-m", "later release work")
	tip := syndraGit(t, "-C", repo, "rev-parse", "HEAD")
	syndraGit(t, "-C", repo, "push", "origin", "HEAD:refs/heads/"+branch)

	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\nif [ \"$1\" = repo ]; then printf '%s\\n' \"$PR_ORIGIN_URL\"; else cat \"$PR_SNAPSHOT\"; fi\n"), 0700); err != nil {
		t.Fatal(err)
	}
	snapshotPath := filepath.Join(t.TempDir(), "snapshot")
	for _, tc := range []struct {
		name, state, target, head, merged, remoteTip string
		pass                                         bool
	}{
		{"squashed and target advanced", "MERGED", branch, prHead, merge, tip, true},
		{"wrong repository", "MERGED", branch, prHead, merge, tip, false},
		{"queued", "OPEN", branch, prHead, "missing", tip, false},
		{"closed", "CLOSED", branch, prHead, "missing", tip, false},
		{"wrong target", "MERGED", "main", prHead, merge, tip, false},
		{"head changed", "MERGED", branch, base, merge, tip, false},
		{"missing merge", "MERGED", branch, prHead, "missing", tip, false},
		{"remote lost merge", "MERGED", branch, prHead, merge, base, false},
		{"target deleted", "MERGED", branch, prHead, merge, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.remoteTip == "" {
				syndraGit(t, "-C", remote, "update-ref", "-d", "refs/heads/"+branch)
			} else {
				syndraGit(t, "-C", remote, "update-ref", "refs/heads/"+branch, tc.remoteTip)
			}
			snapshot := strings.Join([]string{tc.state, tc.target, tc.head, tc.merged, "2026-09-08T00:00:00Z", prURL}, "\n") + "\n"
			if err := os.WriteFile(snapshotPath, []byte(snapshot), 0600); err != nil {
				t.Fatal(err)
			}
			originURL := "https://github.com/example/repo"
			if tc.name == "wrong repository" {
				originURL = "https://github.com/example/another-repo"
			}
			cmd := exec.Command("bash", script, repo, branch, prURL, prHead)
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "PR_SNAPSHOT="+snapshotPath, "PR_ORIGIN_URL="+originURL)
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.pass || strings.Contains(string(out), "delivery=merged\n") != tc.pass {
				t.Fatalf("pass=%v output=%s error=%v", tc.pass, out, err)
			}
		})
	}
}

func TestVerifyTestPromotionRequiresVersionTipInRemoteTest(t *testing.T) {
	script := syndraSkillScript(t, "verify-test-promotion.sh")
	repo, _, _ := syndraTestRepo(t)
	syndraGit(t, "-C", repo, "commit", "--allow-empty", "-m", "version merge")
	version := syndraGit(t, "-C", repo, "rev-parse", "HEAD")
	syndraGit(t, "-C", repo, "push", "origin", "HEAD:refs/heads/release/v2.91.56")
	syndraGit(t, "-C", repo, "push", "origin", "HEAD:refs/heads/test")
	good := exec.Command("bash", script, repo, "test", version)
	if out, err := good.CombinedOutput(); err != nil || !strings.Contains(string(out), "promotion=merged\n") {
		t.Fatalf("test promotion should pass: %s, %v", out, err)
	}
	notPromoted := syndraGit(t, "-C", repo, "commit", "--allow-empty", "-m", "unpromoted")
	bad := exec.Command("bash", script, repo, "test", notPromoted)
	if out, err := bad.CombinedOutput(); err == nil || strings.Contains(string(out), "promotion=merged\n") {
		t.Fatalf("unpromoted version tip should fail: %s, %v", out, err)
	}
}

func TestSyndraSkillResourcesAreReachable(t *testing.T) {
	skill, ok := findSkill(t, "multica-fixing-syndra-bugs")
	if !ok {
		t.Fatal("Syndra skill missing")
	}
	// The baseline schema/budget/source-leak tests live in builtin_skills_test.
	reachable := skill.Content
	for _, f := range skill.Files {
		if strings.HasPrefix(f.Path, "references/") {
			reachable += "\n" + f.Content
		}
	}
	for _, f := range skill.Files {
		if !strings.Contains(reachable, f.Path) {
			t.Errorf("entrypoint does not link supporting file %s", f.Path)
		}
	}
}

func TestSyndraGiteeHelperUsesOnlyActiveLocalDaemon(t *testing.T) {
	script := syndraSkillScript(t, "gitee-pr.py")
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required")
	}
	dir := t.TempDir()
	sha := strings.Repeat("a", 40)
	oldSHA := strings.Repeat("d", 40)
	fakeGit := `#!/bin/sh
case "$3" in
remote) echo git@gitee.com:example/work.git;;
ls-remote)
  if [ -n "$FIXTURE_REMOTE_HEAD" ]; then
    printf '%s\trefs/heads/%s\n' "$FIXTURE_REMOTE_HEAD" "$FIXTURE_HEAD"
  fi
  exit 0;;
status|check-ref-format|fetch) exit 0;;
symbolic-ref) echo "$FIXTURE_HEAD";;
rev-parse) echo aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa;;
merge-base) echo bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb;;
push) echo "$*" >> "$FIXTURE_PUSH";;
*) exit 1;; esac
`
	t.Setenv("FIXTURE_PUSH", filepath.Join(dir, "pushes"))
	t.Setenv("FIXTURE_HEAD", "bug/QTB-1980-fix")
	t.Setenv("FIXTURE_REMOTE_HEAD", "")
	t.Setenv("FIXTURE_ACTION", "opened")
	if err := os.WriteFile(filepath.Join(dir, "multica"), []byte(`#!/bin/sh
printf '{"branch":"v3_整合","decision_comment_id":"branch-id","code_review":{"code":"0123456789ab","action":"%s","target":"v3_整合","branch":"v3_整合","branch_decision":"branch-id","head":"bug/QTB-1980-fix","sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","base_sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}' "$FIXTURE_ACTION"
`), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(fakeGit), 0700); err != nil {
		t.Fatal(err)
	}
	body := filepath.Join(dir, "pr.md")
	if err := os.WriteFile(body, []byte("verified"), 0600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var p map[string]any
		if r.URL.Path != "/repo/syndra-gitee-pr" || r.Header.Get("Authorization") != "Bearer mat_this_turn" || json.NewDecoder(r.Body).Decode(&p) != nil || p["repo"] != "example/work" || p["sha"] != sha || p["body"] != "verified" {
			t.Error("wrong repair request")
		}
		if p["operation"] == "authorize" {
			json.NewEncoder(w).Encode(map[string]any{"authorized": true, "issue": "QTB-1980", "review_code": p["review_code"], "base": p["base"], "head": p["head"], "sha": p["sha"]})
			return
		}
		if p["operation"] != "ensure" {
			t.Error("unexpected provider operation")
		}
		json.NewEncoder(w).Encode(map[string]string{"url": "https://gitee.com/example/work/pulls/7", "state": "open", "head_sha": sha})
	}))
	defer srv.Close()
	t.Setenv("PATH", dir)
	t.Setenv("MULTICA_DAEMON_PORT", strings.TrimPrefix(srv.URL, "http://127.0.0.1:"))
	overlay := filepath.Join(dir, "turn.json")
	t.Setenv(agent.TaskEnvFileEnv, overlay)
	t.Setenv("MULTICA_TOKEN", "mat_stale")
	if err := agent.WriteTaskEnvFile(overlay, map[string]string{"MULTICA_TOKEN": "mat_this_turn"}); err != nil {
		t.Fatal(err)
	}
	run := func(target, head string) ([]byte, error) {
		return exec.Command(python, script, "ensure", "QTB-1980", dir, target, head, sha, "fix", body).CombinedOutput()
	}
	// Re-creating a PR after a previous PR was opened/closed works without hard client blocking.
	if b, err := run("v3_整合", "bug/QTB-1980-fix"); err != nil || strings.TrimSpace(string(b)) != "https://gitee.com/example/work/pulls/7" {
		t.Fatalf("second PR blocked: %v %s", err, b)
	}
	// Updating an existing remote fix branch with a new commit uses force-with-lease on the prior SHA,
	// and works on any custom branch name and target (e.g. release).
	t.Setenv("FIXTURE_HEAD", "fix/custom-icon")
	t.Setenv("FIXTURE_REMOTE_HEAD", oldSHA)
	if b, err := run("release", "fix/custom-icon"); err != nil || strings.TrimSpace(string(b)) != "https://gitee.com/example/work/pulls/7" {
		t.Fatalf("custom branch / updated remote head blocked: %v %s", err, b)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "pushes")); !strings.Contains(string(data), "--force-with-lease=refs/heads/fix/custom-icon:"+oldSHA) {
		t.Fatalf("expected lease-checked update push on existing remote branch, got: %s", string(data))
	}
	// Inactive turn still cannot use host authorization or push.
	if err := agent.ClearTaskEnvFile(overlay); err != nil {
		t.Fatal(err)
	}
	beforeCalls := calls.Load()
	if _, err := run("v3_整合", "fix/custom-icon"); err == nil || calls.Load() != beforeCalls {
		t.Fatal("inactive turn used host authorization")
	}
}

func TestSyndraDirectMergeLocalRemote(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required")
	}
	if out, err := exec.Command(python, "testdata/syndra_direct_merge.py", syndraSkillScript(t, "gitee-pr.py")).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
