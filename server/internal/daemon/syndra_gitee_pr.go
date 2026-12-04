package daemon

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/pkg/giteepr"
)

// Remove the expert's broker credential before building any provider env,
// including pooled chats. Other agents retain ordinary custom-env behavior.
func takeRepairPRToken(task *Task) string {
	if task.Agent == nil || task.Agent.Name != giteepr.ExpertName || task.WorkspaceSlug != giteepr.ExpertWorkspace {
		return ""
	}
	raw, ok := task.Agent.CustomEnv["GITEE_TOKEN"]
	if !ok {
		return ""
	}
	agent := *task.Agent
	agent.CustomEnv = maps.Clone(agent.CustomEnv)
	delete(agent.CustomEnv, "GITEE_TOKEN")
	task.Agent = &agent
	if task.IssueID == "" || task.ChatSessionID != "" {
		return ""
	}
	return strings.TrimSpace(raw)
}

func (d *Daemon) giteeRepairPRHandler(provider http.Client) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", 405)
			return
		}
		task, auth := d.activeRepoCheckoutTask(r)
		if auth != repoCheckoutAuthOK {
			http.Error(w, "requires a task credential active on this runtime", http.StatusUnauthorized)
			return
		}
		if _, err := uuid.Parse(task.IssueID); err != nil {
			http.Error(w, "requires an active issue task, not a chat", 403)
			return
		}
		var p giteepr.GiteePRRequest
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768)).Decode(&p) != nil {
			http.Error(w, "invalid PR request", 400)
			return
		}
		var policy struct {
			Authorized bool
			Key        string `json:"issue_key"`
			Code       string `json:"review_code"`
		}
		if (p.Operation != "ensure" && p.Operation != "authorize" && p.Operation != "check-direct" && p.Operation != "verify-direct") || p.ReviewCode == "" {
			http.Error(w, "use a reviewed PR request, not a promotion or merge", 403)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		// Use the daemon's pinned Multica server and the active task's own ID and bearer;
		// never take a server URL, task ID, shell command or provider host from the caller.
		if err := d.client.postJSONWithToken(ctx, "/api/issues/"+task.IssueID+"/syndra-gitee-pr", token, p, &policy); err != nil || !policy.Authorized || policy.Code != p.ReviewCode || !p.Valid(policy.Key) {
			http.Error(w, "Multica did not authorize this active repair run, repository and confirmed base; check assignment, branch, and server version", 403)
			return
		}
		if p.Operation == "authorize" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"authorized": true, "issue": policy.Key, "review_code": policy.Code, "base": p.Base, "head": p.Head, "sha": p.SHA})
			return
		}
		out, err := giteepr.RunOnHost(ctx, provider, p, policy.Key, task.giteePRToken)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		if p.Operation == "verify-direct" {
			p.Operation = "record-direct"
			var saved struct {
				Authorized bool
				Code       string `json:"review_code"`
			}
			if err := d.client.postJSON(ctx, "/api/daemon/tasks/"+task.TaskID+"/syndra-direct-receipt", p, &saved); err != nil || !saved.Authorized || saved.Code != p.ReviewCode {
				http.Error(w, "remote merge verified but its receipt could not be saved; do not push again", 409)
				return
			}
		}
		if p.Operation == "ensure" {
			p.Operation = "record-pr"
			p.Number, err = strconv.Atoi(strings.TrimPrefix(out.URL, "https://gitee.com/"+p.Repo+"/pulls/"))
			var saved struct {
				Authorized bool
				Code       string `json:"review_code"`
			}
			if err != nil || d.client.postJSONWithToken(ctx, "/api/issues/"+task.IssueID+"/syndra-gitee-pr", token, p, &saved) != nil || !saved.Authorized || saved.Code != p.ReviewCode {
				http.Error(w, "Gitee PR exists at "+out.URL+" but its current review receipt could not be saved; check before retrying", 409)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}
}
