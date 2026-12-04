-- name: GetBugCodeReview :one
SELECT * FROM local_syndra_code_review WHERE workspace_id=$1 AND issue_id=$2 AND repo=$3;

-- name: GetBugBranchOverride :one
SELECT c.content, c.id FROM comment c JOIN comment p ON p.id=c.parent_id AND p.workspace_id=c.workspace_id AND p.issue_id=c.issue_id
WHERE c.workspace_id=$1 AND c.issue_id=$2 AND c.author_type='member' AND c.author_id=$3
AND c.deleted_at IS NULL AND p.deleted_at IS NULL AND p.author_type='agent'
AND strpos(chr(10)||p.content||chr(10),chr(10)||sqlc.arg(marker)::text||chr(10))>0
AND p.content NOT LIKE '%[syndra-branch:%[syndra-branch:%' AND c.content LIKE '仅本单 %'
ORDER BY c.created_at DESC,c.id DESC LIMIT 1;

-- name: ListBugCodeReviews :many
SELECT * FROM local_syndra_code_review WHERE workspace_id=$1 AND issue_id=$2 AND member_id=$3 AND agent_id=$4 ORDER BY repo;

-- name: PutBugCodeReview :exec
INSERT INTO local_syndra_code_review(workspace_id,issue_id,repo,member_id,agent_id,review)
VALUES ($1,$2,$3,$4,$5,$6)
ON CONFLICT(workspace_id,issue_id,repo) DO UPDATE SET member_id=excluded.member_id,agent_id=excluded.agent_id,review=excluded.review,
installation_id=NULL,message_id=NULL;

-- name: SetBugCodeDecision :exec
UPDATE local_syndra_code_review SET review=$4 WHERE workspace_id=$1 AND issue_id=$2 AND repo=$3;

-- name: ClearBugCodeReviews :exec
DELETE FROM local_syndra_code_review WHERE workspace_id=$1 AND issue_id=$2;

-- name: FinishBugReviewPR :execrows
UPDATE local_syndra_code_review SET review=review || jsonb_build_object('action','opened'::text,'pr_url',sqlc.arg(pr_url)::text)
WHERE workspace_id=$1 AND issue_id=$2 AND repo=$3 AND member_id=$4 AND agent_id=$5
AND review->>'code'=sqlc.arg(code)::text AND review->>'action'='request_pr' AND review->>'target'=sqlc.arg(target)::text;

-- name: LinkBugCodeReviewMessage :exec
UPDATE local_syndra_code_review SET installation_id=$5,message_id=$6 WHERE workspace_id=$1 AND issue_id=$2 AND repo=$3 AND member_id=$4
AND review->>'code'=sqlc.arg(code)::text;

-- name: FinishBugReviewMerge :execrows
UPDATE local_syndra_code_review SET review=review || jsonb_build_object('action','merged'::text,'merge_sha',sqlc.arg(merge_sha)::text)
WHERE workspace_id=$1 AND issue_id=$2 AND repo=$3 AND member_id=$4 AND agent_id=$5
AND review->>'code'=sqlc.arg(code)::text AND review->>'action'='direct_merge' AND review->>'target'=sqlc.arg(target)::text;

-- name: QuotedBugCodeReview :one
SELECT (review->>'code')::text AS code FROM local_syndra_code_review WHERE workspace_id=$1 AND issue_id=$2 AND member_id=$3 AND agent_id=$4 AND installation_id=$5 AND message_id=$6;
