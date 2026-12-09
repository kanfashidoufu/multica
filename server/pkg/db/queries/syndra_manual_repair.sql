-- name: GetManualBugRepair :one
SELECT * FROM local_syndra_manual_repair WHERE workspace_id=$1 AND issue_id=$2;

-- name: StartManualBugRepair :exec
INSERT INTO local_syndra_manual_repair(workspace_id,issue_id,member_id,agent_id,source_scope)
VALUES ($1,$2,$3,$4,$5)
ON CONFLICT (workspace_id, issue_id) DO UPDATE
SET member_id = excluded.member_id,
    agent_id = excluded.agent_id,
    source_scope = excluded.source_scope,
    reviews = '{}',
    review_messages = '{}';

-- name: ForgetManualBugRepair :exec
DELETE FROM local_syndra_manual_repair WHERE workspace_id=$1 AND issue_id=$2;


-- name: CancelManualBugRuns :many
UPDATE agent_task_queue SET status='cancelled', completed_at=now(), prepare_lease_expires_at=NULL,
    cancelled_by_type='system', cancelled_by_id=NULL, cancelled_by_name=NULL
WHERE issue_id=$1 AND agent_id=$2 AND originator_user_id=$3
    AND status IN ('queued','dispatched','running','waiting_local_directory','deferred')
RETURNING *;


-- name: LockQueuedManualRepair :one
SELECT id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND originator_user_id=$3
    AND comment_thread_id IS NULL AND status IN ('queued','dispatched')
FOR NO KEY UPDATE;

-- name: ListFeishuRepairCandidates :many
SELECT i.number, i.title FROM issue i
WHERE i.workspace_id = sqlc.arg(workspace_id)
  AND i.status NOT IN ('done','cancelled') AND i.origin_type='external_issue'
  AND i.metadata->>'external_source'='syndra'
  AND NOT (COALESCE(i.project_id,'00000000-0000-0000-0000-000000000000'::uuid)
      = ANY(sqlc.arg(hidden_project_ids)::uuid[]))
  AND ((i.assignee_type='member' AND i.assignee_id=sqlc.arg(member_id)::uuid)
    OR (i.assignee_type='agent' AND i.assignee_id=sqlc.arg(agent_id)::uuid
      AND (i.metadata->>'bug_verified_member_id'=sqlc.arg(member_id)::uuid::text
        OR EXISTS (SELECT 1 FROM local_syndra_manual_repair r WHERE r.workspace_id=i.workspace_id
          AND r.issue_id=i.id AND r.member_id=sqlc.arg(member_id) AND r.agent_id=sqlc.arg(agent_id)))))
ORDER BY i.updated_at DESC,i.id LIMIT 51;
