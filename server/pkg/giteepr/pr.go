package giteepr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	ExpertWorkspace = "qtb-fe"
	ExpertName      = "bug修复专家"
)

type GiteePRRequest struct {
	Issue        string `json:"issue"`
	Operation    string `json:"operation"`
	Repo         string `json:"repo"`
	Base         string `json:"base"`
	Head         string `json:"head"`
	SHA          string `json:"sha"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	Number       int    `json:"number"`
	ReviewCode   string `json:"review_code,omitempty"`
	TargetBefore string `json:"target_before,omitempty"`
	Integrated   string `json:"integrated,omitempty"`
}

var giteeRepo = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*/[A-Za-z0-9_-][A-Za-z0-9._-]*$`)
var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func IsTaskBranch(head, key string) bool {
	return key != "" && regexp.MustCompile(`(?i)(^|[^a-z0-9])`+regexp.QuoteMeta(key)+`([^a-z0-9]|$)`).MatchString(head)
}

func (p GiteePRRequest) Valid(key string) bool {
	if !giteeRepo.MatchString(p.Repo) || key == "" || p.Issue != key || p.Base == "" || !fullSHA.MatchString(p.SHA) {
		return false
	}
	switch p.Operation {
	case "check-direct", "verify-direct", "record-direct":
		return p.ReviewCode != "" && p.Base != p.Head && IsTaskBranch(p.Head, key) && fullSHA.MatchString(p.TargetBefore) && fullSHA.MatchString(p.Integrated)
	case "record-pr":
		return p.Number > 0 && p.Base != p.Head && IsTaskBranch(p.Head, key)
	case "ensure", "authorize":
		// A repair run may propose only its own task branch, never open a PR
		// on somebody else's arbitrary ref with the service credential.
		return p.Head != "" && p.Base != p.Head && IsTaskBranch(p.Head, key) && strings.TrimSpace(p.Title) != "" && len(p.Title) <= 512 && len(p.Body) <= 24000
	case "proof":
		return p.Number > 0
	}
	return false
}

type giteeBranch struct {
	Ref  string
	SHA  string
	Repo struct {
		FullName string `json:"full_name"`
	}
}
type giteePull struct {
	Number     int
	URL        string `json:"html_url"`
	State      string
	MergedAt   string `json:"merged_at"`
	MergeSHA   string `json:"merge_commit_sha"`
	Head, Base giteeBranch
}
type GiteePRResult struct {
	URL      string `json:"url"`
	State    string `json:"state"`
	HeadSHA  string `json:"head_sha"`
	MergeSHA string `json:"merge_sha,omitempty"`
}

// GiteePR only reads PR/branch metadata or creates a PR. Its host, paths
// and verbs are fixed. No provider credential or response body is returned.
func GiteePR(ctx context.Context, client http.Client, token string, p GiteePRRequest, key string) (GiteePRResult, error) {
	var out GiteePRResult
	if !p.Valid(key) || token == "" {
		return out, errors.New("invalid Gitee request or missing service credential")
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	call := func(method, path string, body any, dst any) error {
		var data []byte
		if body != nil {
			var err error
			data, err = json.Marshal(body)
			if err != nil {
				return err
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, "https://gitee.com/api/v5/repos/"+p.Repo+path, bytes.NewReader(data))
		if err != nil {
			return errors.New("invalid Gitee request")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return errors.New("Gitee transport unavailable; look up the PR before retrying")
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("Gitee HTTP %d: check the configured Gitee account's repository access and PR state", resp.StatusCode)
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(dst); err != nil {
			return errors.New("could not verify Gitee response")
		}
		return nil
	}
	return operate(p, call)
}

// RunOnHost is called by the daemon only after the server authorized the live
// issue run. The claimed agent's PR identity takes precedence over host
// credentials; a rejected credential must not retry as a different user.
func RunOnHost(ctx context.Context, client http.Client, p GiteePRRequest, key, agentToken string) (GiteePRResult, error) {
	if !p.Valid(key) {
		return GiteePRResult{}, errors.New("invalid Gitee operation")
	}
	if agentToken != "" {
		return GiteePR(ctx, client, agentToken, p, key)
	}
	for _, name := range []string{"GITEE_ACCESS_TOKEN", "GITEE_TOKEN"} {
		if token := os.Getenv(name); token != "" {
			return GiteePR(ctx, client, token, p, key)
		}
	}
	bin, err := exec.LookPath("gitee")
	if err != nil || !filepath.IsAbs(bin) {
		return GiteePRResult{}, errors.New("no Gitee PR credential: configure GITEE_TOKEN on the repair agent and start a new run, or configure the runtime service user's Gitee API credential or CLI; SSH alone cannot create a PR")
	}
	return operate(p, func(method, path string, body any, dst any) error {
		args := []string{"api", "/repos/" + p.Repo + path, "--hostname", "gitee.com", "--no-tui"}
		if body != nil {
			data, err := json.Marshal(body)
			if err != nil {
				return err
			}
			args = append(args, "-X", method, "--body", string(data))
		}
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir = os.TempDir()
		data, err := cmd.Output()
		if err != nil {
			return errors.New("runtime Gitee CLI failed; verify the daemon service user's noninteractive login and repository access, then check for an existing PR")
		}
		if json.Unmarshal(data, dst) != nil {
			return errors.New("could not verify Gitee CLI response")
		}
		return nil
	})
}

func operate(p GiteePRRequest, call func(string, string, any, any) error) (GiteePRResult, error) {
	var out GiteePRResult
	if p.Operation == "check-direct" || p.Operation == "verify-direct" {
		var b struct {
			Name      string
			Protected *bool
			Commit    struct{ SHA string }
		}
		if err := call("GET", "/branches/"+url.PathEscape(p.Base), nil, &b); err != nil {
			return out, err
		}
		if b.Name != p.Base || p.Operation == "check-direct" && (b.Protected == nil || *b.Protected) {
			return out, errors.New("target branch is protected or its policy is unknown; direct merge refused")
		}
		expect := p.TargetBefore
		if p.Operation == "verify-direct" {
			expect = p.Integrated
		}
		if b.Commit.SHA != expect {
			return out, errors.New("target tip changed; verify the remote branch before retrying")
		}
		if p.Operation == "verify-direct" && p.Integrated != p.SHA {
			var c struct {
				SHA     string
				Parents []struct{ SHA string }
			}
			if err := call("GET", "/commits/"+p.Integrated, nil, &c); err != nil {
				return out, err
			}
			if c.SHA != p.Integrated || len(c.Parents) != 2 || c.Parents[0].SHA != p.TargetBefore || c.Parents[1].SHA != p.SHA {
				return out, errors.New("remote merge does not contain the reviewed commit and expected target as its parents")
			}
		}
		return GiteePRResult{State: p.Operation, HeadSHA: p.SHA, MergeSHA: p.Integrated}, nil
	}
	if p.Operation == "authorize" || p.Operation == "record-pr" || p.Operation == "record-direct" {
		return out, errors.New("authorization does not call Gitee")
	}
	var pr giteePull
	if p.Operation == "ensure" {
		v := url.Values{"state": {"open"}, "head": {p.Head}, "base": {p.Base}, "per_page": {"100"}}
		var rows []giteePull
		if err := call("GET", "/pulls?"+v.Encode(), nil, &rows); err != nil {
			return out, err
		}
		if len(rows) >= 100 {
			return out, errors.New("Gitee PR list ambiguous")
		}
		for _, row := range rows {
			if row.Base.Repo.FullName == p.Repo && row.Head.Repo.FullName == p.Repo && row.Base.Ref == p.Base && row.Head.Ref == p.Head {
				if pr.Number != 0 {
					return out, errors.New("multiple matching PRs")
				}
				pr = row
			}
		}
		if pr.Number == 0 {
			var head struct{ Commit struct{ SHA string } }
			if err := call("GET", "/branches/"+url.PathEscape(p.Head), nil, &head); err != nil {
				return out, err
			}
			if head.Commit.SHA != p.SHA {
				return out, errors.New("remote head changed; validate the new commit first")
			}
			if err := call("POST", "/pulls", map[string]string{"title": p.Title, "body": p.Body, "head": p.Head, "base": p.Base}, &pr); err != nil {
				return out, err
			}
		}
		if pr.State != "open" || pr.Head.Ref != p.Head {
			return out, errors.New("not the expected open Gitee PR")
		}
	} else {
		if err := call("GET", "/pulls/"+strconv.Itoa(p.Number), nil, &pr); err != nil {
			return out, err
		}
		if p.Operation == "proof" && (pr.Number != p.Number || pr.State != "merged" || pr.MergedAt == "") {
			return out, errors.New("Gitee has not confirmed the PR is merged")
		}
	}
	if pr.Number < 1 || pr.URL != fmt.Sprintf("https://gitee.com/%s/pulls/%d", p.Repo, pr.Number) || pr.Base.Repo.FullName != p.Repo || pr.Head.Repo.FullName != p.Repo || pr.Base.Ref != p.Base || pr.Head.SHA != p.SHA || (pr.MergeSHA != "" && !fullSHA.MatchString(pr.MergeSHA)) {
		return out, errors.New("Gitee PR does not match the confirmed repo, base or tested head")
	}
	return GiteePRResult{pr.URL, pr.State, pr.Head.SHA, pr.MergeSHA}, nil
}
