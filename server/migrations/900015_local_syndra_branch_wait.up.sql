CREATE TABLE IF NOT EXISTS local_syndra_branch_wait (
    wait_id uuid NOT NULL,
    workspace_id uuid NOT NULL,
    scope_id uuid NOT NULL,
    issue_id uuid NOT NULL,
    agent_id uuid NOT NULL,
    member_id uuid NOT NULL,
    repo text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
