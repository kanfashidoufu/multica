package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/notifications"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type issueClosureEvent struct {
	workspaceID   string
	issueID       string
	prevStatus    string
	status        string
	source        string
	statusChanged bool
	syndraClosed  bool
}

// StartIssueClosures subscribes synchronously to issue:updated on bus and runs
// the asynchronous delivery worker until ctx is cancelled. The returned channel
// closes once the worker exits.
func (c SyndraExpertNotifications) StartIssueClosures(ctx context.Context, bus *events.Bus, cfg notifications.Config) <-chan struct{} {
	done := make(chan struct{})
	if bus == nil {
		close(done)
		return done
	}
	queue := make(chan issueClosureEvent, 256)
	bus.Subscribe(protocol.EventIssueUpdated, func(e events.Event) {
		ev, ok := extractIssueClosureEvent(e)
		if !ok {
			return
		}
		select {
		case queue <- ev:
		default:
			slog.Warn("Syndra closure notification queue full; dropping event", "issue_id", ev.issueID, "workspace_id", ev.workspaceID)
		}
	})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-queue:
				if err := c.deliverIssueClosure(ctx, cfg, ev); err != nil && ctx.Err() == nil {
					slog.Warn("Syndra issue closure notification failed", "issue_id", ev.issueID, "error", err)
				}
			}
		}
	}()
	return done
}

func extractIssueClosureEvent(e events.Event) (issueClosureEvent, bool) {
	payload, ok := e.Payload.(map[string]any)
	if !ok {
		return issueClosureEvent{}, false
	}
	statusChanged, _ := payload["status_changed"].(bool)
	syndraClosed, _ := payload["syndra_closed"].(bool)
	if !statusChanged && !syndraClosed {
		return issueClosureEvent{}, false
	}
	ev := issueClosureEvent{
		workspaceID:   strings.TrimSpace(e.WorkspaceID),
		prevStatus:    stringMapVal(payload, "prev_status"),
		source:        stringMapVal(payload, "source"),
		statusChanged: statusChanged,
		syndraClosed:  syndraClosed,
	}
	switch issue := payload["issue"].(type) {
	case IssueResponse:
		ev.issueID = strings.TrimSpace(issue.ID)
		ev.status = strings.TrimSpace(issue.Status)
		if ev.workspaceID == "" {
			ev.workspaceID = strings.TrimSpace(issue.WorkspaceID)
		}
	case *IssueResponse:
		if issue != nil {
			ev.issueID = strings.TrimSpace(issue.ID)
			ev.status = strings.TrimSpace(issue.Status)
			if ev.workspaceID == "" {
				ev.workspaceID = strings.TrimSpace(issue.WorkspaceID)
			}
		}
	case map[string]any:
		ev.issueID = stringMapVal(issue, "id")
		ev.status = stringMapVal(issue, "status")
		if ev.workspaceID == "" {
			ev.workspaceID = stringMapVal(issue, "workspace_id")
		}
	}
	if ev.workspaceID == "" || ev.issueID == "" {
		return issueClosureEvent{}, false
	}
	return ev, true
}

func stringMapVal(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func (c SyndraExpertNotifications) deliverIssueClosure(ctx context.Context, cfg notifications.Config, ev issueClosureEvent) error {
	wsID, err := util.ParseUUID(ev.workspaceID)
	if err != nil {
		return nil
	}
	issueID, err := util.ParseUUID(ev.issueID)
	if err != nil {
		return nil
	}
	matches, err := c.MatchesIssue(ctx, wsID, issueID)
	if err != nil || !matches {
		return err
	}
	h := c.Handler
	ws, err := h.Queries.GetWorkspace(ctx, wsID)
	if err != nil {
		return err
	}
	bug, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: wsID, ID: issueID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	category, err := issuestatus.CategoryWithError(ctx, h.Queries, wsID, bug.Status)
	if err != nil {
		return err
	}
	if category != issuestatus.CategoryDone && category != issuestatus.CategoryClosed {
		return nil
	}
	if !ev.syndraClosed && ev.prevStatus != "" {
		prevCat, prevErr := issuestatus.CategoryWithError(ctx, h.Queries, wsID, ev.prevStatus)
		if prevErr == nil && (prevCat == issuestatus.CategoryDone || prevCat == issuestatus.CategoryClosed) {
			return nil
		}
	}
	selected, err := c.activeExpertInstallation(ctx, wsID)
	if errors.Is(err, errNoActiveExpertInstallation) {
		return nil
	}
	if err != nil {
		return err
	}
	rows, err := h.DB.Query(ctx, `SELECT DISTINCT member_id FROM local_syndra_feishu_issue_topic WHERE installation_id=$1 AND issue_id=$2 ORDER BY member_id`, selected.ID, bug.ID)
	if err != nil {
		return err
	}
	members, err := pgx.CollectRows(rows, pgx.RowTo[pgtype.UUID])
	if err != nil || len(members) == 0 {
		return err
	}
	issueKey := service.IssueIdentifier(ws.IssuePrefix, bug.Number)
	noticeText, stage := formatIssueClosureNotice(issueKey, bug, category, ev)
	issueURL := ""
	if cfg.AppURL != "" {
		issueURL = strings.TrimRight(cfg.AppURL, "/") + "/" + ws.Slug + "/issues/" + issueKey
	}
	var firstErr error
	for _, memberID := range members {
		muted, mErr := notifications.ChannelGroupMuted(ctx, h.Queries, wsID, memberID, inbox.GroupAgentActivity, c.PreferenceChannel())
		if mErr != nil {
			slog.Warn("check notification preference for Syndra closure failed", "member_id", uuidToString(memberID), "error", mErr)
			continue
		}
		if muted {
			continue
		}
		deliveryKey := uuid.NewSHA1(selected.ID.Bytes, []byte(fmt.Sprintf("syndra-expert-issue-closure:%s:%s:%d:%s", uuidToString(bug.ID), uuidToString(memberID), bug.Revision, stage))).String()
		msg := notifications.NotificationMessage{
			WorkspaceID:     uuidToString(wsID),
			RecipientUserID: uuidToString(memberID),
			IssueID:         uuidToString(bug.ID),
			IssueIdentifier: issueKey,
			IssueStatus:     bug.Status,
			Title:           bug.Title,
			URL:             issueURL,
		}
		if err := c.sendClosureWithRetry(ctx, msg, deliveryKey, noticeText); err != nil {
			slog.Warn("Syndra issue closure topic delivery failed", "issue", issueKey, "member_id", uuidToString(memberID), "error", err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (c SyndraExpertNotifications) sendClosureWithRetry(ctx context.Context, msg notifications.NotificationMessage, deliveryKey, text string) error {
	backoffs := []time.Duration{0, time.Second, 3 * time.Second}
	var lastErr error
	for _, wait := range backoffs {
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := c.send(sendCtx, msg, deliveryKey, expertSendOptions{overrideText: text})
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		if isPermanentClosureDeliveryError(err) {
			return err
		}
	}
	return lastErr
}

func isPermanentClosureDeliveryError(err error) bool {
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errNoActiveExpertInstallation) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "cannot access") ||
		strings.Contains(msg, "no longer in expert workspace") ||
		strings.Contains(msg, "missing recipient binding")
}

func formatIssueClosureNotice(issueKey string, bug db.Issue, category string, ev issueClosureEvent) (text, stage string) {
	syndraKind := externalissue.SyndraBugStatusKind(bug.Metadata)
	fromSyndra := ev.source == "external_bug_sync"
	if ev.syndraClosed && !ev.statusChanged {
		return fmt.Sprintf("✅ %s 在 Syndra 已关闭，本话题已完结，无需再处理。", issueKey), "syndra_closed"
	}
	if fromSyndra && syndraKind == "closed" {
		return fmt.Sprintf("✅ %s 在 Syndra 已关闭，Multica 任务已同步完成。本话题已完结，无需再处理。", issueKey), "syndra_closed"
	}
	if fromSyndra && syndraKind == "resolved" {
		return fmt.Sprintf("✅ %s 在 Syndra 已解决，Multica 任务已同步完成。", issueKey), "syndra_resolved"
	}
	if category == issuestatus.CategoryClosed {
		if fromSyndra || syndraKind == "cancelled" {
			return fmt.Sprintf("⏹️ %s 在 Syndra 已取消，Multica 任务已同步关闭。", issueKey), bug.Status
		}
		return fmt.Sprintf("⏹️ %s 已关闭（当前状态：已取消），本话题已结束。", issueKey), bug.Status
	}
	if externalissue.IsSyndraBug(bug) {
		return fmt.Sprintf("✅ %s 已处理完成（当前状态：已完成），结果将自动同步回写到 Syndra。", issueKey), bug.Status
	}
	return fmt.Sprintf("✅ %s 已处理完成（当前状态：已完成）。", issueKey), bug.Status
}
