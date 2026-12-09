CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS local_syndra_branch_wait_uidx
    ON local_syndra_branch_wait (workspace_id, scope_id, issue_id);
