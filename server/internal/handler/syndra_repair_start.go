package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/notifications"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type repairStartNotice struct {
	root, task, ws, issue, agent, member pgtype.UUID
}

// The daemon ACK wakes the sender after commit. A periodic scan also picks
// up starts missed during restarts. Neither a Feishu call nor its failure
// is on the path that starts an issue run.
func (c SyndraExpertNotifications) RunRepairStarts(ctx context.Context, bus *events.Bus, cfg notifications.Config) {
	wake := make(chan struct{}, 1)
	bus.Subscribe(protocol.EventTaskRunning, func(e events.Event) {
		if e.ChatSessionID != "" {
			return
		}
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	tick := time.NewTicker(cfg.PollInterval)
	defer tick.Stop()
	for ctx.Err() == nil {
		for range cfg.BatchSize {
			more, err := c.deliverNextRepairStart(ctx, cfg)
			if err != nil && ctx.Err() == nil {
				slog.Warn("Syndra repair start notification", "error", err)
			}
			if !more || ctx.Err() != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-wake:
		}
	}
}

// Retry tasks inherit context. Keep the delivery lease/receipt on the
// original assignment, not on the attempt that happened to start first.
// The partial running-task index bounds the poll; no historical sweep or
// extra inbox item (and therefore no unified broadcast) is needed.
const claimRepairStart = `WITH candidate AS (
	SELECT root.id, t.id AS attempt_id, t.issue_id, t.agent_id, t.originator_user_id, i.workspace_id, i.number,w.issue_prefix
	FROM agent_task_queue t JOIN agent_task_queue root ON root.id=CASE
	 WHEN t.context->>'assignment_root_id' ~ '^[[:xdigit:]]{8}(-[[:xdigit:]]{4}){3}-[[:xdigit:]]{12}$' THEN (t.context->>'assignment_root_id')::uuid END
	JOIN issue i ON i.id=t.issue_id JOIN workspace w ON w.id=i.workspace_id
	WHERE t.status='running' AND t.started_at IS NOT NULL AND t.context->>'assignment_source'=$1
	AND w.slug=$2 AND t.chat_session_id IS NULL AND t.originator_user_id IS NOT NULL
	AND root.issue_id=t.issue_id AND root.agent_id=t.agent_id AND root.originator_user_id=t.originator_user_id
	AND root.context->>'assignment_source'=$1 AND root.context->>'assignment_root_id'=root.id::text
	AND NOT(root.context ? 'syndra_start_finished')
	AND COALESCE((root.context->>'syndra_start_attempts')::int,0)<$3
	AND COALESCE((root.context->>'syndra_start_next')::bigint,0)<=extract(epoch from now())
	ORDER BY t.started_at,t.id LIMIT 1 FOR UPDATE OF root SKIP LOCKED
) UPDATE agent_task_queue r SET context=r.context||jsonb_build_object(
	'syndra_start_attempts',COALESCE((r.context->>'syndra_start_attempts')::int,0)+1,
	'syndra_start_next',ceil(extract(epoch from now()))::bigint+$4::bigint)
FROM candidate c WHERE r.id=c.id RETURNING r.id,c.attempt_id,c.workspace_id,c.issue_id,c.agent_id,c.originator_user_id,c.issue_prefix,c.number`

func (c SyndraExpertNotifications) deliverNextRepairStart(ctx context.Context, cfg notifications.Config) (bool, error) {
	var n repairStartNotice
	var prefix string
	var number int32
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	leaseSeconds := max(int64(cfg.InitialBackoff/time.Second), 30)
	err := c.Handler.DB.QueryRow(ctx, claimRepairStart, externalissue.AutoRepairRunSource, externalissue.ExpertWorkspace, cfg.MaxAttempts, leaseSeconds).Scan(&n.root, &n.task, &n.ws, &n.issue, &n.agent, &n.member, &prefix, &number)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	issueKey := service.IssueIdentifier(prefix, number)
	key := uuid.NewSHA1(n.root.Bytes, []byte("syndra-expert-repair-start")).String()
	err = c.send(ctx, notifications.NotificationMessage{
		WorkspaceID: uuidToString(n.ws), RecipientUserID: uuidToString(n.member),
		IssueID: uuidToString(n.issue), IssueIdentifier: issueKey,
		URL: cfg.AppURL + "/" + externalissue.ExpertWorkspace + "/issues/" + issueKey,
	}, key, expertSendOptions{start: &n})
	if err != nil {
		return true, fmt.Errorf("issue %s, run %s: %w", issueKey, uuidToString(n.task), err)
	}
	_, err = c.Handler.DB.Exec(ctx, `UPDATE agent_task_queue SET context=context||'{"syndra_start_finished":true}'::jsonb WHERE id=$1`, n.root)
	return true, err
}

func (c SyndraExpertNotifications) currentRepairStart(ctx context.Context, bug db.Issue, n repairStartNotice) (bool, error) {
	if bug.AssigneeType.String != "agent" || bug.AssigneeID != n.agent || (bug.Status != "todo" && bug.Status != "in_progress") {
		return false, nil
	}
	task, err := c.Handler.Queries.GetAgentTask(ctx, n.task)
	if err != nil {
		return false, err
	}
	if task.Status != "running" || task.IssueID != bug.ID || task.OriginatorUserID != n.member || task.AgentID != n.agent {
		return false, nil
	}
	i := c.Handler.syndraBranchImporter(c.Handler.Queries)
	ok, err := i.IsAutoRepairRecipient(ctx, bug, n.member)
	if err != nil || !ok {
		return false, err
	}
	muted, err := notifications.ChannelGroupMuted(ctx, c.Handler.Queries, bug.WorkspaceID, n.member, inbox.GroupAgentActivity, c.PreferenceChannel())
	return !muted, err
}
