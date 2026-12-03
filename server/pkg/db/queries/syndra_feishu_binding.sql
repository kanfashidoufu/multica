-- name: LockSyndraBindingInstallation :one
SELECT c.id FROM channel_installation c JOIN workspace w ON w.id=c.workspace_id
WHERE w.slug=sqlc.arg(slug)::text AND c.id=sqlc.arg(installation_id) AND c.workspace_id=sqlc.arg(workspace_id)
AND c.agent_id=sqlc.arg(agent_id) AND c.channel_type='feishu' AND c.status='active'
AND c.config->>'app_id'=sqlc.arg(app_id)::text
AND coalesce(c.config->>'binding_generation','')=sqlc.arg(generation)::text
AND (coalesce(c.config->>'tenant_key','')='' OR c.config->>'tenant_key'=sqlc.arg(tenant)::text)
FOR NO KEY UPDATE OF c;

-- name: FindSyndraBindingMember :one
-- Count candidate accounts before joining membership: a collision must not
-- become a unique match just because the other account left this workspace.
WITH candidates AS (
    SELECT x.* FROM user_external_identity x
    WHERE x.provider='lark' AND x.tenant_key=sqlc.arg(tenant)::text AND (
        (sqlc.arg(employee)::text<>'' AND x.external_user_id=sqlc.arg(employee))
        OR (sqlc.arg(union_id)::text<>'' AND x.union_id=sqlc.arg(union_id)))
), matched AS (
    SELECT user_id FROM candidates GROUP BY user_id
    HAVING (SELECT count(DISTINCT c.user_id) FROM candidates c)=1
    AND bool_and(sqlc.arg(employee)::text='' OR coalesce(external_user_id,'')='' OR external_user_id=sqlc.arg(employee))
    AND bool_and(sqlc.arg(union_id)::text='' OR coalesce(union_id,'')='' OR union_id=sqlc.arg(union_id))
    AND bool_or(last_synced_at IS NOT NULL AND (
        (sqlc.arg(employee)::text<>'' AND external_user_id=sqlc.arg(employee))
        OR (sqlc.arg(employee)::text='' AND sqlc.arg(union_id)::text<>'' AND union_id=sqlc.arg(union_id) AND EXISTS (
            SELECT 1 FROM local_syndra_feishu_issue_topic t WHERE t.installation_id=sqlc.arg(installation_id)
            AND t.member_id=candidates.user_id AND t.recipient_type='union_id' AND t.recipient_id=candidates.union_id))))
)
SELECT u.id,u.email FROM matched x JOIN "user" u ON u.id=x.user_id JOIN member m ON m.user_id=u.id
WHERE m.workspace_id=sqlc.arg(workspace_id) AND m.role IN ('owner','admin','member')
AND NOT EXISTS (SELECT 1 FROM channel_user_binding b WHERE b.installation_id=sqlc.arg(installation_id)
    AND b.multica_user_id=u.id AND b.channel_user_id<>sqlc.arg(sender_open_id)::text)
FOR SHARE OF m;
