CREATE TABLE IF NOT EXISTS local_syndra_code_review (
    workspace_id uuid NOT NULL, issue_id uuid NOT NULL, repo text NOT NULL,
    member_id uuid NOT NULL, agent_id uuid NOT NULL, review jsonb NOT NULL,
    installation_id uuid, message_id text
);
