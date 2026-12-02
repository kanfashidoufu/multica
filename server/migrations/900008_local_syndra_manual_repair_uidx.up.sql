CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS local_syndra_manual_repair_uidx
    ON local_syndra_manual_repair (workspace_id, issue_id);
