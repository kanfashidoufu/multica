CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS local_syndra_code_review_uidx
    ON local_syndra_code_review (workspace_id, issue_id, repo);
