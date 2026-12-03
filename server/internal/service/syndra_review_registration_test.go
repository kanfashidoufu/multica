package service

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Uses only temp repos. An explicitly supplied team skill exercises its real
// evidence preparation and validator without invoking a model or a live API.
func TestSyndraReviewEvidenceAndCheckpoint(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 missing")
	}
	script := syndraSkillScript(t, "register-review.py")
	dir := t.TempDir()
	repo, _, base := syndraTestRepo(t)
	syndraGit(t, "-C", repo, "switch", "-c", "bug/QTB-42-fix")
	if err := os.WriteFile(filepath.Join(repo, "fix.go"), []byte("package fix\nconst Limit=2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	syndraGit(t, "-C", repo, "add", "fix.go")
	syndraGit(t, "-C", repo, "commit", "-m", "fix limit")
	sha := syndraGit(t, "-C", repo, "rev-parse", "HEAD")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("MULTICA_SERVER_URL", "https://fixture.invalid")
	skill := os.Getenv("MULTICA_TEST_QTB_REVIEW_SKILL")
	art := t.TempDir()
	version := "2.7.0"
	if skill != "" {
		out, e := exec.Command(py, filepath.Join(skill, "scripts", "prepare_review.py"), "--repo", repo, "--scope", "range", "--base", base).Output()
		if e != nil {
			t.Fatal(e)
		}
		art = strings.TrimSpace(string(out))
		t.Cleanup(func() {
			if o, e := exec.Command(py, filepath.Join(skill, "scripts", "cleanup_review.py"), "--artifact-dir", art).CombinedOutput(); e != nil {
				t.Error(string(o), e)
			}
		})
		v, e := os.ReadFile(filepath.Join(skill, "VERSION"))
		if e != nil {
			t.Fatal(e)
		}
		version = strings.TrimSpace(string(v))
	} else {
		skill = t.TempDir()
		if e := os.Mkdir(filepath.Join(skill, "scripts"), 0700); e != nil {
			t.Fatal(e)
		}
		for path, body := range map[string]string{"VERSION": version, "scripts/validate_report.py": "import sys\nfrom pathlib import Path\nsys.exit(0 if '结论' in Path(sys.argv[2]).read_text() else 1)\n"} {
			if e := os.WriteFile(filepath.Join(skill, path), []byte(body), 0600); e != nil {
				t.Fatal(e)
			}
		}
		data, _ := json.Marshal(map[string]any{"repo": repo, "scope": "range", "base_commit": base, "head": sha, "target": map[string]string{"kind": "commit", "ref": sha}, "skill": map[string]string{"name": "qtb-local-code-review", "version": version}, "reviewable_files": []string{"fix.go"}})
		if e := os.WriteFile(filepath.Join(art, "manifest.json"), data, 0600); e != nil {
			t.Fatal(e)
		}
	}
	summary := filepath.Join(dir, "summary")
	report := filepath.Join(art, "report.md")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	received := filepath.Join(dir, "received")
	t.Setenv("CAPTURE_RECEIPT", received)
	for path, body := range map[string]string{summary: "fix.go 的上限已更正。", report: "invalid", filepath.Join(dir, "multica"): "#!/bin/sh\ncp \"$7\" \"$CAPTURE_RECEIPT\"\n"} {
		if e := os.WriteFile(path, []byte(body), 0700); e != nil {
			t.Fatal(e)
		}
	}
	run := func() ([]byte, error) {
		return exec.Command(py, script, "QTB-42", repo, base, skill, art, summary).CombinedOutput()
	}
	if _, e := run(); e == nil {
		t.Fatal("invalid report accepted")
	}
	if _, e := os.Stat(received); !os.IsNotExist(e) {
		t.Fatal("registered invalid report")
	}
	content := "## 🔍 本地代码改动审查报告\nqtb-local-code-review v" + version + "\n### 代码合理性与技术规范\n### 整体评价\n验证示例。\n### 变更概要\nfix.go 修改上限。\n### 问题清单\n无。\n### 验证结果\n检查常量。\n### 覆盖范围\n**已审查：** 1/1（100%），fix.go\n**团队规范：** 示例常量变更无接口。\n### ✅ 亮点\n单处修改。\n### 📊 结论\n✅ APPROVE\n**问题统计：** 🔴 Critical 0 / 🟠 High 0 / 🟡 Medium 0 / 🟢 Low 0\n"
	if e := os.WriteFile(report, []byte(content), 0600); e != nil {
		t.Fatal(e)
	}
	if o, e := run(); e != nil {
		t.Fatalf("register: %s %v", o, e)
	}
	var r struct{ SHA, Head, Report string }
	b, e := os.ReadFile(received)
	if e != nil || json.Unmarshal(b, &r) != nil || r.SHA != sha || r.Head != "bug/QTB-42-fix" || r.Report != content {
		t.Fatal("invalid captured evidence", e)
	}
	syndraGit(t, "-C", repo, "commit", "--allow-empty", "-m", "unreviewed")
	if _, e := run(); e == nil {
		t.Fatal("accepted stale manifest")
	}
	recovered := filepath.Join(dir, "recovered")
	syndraGit(t, "clone", "--no-local", "--single-branch", "--branch", "main", repo, recovered)
	syndraGit(t, "-C", recovered, "remote", "set-url", "origin", syndraGit(t, "-C", repo, "remote", "get-url", "origin"))
	t.Setenv("GIT_ALLOW_PROTOCOL", "ssh")
	if o, e := exec.Command(py, script, "restore", "QTB-42", recovered, r.Head, sha, base).CombinedOutput(); e != nil {
		t.Fatalf("%s %v", o, e)
	}
	if got := syndraGit(t, "-C", recovered, "rev-parse", "HEAD"); got != sha {
		t.Fatal("restored another commit", got)
	}
}
