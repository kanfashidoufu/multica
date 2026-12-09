CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS local_syndra_branch_override_uidx
    ON local_syndra_branch_override (workspace_id, issue_id, scope_id);
