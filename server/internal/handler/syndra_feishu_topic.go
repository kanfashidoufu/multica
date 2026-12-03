package handler

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/integrations/channel"
	"github.com/multica-ai/multica/server/internal/integrations/channel/engine"
	"github.com/multica-ai/multica/server/internal/integrations/lark"
	"github.com/multica-ai/multica/server/internal/projectaccess"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func (h *Handler) expertIssueRoot(ctx context.Context, installation, member, issue pgtype.UUID, kind, address string, send func(key string) (string, error)) (string, error) {
	const scope = "installation_id=$1 AND member_id=$2 AND issue_id=$3 AND recipient_type=$4 AND recipient_id=$5"
	var root string
	err := h.DB.QueryRow(ctx, "SELECT root_message_id FROM local_syndra_feishu_issue_topic WHERE "+scope, installation, member, issue, kind, address).Scan(&root)
	if !errors.Is(err, pgx.ErrNoRows) {
		return root, err
	}
	// Concurrent first notifications send the same root with the same provider
	// idempotency key, but each actual notification keeps its own inbox UUID.
	key := uuid.NewSHA1(installation.Bytes, []byte(strings.Join([]string{"issue-topic", uuidToString(member), uuidToString(issue), kind, address}, ":"))).String()
	root, err = send(key)
	if err != nil {
		return "", err
	}
	if root == "" {
		return "", errors.New("Feishu did not return a task root")
	}
	return h.rememberExpertRoot(ctx, installation, member, issue, kind, address, root)
}

func (h *Handler) rememberExpertRoot(ctx context.Context, installation, member, issue pgtype.UUID, kind, address, root string) (string, error) {
	err := h.DB.QueryRow(ctx, `INSERT INTO local_syndra_feishu_issue_topic(installation_id,member_id,issue_id,recipient_type,recipient_id,root_message_id)
		VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (installation_id,member_id,issue_id,recipient_type,recipient_id)
		DO UPDATE SET root_message_id=local_syndra_feishu_issue_topic.root_message_id RETURNING root_message_id`,
		installation, member, issue, kind, address, root).Scan(&root)
	return root, err
}

// A manual /issue starts the discussion at the user's command. A group
// acknowledgement is in-group, but private inbox deliveries never move there.
func (h *Handler) ExpertCreatedIssueTarget(ctx context.Context, inst lark.Installation, msg lark.InboundMessage, res lark.DispatchResult) (lark.ReplyTarget, error) {
	var none lark.ReplyTarget
	if res.IssueWorkspaceSlug != externalissue.ExpertWorkspace || !res.IssueID.Valid || res.IssueDuplicate || msg.MessageID == "" {
		return none, nil
	}
	agent, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: inst.AgentID, WorkspaceID: inst.WorkspaceID})
	if err != nil {
		return none, err
	}
	ok, err := externalissue.IsWorkspaceBugExpert(ctx, h.Queries, agent, inst.WorkspaceID)
	if !ok || err != nil {
		return none, err
	}
	issue, err := h.Queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{ID: res.IssueID, WorkspaceID: inst.WorkspaceID})
	if err != nil || issue.AssigneeType.String != "agent" || issue.AssigneeID != inst.AgentID {
		return none, err
	}
	if msg.ChatType == lark.ChatTypeGroup {
		return lark.ReplyTarget{MessageID: msg.MessageID, InThread: true}, nil
	}
	if msg.ChatType != lark.ChatTypeP2P || msg.SenderOpenID == "" {
		return none, nil
	}
	b, err := h.Queries.GetChannelUserBindingByUserID(ctx, db.GetChannelUserBindingByUserIDParams{InstallationID: inst.ID, ChannelUserID: string(msg.SenderOpenID)})
	if err != nil || b.WorkspaceID != inst.WorkspaceID {
		return none, err
	}
	var root string
	if msg.ThreadID != "" || msg.RootID != "" {
		// A task created from inside an existing discussion needs a new root.
		creds, e := inst.Credentials(h.LarkInstallations)
		if e != nil {
			return none, e
		}
		root, err = h.expertIssueRoot(ctx, inst.ID, b.MulticaUserID, res.IssueID, "open_id", string(msg.SenderOpenID), func(key string) (string, error) {
			return h.LarkAPIClient.SendTextMessage(ctx, lark.SendTextParams{InstallationID: creds, RecipientIDType: "open_id", RecipientID: string(msg.SenderOpenID), IdempotencyKey: key, Text: res.IssueIdentifier + " · " + issue.Title + "\n关于这张任务，请在这里回复。"})
		})
	} else {
		root, err = h.rememberExpertRoot(ctx, inst.ID, b.MulticaUserID, res.IssueID, "open_id", string(msg.SenderOpenID), msg.MessageID)
	}
	return lark.ReplyTarget{MessageID: root, InThread: true}, err
}

// Resolve only our own delivered roots. A message quoting ordinary bot
// traffic stays in the existing DM; the issue number in a message is not proof.
func (h *Handler) SyndraFeishuIssueReply(ctx context.Context, inst engine.ResolvedInstallation, sender engine.ResolvedIdentity, msg channel.InboundMessage) (string, string, error) {
	if !inst.Active || msg.Source.ChannelType != channel.TypeFeishu || msg.Source.ChatType != channel.ChatTypeP2P || msg.ReplyTo == nil {
		return "", "", nil
	}
	root := msg.ReplyTo.RootID
	if root == "" {
		root = msg.ReplyTo.MessageID
	}
	if root == "" {
		return "", "", nil
	}
	var project, issueID pgtype.UUID
	var prefix, kind string
	var number int32
	lookup := func(id string) error {
		return h.DB.QueryRow(ctx, `SELECT i.project_id,w.issue_prefix,i.number,i.id,t.recipient_type FROM local_syndra_feishu_issue_topic t
		JOIN issue i ON i.id=t.issue_id JOIN workspace w ON w.id=i.workspace_id
		JOIN channel_installation c ON c.id=t.installation_id AND c.workspace_id=w.id
		WHERE t.installation_id=$1 AND t.member_id=$2 AND t.root_message_id=$3 AND w.id=$4 AND w.slug=$5 AND c.agent_id=$6
		AND (t.recipient_type<>'open_id' OR t.recipient_id=$7) ORDER BY (t.recipient_type='open_id') DESC LIMIT 1`,
			inst.ID, sender.UserID, id, inst.WorkspaceID, externalissue.ExpertWorkspace, inst.AgentID, msg.Source.SenderID).Scan(&project, &prefix, &number, &issueID, &kind)
	}
	err := lookup(root)
	// Some flat DM quotes provide only the immediate parent. Follow exactly
	// one verified bot reply to its root, never a forward or arbitrary text.
	bot, ok := inst.Platform.(lark.Installation)
	if errors.Is(err, pgx.ErrNoRows) && ok && bot.ID == inst.ID && h.LarkAPIClient != nil && msg.ReplyTo.MessageID != "" && root == msg.ReplyTo.MessageID {
		var known bool
		if e := h.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM local_syndra_feishu_issue_topic WHERE installation_id=$1 AND member_id=$2)`, inst.ID, sender.UserID).Scan(&known); e != nil {
			return "", "", e
		}
		if known {
			creds, e := bot.Credentials(h.LarkInstallations)
			if e != nil {
				return "", "", e
			}
			items, e := h.LarkAPIClient.GetMessage(ctx, creds, msg.ReplyTo.MessageID)
			if e == nil && len(items) == 1 {
				m := items[0]
				if m.MessageID == msg.ReplyTo.MessageID && !m.Deleted && m.UpperMessageID == "" && m.SenderType == "app" && m.SenderID != "" && (m.SenderID == bot.AppID || m.SenderID == bot.BotOpenID) {
					root = m.RootID
					if root == "" {
						root = m.ParentID
					}
					if root != "" {
						err = lookup(root)
					}
				}
			}
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	agent, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{WorkspaceID: inst.WorkspaceID, ID: inst.AgentID})
	if err != nil {
		return "", "", err
	}
	expert, err := externalissue.IsWorkspaceBugExpert(ctx, h.Queries, agent, inst.WorkspaceID)
	if !expert || err != nil {
		return "", "", err
	}
	member, err := h.Queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: sender.UserID, WorkspaceID: inst.WorkspaceID})
	if err != nil {
		return "", "", err
	}
	vis, err := projectaccess.ForMember(ctx, h.Queries, member)
	if err != nil {
		return "", "", err
	}
	if !vis.CanSeeProject(project) {
		return "", "", errors.New("task topic no longer accessible")
	}
	if kind != "open_id" {
		// An initial card can be addressed by tenant user_id / union_id. Keep
		// this verified topic for future notifications after silent binding.
		_, err = h.DB.Exec(ctx, `INSERT INTO local_syndra_feishu_issue_topic(installation_id,member_id,issue_id,recipient_type,recipient_id,root_message_id)
			SELECT b.installation_id,b.multica_user_id,$4,'open_id',b.channel_user_id,$5 FROM channel_user_binding b
			WHERE b.installation_id=$1 AND b.workspace_id=$2 AND b.multica_user_id=$3 AND b.channel_type='feishu'
			AND b.channel_user_id=$6 AND b.config->>'source'='syndra_verified_sender'
			ON CONFLICT (installation_id,member_id,issue_id,recipient_type,recipient_id) DO NOTHING`, inst.ID, inst.WorkspaceID, sender.UserID, issueID, root, msg.Source.SenderID)
		if err != nil {
			return "", "", err
		}
	}
	return root, service.IssueIdentifier(prefix, number), nil
}
