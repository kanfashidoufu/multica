CREATE TABLE IF NOT EXISTS local_syndra_manual_repair (
    workspace_id uuid NOT NULL, issue_id uuid NOT NULL, member_id uuid NOT NULL, agent_id uuid NOT NULL,
    source_scope jsonb NOT NULL, reviews jsonb NOT NULL DEFAULT '{}', review_messages jsonb NOT NULL DEFAULT '{}'
);
