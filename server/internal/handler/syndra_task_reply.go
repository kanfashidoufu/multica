package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/notifications"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
	"github.com/multica-ai/multica/server/pkg/redact"
)

const (
	syndraReplyQueuedKey   = "syndra_reply_queued"
	syndraReplyFinishedKey = "syndra_reply_finished"
	syndraReplyAttemptsKey = "syndra_reply_attempts"
	syndraReplyNextKey     = "syndra_reply_next"
	maxTaskReplyErrorRunes = 400
)

// StartTaskReplies subscribes synchronously to terminal issue task events
// (task:completed and non-retry task:failed) on bus and runs an async worker
// that delivers the bug expert's reply directly into the requester's Feishu
// Bug topic. Unlike generic inbox comment notifications, this path does not
// depend on @mentions, subscriber bystander tiers, or turn-boundary cursors,
// so user requests (merge, PR, follow-up, triage) never end in silence.
//
// Only tasks explicitly stamped with syndra_reply_queued after deployment are
// retried by the background poll loop, preventing historical task backfills.
func (c SyndraExpertNotifications) StartTaskReplies(ctx context.Context, bus *events.Bus, cfg notifications.Config) <-chan struct{} {
	done := make(chan struct{})
	if bus == nil {
		close(done)
		return done
	}
	incoming := make(chan pgtype.UUID, 512)
	enqueue := func(e events.Event) {
		if e.ChatSessionID != "" {
			return
		}
		if e.Type == protocol.EventTaskFailed {
			if payload, ok := e.Payload.(map[string]any); ok {
				if retryPending, _ := payload["retry_pending"].(bool); retryPending {
					return
				}
			}
		}
		rawTaskID := strings.TrimSpace(e.TaskID)
		if rawTaskID == "" {
			if payload, ok := e.Payload.(map[string]any); ok {
				rawTaskID = stringMapVal(payload, "task_id")
			}
		}
		taskID, err := util.ParseUUID(rawTaskID)
		if err != nil || !taskID.Valid {
			return
		}
		select {
		case incoming <- taskID:
		default:
			slog.Warn("Syndra task reply queue full; dropping event", "task_id", rawTaskID)
		}
	}
	bus.Subscribe(protocol.EventTaskCompleted, enqueue)
	bus.Subscribe(protocol.EventTaskFailed, enqueue)

	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = 5 * time.Second
	}
	go func() {
		defer close(done)
		tick := time.NewTicker(pollInterval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case taskID := <-incoming:
				if err := c.deliverTaskReply(ctx, cfg, taskID); err != nil && ctx.Err() == nil {
					slog.Warn("Syndra task reply delivery failed", "task_id", uuidToString(taskID), "error", err)
				}
			case <-tick.C:
				c.drainQueuedTaskReplies(ctx, cfg)
			}
		}
	}()
	return done
}

func (c SyndraExpertNotifications) drainQueuedTaskReplies(ctx context.Context, cfg notifications.Config) {
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = 20
	}
	maxAttempts := cfg.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	for range batchSize {
		if ctx.Err() != nil {
			return
		}
		more, err := c.deliverNextQueuedTaskReply(ctx, cfg, maxAttempts)
		if err != nil && ctx.Err() == nil {
			slog.Warn("Syndra task reply retry failed", "error", err)
		}
		if !more {
			return
		}
	}
}

const claimQueuedTaskReplySQL = `WITH candidate AS (
	SELECT t.id
	FROM agent_task_queue t
	WHERE t.status IN ('completed', 'failed')
	  AND t.issue_id IS NOT NULL
	  AND t.chat_session_id IS NULL
	  AND COALESCE(t.context, '{}'::jsonb) ? 'syndra_reply_queued'
	  AND NOT (COALESCE(t.context, '{}'::jsonb) ? 'syndra_reply_finished')
	  AND COALESCE((t.context->>'syndra_reply_attempts')::int, 0) < $1
	  AND COALESCE((t.context->>'syndra_reply_next')::bigint, 0) <= extract(epoch from now())
	ORDER BY t.completed_at NULLS LAST, t.id
	LIMIT 1
	FOR UPDATE SKIP LOCKED
)
UPDATE agent_task_queue r
SET context = COALESCE(r.context, '{}'::jsonb) || jsonb_build_object(
	'syndra_reply_attempts', COALESCE((r.context->>'syndra_reply_attempts')::int, 0) + 1,
	'syndra_reply_next', ceil(extract(epoch from now()))::bigint + $2::bigint
)
FROM candidate c
WHERE r.id = c.id
RETURNING r.id`

func (c SyndraExpertNotifications) deliverNextQueuedTaskReply(ctx context.Context, cfg notifications.Config, maxAttempts int32) (bool, error) {
	leaseSeconds := taskReplyLeaseSeconds(cfg)
	var taskID pgtype.UUID
	claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err := c.Handler.DB.QueryRow(claimCtx, claimQueuedTaskReplySQL, maxAttempts, leaseSeconds).Scan(&taskID)
	cancel()
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, c.deliverClaimedTaskReply(ctx, cfg, taskID)
}

func taskReplyLeaseSeconds(cfg notifications.Config) int64 {
	if cfg.InitialBackoff >= time.Second {
		return int64(cfg.InitialBackoff / time.Second)
	}
	return 30
}

func (c SyndraExpertNotifications) deliverTaskReply(ctx context.Context, cfg notifications.Config, taskID pgtype.UUID) error {
	task, err := c.Handler.Queries.GetAgentTask(ctx, taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !task.IssueID.Valid || task.ChatSessionID.Valid || (task.Status != "completed" && task.Status != "failed") {
		return nil
	}
	if service.HasWakeupCheckin(task) {
		return nil
	}
	if taskContextHasKey(task.Context, syndraReplyFinishedKey) {
		return nil
	}
	issue, err := c.Handler.Queries.GetIssue(ctx, task.IssueID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	matches, err := c.MatchesIssue(ctx, issue.WorkspaceID, issue.ID)
	if err != nil || !matches {
		return err
	}
	selected, err := c.activeExpertInstallation(ctx, issue.WorkspaceID)
	if errors.Is(err, errNoActiveExpertInstallation) {
		return nil
	}
	if err != nil {
		return err
	}
	if selected.AgentID != task.AgentID {
		return nil
	}

	maxAttempts := cfg.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	leaseSeconds := taskReplyLeaseSeconds(cfg)
	var claimed pgtype.UUID
	err = c.Handler.DB.QueryRow(ctx, `UPDATE agent_task_queue
		SET context = COALESCE(context, '{}'::jsonb) || jsonb_build_object(
			'syndra_reply_queued', true,
			'syndra_reply_attempts', COALESCE((context->>'syndra_reply_attempts')::int, 0) + 1,
			'syndra_reply_next', ceil(extract(epoch from now()))::bigint + $2::bigint
		)
		WHERE id = $1
		  AND status IN ('completed', 'failed')
		  AND NOT (COALESCE(context, '{}'::jsonb) ? 'syndra_reply_finished')
		  AND COALESCE((context->>'syndra_reply_attempts')::int, 0) < $3
		  AND COALESCE((context->>'syndra_reply_next')::bigint, 0) <= extract(epoch from now())
		RETURNING id`, taskID, leaseSeconds, maxAttempts).Scan(&claimed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return c.deliverClaimedTaskReply(ctx, cfg, claimed)
}

func (c SyndraExpertNotifications) deliverClaimedTaskReply(ctx context.Context, cfg notifications.Config, taskID pgtype.UUID) error {
	task, err := c.Handler.Queries.GetAgentTask(ctx, taskID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !task.IssueID.Valid || task.ChatSessionID.Valid || (task.Status != "completed" && task.Status != "failed") || service.HasWakeupCheckin(task) {
		return c.markTaskReplyFinished(ctx, taskID)
	}
	recipient := task.OriginatorUserID
	if !recipient.Valid {
		recipient = task.AccountableUserID
	}
	if !recipient.Valid {
		return c.markTaskReplyFinished(ctx, taskID)
	}
	issue, err := c.Handler.Queries.GetIssue(ctx, task.IssueID)
	if errors.Is(err, pgx.ErrNoRows) {
		return c.markTaskReplyFinished(ctx, taskID)
	}
	if err != nil {
		return err
	}
	ws, err := c.Handler.Queries.GetWorkspace(ctx, issue.WorkspaceID)
	if err != nil {
		return err
	}
	if ws.Slug != externalissue.ExpertWorkspace {
		return c.markTaskReplyFinished(ctx, taskID)
	}
	// Automatic triage runs respect explicit agent_activity mute on lark;
	// user-triggered runs (repair, followup, review decision, branch choice,
	// comments) ALWAYS reply so a user's input never ends in silence.
	if taskAssignmentSource(task.Context) == externalissue.AutoRepairRunSource {
		muted, mErr := notifications.ChannelGroupMuted(ctx, c.Handler.Queries, ws.ID, recipient, inbox.GroupAgentActivity, c.PreferenceChannel())
		if mErr != nil {
			return mErr
		}
		if muted {
			return c.markTaskReplyFinished(ctx, taskID)
		}
	}

	issueKey := service.IssueIdentifier(ws.IssuePrefix, bugNumber(issue))
	issueURL := ""
	if cfg.AppURL != "" {
		issueURL = strings.TrimRight(cfg.AppURL, "/") + "/" + ws.Slug + "/issues/" + issueKey
	}
	body, reviewLinks, err := c.buildTaskReplyBody(ctx, ws, issue, task, recipient, issueKey, issueURL)
	if err != nil {
		return err
	}
	deliveryKey := uuid.NewSHA1(task.ID.Bytes, []byte("syndra-expert-task-reply")).String()
	sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = c.send(sendCtx, notifications.NotificationMessage{
		WorkspaceID:     uuidToString(ws.ID),
		RecipientUserID: uuidToString(recipient),
		IssueID:         uuidToString(issue.ID),
		IssueIdentifier: issueKey,
		IssueStatus:     issue.Status,
		Title:           issue.Title,
		Body:            body,
		URL:             issueURL,
	}, deliveryKey, expertSendOptions{
		taskReply:   true,
		reviewLinks: reviewLinks,
	})
	cancel()
	if err != nil {
		if isPermanentClosureDeliveryError(err) {
			_ = c.markTaskReplyFinished(ctx, taskID)
		}
		return fmt.Errorf("issue %s, task %s: %w", issueKey, uuidToString(task.ID), err)
	}
	return c.markTaskReplyFinished(ctx, taskID)
}

func (c SyndraExpertNotifications) markTaskReplyFinished(ctx context.Context, taskID pgtype.UUID) error {
	_, err := c.Handler.DB.Exec(ctx, `UPDATE agent_task_queue
		SET context = COALESCE(context, '{}'::jsonb) || '{"syndra_reply_finished":true}'::jsonb
		WHERE id = $1`, taskID)
	return err
}

func bugNumber(issue db.Issue) int32 {
	return issue.Number
}

func (c SyndraExpertNotifications) buildTaskReplyBody(ctx context.Context, ws db.Workspace, issue db.Issue, task db.AgentTaskQueue, recipient pgtype.UUID, issueKey, issueURL string) (string, []expertReviewLink, error) {
	agentComment, err := c.latestAgentCommentForTask(ctx, ws.ID, issue.ID, task)
	if err != nil {
		return "", nil, err
	}
	if task.Status == "failed" {
		if agentComment != "" {
			return agentComment + "\n\n（本次任务执行异常终止，如需重试请直接回复我。）", nil, nil
		}
		errMsg := strings.TrimSpace(redact.Text(task.Error.String))
		if errMsg != "" {
			if utf8.RuneCountInString(errMsg) > maxTaskReplyErrorRunes {
				runes := []rune(errMsg)
				errMsg = string(runes[:maxTaskReplyErrorRunes]) + "..."
			}
			return fmt.Sprintf("抱歉，处理 %s 时执行失败：%s\n如需重试请直接回复我。", issueKey, errMsg), nil, nil
		}
		msg := fmt.Sprintf("抱歉，处理 %s 时执行失败，未能完成操作。如需重试请直接回复我。", issueKey)
		if issueURL != "" {
			msg += "\n" + issueURL
		}
		return msg, nil, nil
	}

	reviewBlocks, reviewLinks, err := c.unlinkedReviewsForTask(ctx, ws.ID, issue.ID, recipient, task.AgentID, task.ID)
	if err != nil {
		return "", nil, err
	}
	if len(reviewBlocks) > 0 {
		if agentComment != "" {
			missing := make([]string, 0, len(reviewBlocks))
			for i, link := range reviewLinks {
				if !strings.Contains(agentComment, link.Code) {
					missing = append(missing, reviewBlocks[i])
				}
			}
			if len(missing) == 0 {
				return agentComment, reviewLinks, nil
			}
			return agentComment + "\n\n" + strings.Join(missing, "\n\n"), reviewLinks, nil
		}
		return strings.Join(reviewBlocks, "\n\n"), reviewLinks, nil
	}

	if agentComment != "" {
		return agentComment, nil, nil
	}

	if output := taskResultOutput(task.Result); output != "" {
		return output, nil, nil
	}

	if branchPrompt, err := c.branchWaitPromptForTask(ctx, ws.ID, issue.ID, recipient, task.AgentID, issueKey); err == nil && branchPrompt != "" {
		return branchPrompt, nil, nil
	}

	fallback := fmt.Sprintf("已完成 %s 的处理，请查看任务详情确认结果。", issueKey)
	if issueURL != "" {
		fallback += "\n" + issueURL
	}
	return fallback, nil, nil
}

func (c SyndraExpertNotifications) latestAgentCommentForTask(ctx context.Context, wsID, issueID pgtype.UUID, task db.AgentTaskQueue) (string, error) {
	var content string
	err := c.Handler.DB.QueryRow(ctx, `SELECT content FROM comment
		WHERE workspace_id = $1 AND issue_id = $2 AND source_task_id = $3
		  AND author_type = 'agent' AND type <> 'system' AND deleted_at IS NULL
		ORDER BY created_at DESC, id DESC LIMIT 1`, wsID, issueID, task.ID).Scan(&content)
	if err == nil && strings.TrimSpace(content) != "" {
		return strings.TrimSpace(content), nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if !task.StartedAt.Valid {
		return "", nil
	}
	var until pgtype.Timestamptz
	if task.CompletedAt.Valid {
		until = pgtype.Timestamptz{Time: task.CompletedAt.Time.Add(30 * time.Second), Valid: true}
	}
	err = c.Handler.DB.QueryRow(ctx, `SELECT content FROM comment
		WHERE workspace_id = $1 AND issue_id = $2 AND author_type = 'agent' AND author_id = $3
		  AND type <> 'system' AND deleted_at IS NULL
		  AND (source_task_id IS NULL OR source_task_id = $4)
		  AND created_at >= $5
		  AND ($6::timestamptz IS NULL OR created_at <= $6::timestamptz)
		ORDER BY created_at DESC, id DESC LIMIT 1`, wsID, issueID, task.AgentID, task.ID, task.StartedAt, until).Scan(&content)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(content), nil
}

func (c SyndraExpertNotifications) unlinkedReviewsForTask(ctx context.Context, wsID, issueID, memberID, agentID, taskID pgtype.UUID) ([]string, []expertReviewLink, error) {
	rows, err := c.Handler.Queries.ListBugCodeReviews(ctx, db.ListBugCodeReviewsParams{
		WorkspaceID: wsID, IssueID: issueID, MemberID: memberID, AgentID: agentID,
	})
	if err != nil {
		return nil, nil, err
	}
	var blocks []string
	var links []expertReviewLink
	for _, row := range rows {
		if row.MessageID.Valid && row.MessageID.String != "" {
			continue
		}
		var v externalissue.BugReview
		if json.Unmarshal(row.Review, &v) != nil || v.Code == "" {
			continue
		}
		// Only attach reviews registered during this specific task run.
		var authoredInTask bool
		err := c.Handler.DB.QueryRow(ctx, `SELECT EXISTS(
			SELECT 1 FROM comment
			WHERE workspace_id = $1 AND issue_id = $2 AND source_task_id = $3
			  AND author_type = 'system' AND deleted_at IS NULL
			  AND strpos(content, $4) > 0
		)`, wsID, issueID, taskID, "代码评审记录 "+v.Code).Scan(&authoredInTask)
		if err != nil {
			return nil, nil, err
		}
		if !authoredInTask {
			continue
		}
		next := "没有待改项。你想先留着、让我提个 PR，还是直接合到版本分支或 test？告诉我目标就行。"
		if v.Findings || v.Verdict == "REQUEST CHANGES" {
			next = "这些意见你希望怎么处理？可以告诉我改哪几项、哪些先留着。如果决定带着风险交付，请说明是否接受，以及要提 PR 还是直接合入哪条分支。"
		}
		shaShort := v.SHA
		if len(shaShort) > 12 {
			shaShort = shaShort[:12]
		}
		block := fmt.Sprintf("**代码评审：%s**\n%s · 提交 %s\n\n%s\n\n%s\n评审编号：%s", v.Verdict, row.Repo, shaShort, v.Summary, next, v.Code)
		blocks = append(blocks, block)
		links = append(links, expertReviewLink{Repo: row.Repo, Code: v.Code})
	}
	return blocks, links, nil
}

func (c SyndraExpertNotifications) branchWaitPromptForTask(ctx context.Context, wsID, issueID, memberID, agentID pgtype.UUID, issueKey string) (string, error) {
	waits, err := c.Handler.Queries.ListSyndraBranchWaitsForIssue(ctx, db.ListSyndraBranchWaitsForIssueParams{
		WorkspaceID: wsID, IssueID: issueID, MemberID: memberID,
	})
	if err != nil || len(waits) == 0 {
		return "", err
	}
	var parts []string
	for _, w := range waits {
		if w.AgentID != agentID {
			continue
		}
		personal, err := c.Handler.Queries.GetSyndraPersonalBranchByScopeID(ctx, db.GetSyndraPersonalBranchByScopeIDParams{
			WorkspaceID: wsID, ScopeID: w.ScopeID,
		})
		if err != nil || personal.Status == "confirmed" {
			continue
		}
		msg := fmt.Sprintf("%s 需要确认 %s 的修复分支，直接回复分支名（或告诉我用哪条）即可。", issueKey, personal.Repo)
		if candidates := externalissue.DecodeBranchCandidates(personal.Candidates); len(candidates) > 0 {
			msg += "\n候选：\n" + strings.Join(candidates, "\n")
		}
		parts = append(parts, msg)
	}
	return strings.Join(parts, "\n\n"), nil
}

func taskResultOutput(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var payload protocol.TaskCompletedPayload
	if json.Unmarshal(raw, &payload) != nil || strings.TrimSpace(payload.Output) == "" {
		return ""
	}
	return strings.TrimSpace(redact.Text(util.DecodeEscapedAgentOutput(payload.Output)))
}

func taskContextHasKey(raw []byte, key string) bool {
	if len(raw) == 0 {
		return false
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	_, ok := m[key]
	return ok
}

func taskAssignmentSource(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	v, _ := m["assignment_source"].(string)
	return strings.TrimSpace(v)
}
