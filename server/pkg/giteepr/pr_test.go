package giteepr

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type giteeTransport func(*http.Request) (*http.Response, error)

func (f giteeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGiteePRVerifiedProviderLifecycle(t *testing.T) {
	const repo = "example/work"
	sha := strings.Repeat("a", 40)
	p := GiteePRRequest{Issue: "QTB-1980", Operation: "ensure", Repo: repo, Base: "feature/v3_整合", Head: "fix/roster-icon", SHA: sha, Title: "QTB-1980: fix"}
	pull := giteePull{Number: 7, URL: "https://gitee.com/example/work/pulls/7", State: "open"}
	pull.Base.Repo.FullName, pull.Head.Repo.FullName = repo, repo
	pull.Base.Ref, pull.Head.Ref, pull.Head.SHA = p.Base, p.Head, sha
	exists := false
	creates := 0
	status := 200
	ref := sha
	client := http.Client{Transport: giteeTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "gitee.com" || r.Header.Get("Authorization") != "Bearer fixture" || strings.Contains(r.URL.String(), "fixture") {
			t.Fatal("credential not confined to provider")
		}
		var v any
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/v5/repos/"+repo+"/pulls":
			var form map[string]string
			if json.NewDecoder(r.Body).Decode(&form) != nil || form["head"] != p.Head || form["base"] != p.Base || form["title"] != p.Title {
				t.Fatal("wrong PR form")
			}
			creates++
			exists = true
			v = pull
		case r.URL.Path == "/api/v5/repos/"+repo+"/pulls":
			if r.URL.Query().Get("head") != p.Head || r.URL.Query().Get("base") != p.Base {
				t.Fatal("wrong lookup")
			}
			rows := []giteePull{}
			if exists {
				rows = append(rows, pull)
			}
			v = rows
		case r.URL.Path == "/api/v5/repos/"+repo+"/branches/"+p.Head:
			v = map[string]any{"commit": map[string]string{"sha": ref}}
		case r.URL.Path == "/api/v5/repos/"+repo+"/pulls/7":
			v = pull
		default:
			t.Fatalf("unexpected provider operation %s %s", r.Method, r.URL.Path)
		}
		b, _ := json.Marshal(v)
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(b))), Header: make(http.Header)}, nil
	})}
	for range 2 {
		out, err := GiteePR(context.Background(), client, "fixture", p, "QTB-1980")
		if err != nil || out.URL != pull.URL {
			t.Fatal(out, err)
		}
	}
	if creates != 1 {
		t.Fatal("duplicate PR")
	}
	exists = false
	ref = strings.Repeat("b", 40)
	if _, err := GiteePR(t.Context(), client, "fixture", p, "QTB-1980"); err == nil || creates != 1 {
		t.Fatal("accepted changed task branch")
	}
	status = 403
	if _, err := GiteePR(t.Context(), client, "fixture", p, "QTB-1980"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatal("missing permission not reported", err)
	}
	status = 200
	p.Operation = "proof"
	p.Number = 7
	if _, err := GiteePR(t.Context(), client, "fixture", p, "QTB-1980"); err == nil {
		t.Fatal("open is not merged")
	}
	pull.State, pull.MergedAt = "merged", "2026-10-01"
	if _, err := GiteePR(t.Context(), client, "fixture", p, "QTB-1980"); err != nil {
		t.Fatal(err)
	}
	pull.Base.Ref = "wrong"
	if _, err := GiteePR(t.Context(), client, "fixture", p, "QTB-1980"); err == nil {
		t.Fatal("wrong base")
	}
}

func TestGiteeRetiredPromotionOperations(t *testing.T) {
	p := GiteePRRequest{Issue: "QTB-42", Repo: "example/work", Base: "test", Head: "feature/v3", SHA: strings.Repeat("a", 40), Title: "test", Number: 7}
	for _, op := range []string{"ensure-test", "check-test", "merge"} {
		p.Operation = op
		if p.Valid(p.Issue) {
			t.Fatal("accepted retired promotion", op)
		}
	}
}

func TestReviewedDirectMergeProviderEvidence(t *testing.T) {
	p := GiteePRRequest{Issue: "QTB-2230", Repo: "example/work", Base: "test", Head: "fix/QTB-2230", ReviewCode: "0123456789ab", SHA: strings.Repeat("a", 40), TargetBefore: strings.Repeat("b", 40), Integrated: strings.Repeat("c", 40)}
	for _, tc := range []struct {
		name, op, protection, tip, second string
		ok                                bool
	}{
		{"allowed", "check-direct", "false", p.TargetBefore, "", true},
		{"protected", "check-direct", "true", p.TargetBefore, "", false},
		{"unknown policy allowed", "check-direct", "null", p.TargetBefore, "", true},
		{"concurrent move", "check-direct", "false", p.Integrated, "", false},
		{"observed merge", "verify-direct", "false", p.Integrated, p.SHA, true},
		{"protected after completed push", "verify-direct", "true", p.Integrated, p.SHA, true},
		{"wrong candidate", "verify-direct", "false", p.Integrated, p.TargetBefore, false},
		{"not published", "verify-direct", "false", p.TargetBefore, p.SHA, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p.Operation = tc.op
			c := http.Client{Transport: giteeTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != "GET" || r.URL.Host != "gitee.com" {
					t.Fatal("unexpected provider mutation")
				}
				var msg string
				switch r.URL.Path {
				case "/api/v5/repos/example/work/branches/test":
					msg = `{"name":"test","protected":` + tc.protection + `,"commit":{"sha":"` + tc.tip + `"}}`
				case "/api/v5/repos/example/work/commits/" + p.Integrated:
					msg = `{"sha":"` + p.Integrated + `","parents":[{"sha":"` + p.TargetBefore + `"},{"sha":"` + tc.second + `"}]}`
				default:
					t.Fatal(r.URL.Path)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(msg)), Header: make(http.Header)}, nil
			})}
			v, err := GiteePR(t.Context(), c, "fixture", p, p.Issue)
			if (err == nil) != tc.ok || tc.ok && (v.MergeSHA != p.Integrated || v.HeadSHA != p.SHA || v.State != p.Operation) {
				t.Fatal(v, err)
			}
		})
	}
}
