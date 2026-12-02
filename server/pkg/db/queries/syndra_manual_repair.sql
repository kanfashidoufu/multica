-- name: GetManualBugRepair :one
SELECT * FROM local_syndra_manual_repair WHERE workspace_id=$1 AND issue_id=$2;

-- name: StartManualBugRepair :exec
INSERT INTO local_syndra_manual_repair(workspace_id,issue_id,member_id,agent_id,source_scope)
VALUES ($1,$2,$3,$4,$5);

-- name: ForgetManualBugRepair :exec
DELETE FROM local_syndra_manual_repair WHERE workspace_id=$1 AND issue_id=$2;

-- name: SaveManualBugReviews :exec
UPDATE local_syndra_manual_repair SET reviews=$3 WHERE workspace_id=$1 AND issue_id=$2;

-- name: CancelManualBugRuns :many
UPDATE agent_task_queue SET status='cancelled', completed_at=now(), prepare_lease_expires_at=NULL,
    cancelled_by_type='system', cancelled_by_id=NULL, cancelled_by_name=NULL
WHERE issue_id=$1 AND agent_id=$2 AND originator_user_id=$3
    AND status IN ('queued','dispatched','running','waiting_local_directory','deferred')
RETURNING *;

-- name: RecordManualReviewMessage :exec
UPDATE local_syndra_manual_repair
SET review_messages = jsonb_set(review_messages, ARRAY[sqlc.arg(repo)::text],
    jsonb_build_object('installation',sqlc.arg(installation)::text,'message',sqlc.arg(message)::text,'code',sqlc.arg(code)::text))
WHERE workspace_id=$1 AND issue_id=$2 AND member_id=$3 AND agent_id=$4
  AND reviews->sqlc.arg(repo)::text->>'code'=sqlc.arg(code)::text;

-- name: FindQuotedManualReview :one
SELECT (m.value->>'code')::text AS code FROM local_syndra_manual_repair r, jsonb_each(r.review_messages) m
WHERE r.workspace_id=$1 AND r.issue_id=$2 AND r.member_id=$3 AND r.agent_id=$4
  AND m.value->>'installation'=sqlc.arg(installation)::text AND m.value->>'message'=sqlc.arg(message)::text
  AND r.reviews->m.key->>'code'=m.value->>'code';

-- name: LockQueuedManualRepair :one
SELECT id FROM agent_task_queue WHERE issue_id=$1 AND agent_id=$2 AND originator_user_id=$3
    AND comment_thread_id IS NULL AND status IN ('queued','dispatched')
FOR NO KEY UPDATE;
