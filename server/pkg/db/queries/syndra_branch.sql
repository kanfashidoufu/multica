-- name: GetSyndraPersonalBranch :one
SELECT * FROM local_syndra_personal_branch
WHERE workspace_id=$1 AND source_env=$2 AND repo=$3 AND version_id=$4 AND member_id=$5;

-- name: LockSyndraPersonalBranch :one
SELECT * FROM local_syndra_personal_branch
WHERE workspace_id=$1 AND source_env=$2 AND repo=$3 AND version_id=$4 AND member_id=$5
FOR UPDATE;

-- name: GetSyndraPersonalBranchByScopeID :one
SELECT * FROM local_syndra_personal_branch
WHERE workspace_id=$1 AND scope_id=$2;

-- name: ListSyndraPersonalBranchesForMemberVersion :many
SELECT * FROM local_syndra_personal_branch
WHERE workspace_id=$1 AND source_env=$2 AND version_id=$3 AND member_id=$4
ORDER BY repo;

-- name: UpsertSyndraPersonalBranchPending :one
INSERT INTO local_syndra_personal_branch(
    scope_id, workspace_id, source_env, repo, version_id, member_id, candidates, status, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', now())
ON CONFLICT (workspace_id, source_env, repo, version_id, member_id)
DO UPDATE SET
    candidates = CASE
        WHEN local_syndra_personal_branch.status = 'pending' AND jsonb_array_length(excluded.candidates) > 0
        THEN excluded.candidates
        ELSE local_syndra_personal_branch.candidates
    END,
    updated_at = now()
RETURNING *;

-- name: ConfirmSyndraPersonalBranch :one
INSERT INTO local_syndra_personal_branch(
    scope_id, workspace_id, source_env, repo, version_id, member_id,
    branch, candidates, status, decision_id, decision_source, decision_issue_id, decision_comment_id, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'confirmed', $9, $10, $11, $12, now())
ON CONFLICT (workspace_id, source_env, repo, version_id, member_id)
DO UPDATE SET
    branch = excluded.branch,
    candidates = CASE
        WHEN jsonb_array_length(excluded.candidates) > 0 THEN excluded.candidates
        ELSE local_syndra_personal_branch.candidates
    END,
    status = 'confirmed',
    decision_id = excluded.decision_id,
    decision_source = excluded.decision_source,
    decision_issue_id = excluded.decision_issue_id,
    decision_comment_id = excluded.decision_comment_id,
    updated_at = now()
RETURNING *;

-- name: ReopenSyndraPersonalBranch :one
UPDATE local_syndra_personal_branch
SET status = 'pending',
    branch = '',
    candidates = CASE
        WHEN jsonb_array_length(sqlc.arg(candidates)::jsonb) > 0 THEN sqlc.arg(candidates)::jsonb
        ELSE candidates
    END,
    updated_at = now()
WHERE workspace_id=$1 AND source_env=$2 AND repo=$3 AND version_id=$4 AND member_id=$5
  AND status='confirmed' AND decision_id=$6
RETURNING *;

-- name: UpsertSyndraBranchWait :one
INSERT INTO local_syndra_branch_wait(
    wait_id, workspace_id, scope_id, issue_id, agent_id, member_id, repo
) VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (workspace_id, scope_id, issue_id)
DO UPDATE SET agent_id = excluded.agent_id, member_id = excluded.member_id
RETURNING *;

-- name: ListSyndraBranchWaitsForIssue :many
SELECT * FROM local_syndra_branch_wait
WHERE workspace_id=$1 AND issue_id=$2 AND member_id=$3
ORDER BY repo;

-- name: ListSyndraBranchWaitIssueIDsForMember :many
SELECT w.issue_id FROM local_syndra_branch_wait w
JOIN issue i ON i.id = w.issue_id AND i.workspace_id = w.workspace_id
WHERE w.workspace_id=$1 AND w.agent_id=$2 AND w.member_id=$3
  AND i.assignee_type='agent' AND i.assignee_id=$2
  AND i.status NOT IN ('done', 'cancelled')
GROUP BY w.issue_id
ORDER BY max(w.created_at) DESC, w.issue_id
LIMIT 51;

-- name: DeleteSyndraBranchWaitsByScope :many
DELETE FROM local_syndra_branch_wait
WHERE workspace_id=$1 AND scope_id=$2
RETURNING *;

-- name: DeleteSyndraBranchWaitForIssueScope :exec
DELETE FROM local_syndra_branch_wait
WHERE workspace_id=$1 AND scope_id=$2 AND issue_id=$3;

-- name: DeleteSyndraBranchWaitsForIssue :exec
DELETE FROM local_syndra_branch_wait
WHERE workspace_id=$1 AND issue_id=$2;

-- name: GetSyndraBranchOverride :one
SELECT * FROM local_syndra_branch_override
WHERE workspace_id=$1 AND issue_id=$2 AND scope_id=$3;

-- name: UpsertSyndraBranchOverride :one
INSERT INTO local_syndra_branch_override(
    workspace_id, issue_id, scope_id, member_id, branch, decision_id, decision_comment_id, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, now())
ON CONFLICT (workspace_id, issue_id, scope_id)
DO UPDATE SET
    member_id = excluded.member_id,
    branch = excluded.branch,
    decision_id = excluded.decision_id,
    decision_comment_id = excluded.decision_comment_id,
    updated_at = now()
RETURNING *;
