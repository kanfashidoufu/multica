package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/pkg/giteepr"
)

func (d *Daemon) giteeRepairPRHandler() http.HandlerFunc {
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
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		// Use the daemon's pinned Multica server and the active task's own ID and bearer;
		// never take a server URL, task ID, shell command or provider host from the caller.
		if err := d.client.postJSONWithToken(ctx, "/api/issues/"+task.IssueID+"/syndra-gitee-pr", token, p, &policy); err != nil || !policy.Authorized || !p.Valid(policy.Key) {
			http.Error(w, "Multica did not authorize this active repair run, repository and confirmed base; check assignment, branch, and server version", 403)
			return
		}
		out, err := giteepr.RunOnHost(ctx, p, policy.Key)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}
}
