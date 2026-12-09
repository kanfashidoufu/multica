CREATE TABLE IF NOT EXISTS local_syndra_branch_override (
    workspace_id uuid NOT NULL,
    issue_id uuid NOT NULL,
    scope_id uuid NOT NULL,
    member_id uuid NOT NULL,
    branch text NOT NULL,
    decision_id text NOT NULL,
    decision_comment_id uuid,
    updated_at timestamptz NOT NULL DEFAULT now()
);
