CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS local_syndra_personal_branch_uidx
    ON local_syndra_personal_branch (workspace_id, source_env, repo, version_id, member_id);
