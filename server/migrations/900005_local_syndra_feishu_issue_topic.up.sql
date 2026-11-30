CREATE TABLE IF NOT EXISTS local_syndra_feishu_issue_topic (
    installation_id uuid NOT NULL, member_id uuid NOT NULL, issue_id uuid NOT NULL,
    recipient_type text NOT NULL, recipient_id text NOT NULL, root_message_id text NOT NULL
);
