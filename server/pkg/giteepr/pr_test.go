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
	p := GiteePRRequest{Issue: "QTB-1980", Operation: "ensure", Repo: repo, Base: "feature/v3_整合", Head: "bug/QTB-1980-fix", SHA: sha, Title: "QTB-1980: fix"}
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
