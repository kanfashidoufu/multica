CREATE TABLE IF NOT EXISTS local_syndra_personal_branch (
    scope_id uuid NOT NULL,
    workspace_id uuid NOT NULL,
    source_env text NOT NULL,
    repo text NOT NULL,
    version_id bigint NOT NULL,
    member_id uuid NOT NULL,
    branch text NOT NULL DEFAULT '',
    candidates jsonb NOT NULL DEFAULT '[]'::jsonb,
    status text NOT NULL DEFAULT 'pending',
    decision_id text NOT NULL DEFAULT '',
    decision_source text NOT NULL DEFAULT '',
    decision_issue_id uuid,
    decision_comment_id uuid,
    updated_at timestamptz NOT NULL DEFAULT now()
);
