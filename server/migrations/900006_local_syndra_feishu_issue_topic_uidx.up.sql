CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS local_syndra_feishu_issue_topic_uidx
    ON local_syndra_feishu_issue_topic (installation_id, member_id, issue_id, recipient_type, recipient_id);
