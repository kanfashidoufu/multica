package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	enterpriseLark "github.com/multica-ai/multica/server/internal/enterprise/lark"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/integrations/channel"
	"github.com/multica-ai/multica/server/internal/integrations/lark"
	"github.com/multica-ai/multica/server/internal/issuestatus"
	"github.com/multica-ai/multica/server/internal/notifications"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type SyndraExpertNotifications struct{ Handler *Handler }

func (c SyndraExpertNotifications) Name() string              { return "syndra_expert_feishu" }
func (c SyndraExpertNotifications) PreferenceChannel() string { return "lark" }

// AllowsInboxEvent restricts the Bug Feishu topic inbox channel to the initial
// issue assignment card and genuine reopen notices. Legacy Multica inbox
// broadcasts (unassigned, assignee_changed, ordinary status_changed,
// priority/date updates, reactions, generic new_comment/mentioned,
// agent_blocked, task_failed) stay in the Multica inbox and never flood the
// Feishu Bug topic; direct agent replies are delivered by StartTaskReplies.
func (c SyndraExpertNotifications) AllowsInboxEvent(notifType string, details json.RawMessage) bool {
	if notifType == "issue_assigned" {
		return true
	}
	if notifType == "status_changed" && c.CoalescedInboxID(notifType, details).Valid {
		return true
	}
	return false
}

// Both rows keep their own preferences. If assignment is muted, the enabled
// status row can still claim the key; no time window or message-text matching.
func (SyndraExpertNotifications) CoalescedInboxID(kind string, details json.RawMessage) pgtype.UUID {
	if kind == "status_changed" || kind == "issue_assigned" {
		var fields map[string]string
		if json.Unmarshal(details, &fields) == nil && fields[externalissue.SyndraReopenAssignmentDetail] != "" {
			id, err := util.ParseUUID(fields[externalissue.SyndraReopenAssignmentDetail])
			if err == nil {
				return id
			}
		}
	}
	return pgtype.UUID{}
}
func (c SyndraExpertNotifications) MatchesIssue(ctx context.Context, workspace, id pgtype.UUID) (bool, error) {
	q := c.Handler.Queries
	ws, err := q.GetWorkspace(ctx, workspace)
	if err != nil || ws.Slug != externalissue.ExpertWorkspace {
		return false, err
	}
	bug, err := q.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: workspace, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || externalissue.IsSyndraBug(bug) {
		return err == nil, err
	}
	if bug.AssigneeType.String != "agent" || !bug.AssigneeID.Valid {
		return false, nil
	}
	agent, err := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{WorkspaceID: workspace, ID: bug.AssigneeID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return externalissue.IsWorkspaceBugExpert(ctx, q, agent, workspace)
}

type expertReviewLink struct {
	Repo string
	Code string
}

type expertSendOptions struct {
	start        *repairStartNotice
	overrideText string
	taskReply    bool
	reviewLinks  []expertReviewLink
}

func (c SyndraExpertNotifications) Send(ctx context.Context, msg notifications.NotificationMessage) error {
	if !c.AllowsInboxEvent(msg.Type, msg.Details) {
		return nil
	}
	return c.send(ctx, msg, msg.InboxItemID, expertSendOptions{})
}

var errNoActiveExpertInstallation = errors.New("no active Feishu bug expert installation")

func (c SyndraExpertNotifications) activeExpertInstallation(ctx context.Context, ws pgtype.UUID) (lark.Installation, error) {
	h := c.Handler
	installs, err := h.LarkInstallations.ListByWorkspace(ctx, ws)
	if err != nil {
		return lark.Installation{}, err
	}
	var selected lark.Installation
	for _, inst := range installs {
		if inst.Status != string(lark.InstallationActive) {
			continue
		}
		agent, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{WorkspaceID: ws, ID: inst.AgentID})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return lark.Installation{}, err
		}
		ok, err := externalissue.IsWorkspaceBugExpert(ctx, h.Queries, agent, ws)
		if err != nil {
			return lark.Installation{}, err
		}
		if !ok {
			continue
		}
		if selected.ID.Valid {
			return lark.Installation{}, errors.New("ambiguous active Feishu bug expert installation")
		}
		selected = inst
	}
	if !selected.ID.Valid {
		return lark.Installation{}, errNoActiveExpertInstallation
	}
	return selected, nil
}

func (c SyndraExpertNotifications) send(ctx context.Context, msg notifications.NotificationMessage, deliveryKey string, opts expertSendOptions) error {
	h := c.Handler
	start := opts.start
	ws, user := parseUUID(msg.WorkspaceID), parseUUID(msg.RecipientUserID)
	id, err := util.ParseUUID(msg.IssueID)
	if err != nil {
		return errors.New("notification no longer references an issue")
	}
	ok, err := c.MatchesIssue(ctx, ws, id)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("Syndra bug no longer in expert workspace")
	}
	bug, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{WorkspaceID: ws, ID: id})
	if err != nil {
		return err
	}
	if start != nil {
		valid, err := c.currentRepairStart(ctx, bug, *start)
		if err != nil || !valid {
			return err
		}
	}
	member, err := h.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{WorkspaceID: ws, UserID: user})
	if err != nil {
		return err
	}
	visible, err := projectaccess.ForMember(ctx, h.Queries, member)
	if err != nil {
		return err
	}
	if !visible.CanSeeProject(bug.ProjectID) {
		return errors.New("recipient cannot access bug")
	}
	selected, err := c.activeExpertInstallation(ctx, ws)
	if err != nil {
		return err
	}
	if start != nil && selected.AgentID != start.agent {
		return nil
	}
	// Terminal completion/closure notices for existing topics are delivered by
	// RunIssueClosures. Avoid sending a duplicate generic "任务状态已更新" reply
	// when a member also opted into status_changes.
	if start == nil && opts.overrideText == "" && !opts.taskReply && msg.Type == "status_changed" {
		if cat, catErr := issuestatus.CategoryWithError(ctx, h.Queries, ws, bug.Status); catErr == nil && (cat == issuestatus.CategoryDone || cat == issuestatus.CategoryClosed) {
			var hasTopic bool
			if err := h.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM local_syndra_feishu_issue_topic WHERE installation_id=$1 AND member_id=$2 AND issue_id=$3)`, selected.ID, user, bug.ID).Scan(&hasTopic); err == nil && hasTopic {
				return nil
			}
		}
	}
	binding, err := h.Queries.FindChannelBindingForMemberOnAgentInstallation(ctx, db.FindChannelBindingForMemberOnAgentInstallationParams{
		WorkspaceID: ws, MulticaUserID: user, ChannelType: string(channel.TypeFeishu), AgentID: selected.AgentID,
	})
	idType, recipient := "open_id", binding.ChannelUserID
	if errors.Is(err, pgx.ErrNoRows) && selected.TenantKey.String != "" {
		// The login app's open_id is NOT portable. A verified tenant user_id
		// can receive the first proactive message before the member binds this bot.
		idType = "user_id"
		err = h.DB.QueryRow(ctx, `SELECT min(external_user_id) FROM user_external_identity
			WHERE user_id=$1 AND provider='lark' AND tenant_key=$2 AND external_user_id<>''
			HAVING count(DISTINCT external_user_id)=1`, user, selected.TenantKey.String).Scan(&recipient)
	} else if err == nil && binding.InstallationID != selected.ID {
		return errors.New("recipient binding belongs to a different Feishu installation")
	}
	if errors.Is(err, pgx.ErrNoRows) {
		// Scan-installed bots can lack a tenant_key. A unique union_id is
		// addressable across apps of the same developer; Feishu rejects it
		// outside that scope. Never substitute the login app's open_id.
		idType = "union_id"
		err = h.DB.QueryRow(ctx, `SELECT min(union_id) FROM user_external_identity
			WHERE user_id=$1 AND provider='lark' AND union_id<>'' AND ($2::text='' OR tenant_key=$2)
			HAVING count(DISTINCT union_id)=1`, user, selected.TenantKey.String).Scan(&recipient)
	}
	if err != nil || recipient == "" {
		return fmt.Errorf("missing recipient binding or verified tenant user ID: %v", err)
	}
	creds, err := selected.Credentials(h.LarkInstallations)
	if err != nil {
		return err
	}
	body, issueURL := msg.Body, msg.URL
	msg.Body, msg.URL = "", ""
	var content string
	var rich bool
	if opts.overrideText != "" {
		content = opts.overrideText
	} else if opts.taskReply {
		content, rich = lark.FormatExpertReply(body, issueURL)
	} else if start != nil {
		content = fmt.Sprintf("我已开始排查 %s。需要你选分支，或有修复结果时，我会在这里告诉你。", msg.IssueIdentifier)
	} else {
		content, rich = lark.FormatExpertNotification(enterpriseLark.NotificationText(msg), body, issueURL)
	}
	var root string
	if idType == "open_id" {
		root, err = h.boundExpertIssueRoot(ctx, selected, user, bug.ID, binding, creds)
		if err != nil {
			return err
		}
	}
	if root == "" {
		root, _, err = h.expertIssueRoot(ctx, selected.ID, user, bug.ID, idType, recipient, func(key string) (string, error) {
			card := lark.ExpertTopicCard(msg.IssueIdentifier, bug.Title, bug.Metadata, issueURL)
			card.InstallationID, card.RecipientIDType, card.RecipientID, card.IdempotencyKey = creds, idType, recipient, key
			return h.LarkAPIClient.SendMarkdownCard(ctx, card)
		})
	}
	if err != nil {
		return err
	}
	// For initial assignment (non-reopen), the topic cover card itself is the
	// single first problem push; do not post a redundant legacy "你被指派了"
	// reply inside the topic or re-notify when the topic already exists.
	isReopen := c.CoalescedInboxID(msg.Type, msg.Details).Valid
	if start == nil && opts.overrideText == "" && !opts.taskReply && msg.Type == "issue_assigned" && !isReopen {
		return nil
	}
	var deliveredID string
	send := func(thread bool) error {
		target := lark.ReplyTarget{MessageID: root, InThread: thread}
		if rich {
			deliveredID, err = h.LarkAPIClient.SendMarkdownCard(ctx, lark.SendMarkdownCardParams{InstallationID: creds, ReplyTarget: target, Markdown: content, IdempotencyKey: deliveryKey})
			return err
		}
		text := content
		if isReopen {
			text = "这个 Bug 已重新打开，当前状态：待办。"
			if msg.Type == "issue_assigned" {
				text = "这个 Bug 已重新打开，并重新指派给你，请继续处理。"
			}
		}
		deliveredID, err = h.LarkAPIClient.SendTextMessage(ctx, lark.SendTextParams{InstallationID: creds, ReplyTarget: target, Text: text, IdempotencyKey: deliveryKey})
		return err
	}
	err = send(true)
	if lark.ThreadFormatUnavailable(err) {
		err = send(false) // This chat cannot render threads; keep a native quote of the same root.
	}
	if lark.ReplyRootGone(err) {
		// A recalled root cannot receive even a quote. Deliver the notification
		// to the already verified member and use that message as the new root.
		var next string
		if rich {
			next, err = h.LarkAPIClient.SendMarkdownCard(ctx, lark.SendMarkdownCardParams{InstallationID: creds, RecipientIDType: idType, RecipientID: recipient, Markdown: content, IdempotencyKey: deliveryKey})
		} else {
			next, err = h.LarkAPIClient.SendTextMessage(ctx, lark.SendTextParams{InstallationID: creds, RecipientIDType: idType, RecipientID: recipient, Text: content, IdempotencyKey: deliveryKey})
		}
		if err == nil && next != "" {
			deliveredID = next
			_, err = h.DB.Exec(ctx, `UPDATE local_syndra_feishu_issue_topic SET root_message_id=$1 WHERE installation_id=$2 AND member_id=$3 AND issue_id=$4 AND root_message_id=$5`, next, selected.ID, user, bug.ID, root)
		}
	}
	if err == nil && deliveredID != "" {
		for _, link := range opts.reviewLinks {
			if link.Repo == "" || link.Code == "" {
				continue
			}
			if linkErr := h.Queries.LinkBugCodeReviewMessage(ctx, db.LinkBugCodeReviewMessageParams{
				WorkspaceID: ws, IssueID: bug.ID, MemberID: user, InstallationID: selected.ID,
				MessageID: pgtype.Text{String: deliveredID, Valid: true}, Repo: link.Repo, Code: link.Code,
			}); linkErr != nil && err == nil {
				err = linkErr
			}
		}
		var review struct{ Reason, Repo, Code string }
		if json.Unmarshal(msg.Details, &review) == nil && review.Reason == "syndra_code_review" {
			err = h.Queries.LinkBugCodeReviewMessage(ctx, db.LinkBugCodeReviewMessageParams{WorkspaceID: ws, IssueID: bug.ID, MemberID: user, InstallationID: selected.ID, MessageID: pgtype.Text{String: deliveredID, Valid: true}, Repo: review.Repo, Code: review.Code})
		}
	}
	return err
}
