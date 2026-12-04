package handler

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/externalissue"
	"github.com/multica-ai/multica/server/internal/integrations/channel"
	"github.com/multica-ai/multica/server/internal/integrations/channel/engine"
	"github.com/multica-ai/multica/server/internal/integrations/lark"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// The native resolver remains authoritative for all existing bindings. Only an
// unbound human DM to the local expert can reuse a verified directory identity.
type SyndraFeishuIdentity struct {
	Handler *Handler
	Next    engine.IdentityResolver
}

func (s SyndraFeishuIdentity) ResolveSender(ctx context.Context, inst engine.ResolvedInstallation, msg channel.InboundMessage) (engine.ResolvedIdentity, error) {
	res, err := s.Next.ResolveSender(ctx, inst, msg)
	if !errors.Is(err, engine.ErrSenderUnbound) || !inst.Active || msg.Source.ChannelType != channel.TypeFeishu || msg.Source.ChatType != channel.ChatTypeP2P {
		return res, err
	}
	bot, ok := inst.Platform.(lark.Installation)
	var lm lark.InboundMessage
	if !ok || bot.ID != inst.ID || bot.WorkspaceID != inst.WorkspaceID || bot.AgentID != inst.AgentID || json.Unmarshal(msg.Raw, &lm) != nil || lm.SenderEvidence == nil {
		return res, err
	}
	p := lm.SenderEvidence
	if lm.EventType != "im.message.receive_v1" || lm.EventID == "" || lm.EventID != msg.EventID || lm.MessageID == "" || lm.MessageID != msg.MessageID ||
		lm.ChatType != lark.ChatTypeP2P || string(lm.ChatID) != msg.Source.ChatID || lm.ChatID == "" || lm.SenderOpenID == "" || string(lm.SenderOpenID) != msg.Source.SenderID ||
		lm.AppID != bot.AppID || p.InstallationID != bot.ID.String() || p.Generation != bot.BindingGeneration || p.TenantKey == "" ||
		(bot.TenantKey.Valid && bot.TenantKey.String != p.TenantKey) || (p.UserID == "" && p.UnionID == "") {
		return res, err
	}
	h := s.Handler
	lookup := db.FindSyndraBindingMemberParams{WorkspaceID: inst.WorkspaceID, InstallationID: inst.ID, SenderOpenID: msg.Source.SenderID, Tenant: p.TenantKey, Employee: p.UserID, UnionID: p.UnionID}
	var unionMember pgtype.UUID
	if p.UserID == "" {
		// An installation row can be reused when the agent changes Feishu apps.
		// Verify the saved union-addressed card was sent by THIS bot, not
		// just by a historical owner of the same installation UUID.
		if h.LarkAPIClient == nil || h.LarkInstallations == nil || !h.SyndraBindingTopicHint(ctx, bot) {
			return res, err
		}
		candidate, e := h.Queries.FindSyndraBindingMember(ctx, lookup)
		if errors.Is(e, pgx.ErrNoRows) {
			return res, err
		}
		if e != nil {
			return res, e
		}
		var root string
		e = h.DB.QueryRow(ctx, `SELECT root_message_id FROM local_syndra_feishu_issue_topic WHERE installation_id=$1 AND member_id=$2 AND recipient_type='union_id' AND recipient_id=$3 ORDER BY (root_message_id=$4) DESC,issue_id DESC LIMIT 1`, inst.ID, candidate.ID, p.UnionID, lm.RootID).Scan(&root)
		if errors.Is(e, pgx.ErrNoRows) {
			return res, err
		}
		if e != nil {
			return res, e
		}
		creds, e := bot.Credentials(h.LarkInstallations)
		if e != nil {
			return res, e
		}
		readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		rows, e := h.LarkAPIClient.GetMessage(readCtx, creds, root)
		cancel()
		if e != nil || len(rows) != 1 {
			return res, err
		}
		r := rows[0]
		if r.MessageID != root || r.SenderType != "app" || r.SenderID == "" || (r.SenderID != bot.AppID && r.SenderID != bot.BotOpenID) || r.Deleted || r.UpperMessageID != "" {
			return res, err
		}
		unionMember = candidate.ID
	}
	tx, e := h.TxStarter.Begin(ctx)
	if e != nil {
		return res, e
	}
	defer tx.Rollback(ctx)
	q := h.Queries.WithTx(tx)
	_, e = q.LockSyndraBindingInstallation(ctx, db.LockSyndraBindingInstallationParams{InstallationID: inst.ID, WorkspaceID: inst.WorkspaceID, AgentID: inst.AgentID, Slug: externalissue.ExpertWorkspace, AppID: bot.AppID, Generation: p.Generation, Tenant: p.TenantKey})
	if errors.Is(e, pgx.ErrNoRows) {
		return res, err
	}
	if e != nil {
		return res, e
	}
	a, e := q.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{WorkspaceID: inst.WorkspaceID, ID: inst.AgentID})
	if errors.Is(e, pgx.ErrNoRows) {
		return res, err
	}
	if e != nil {
		return res, e
	}
	shared, e := externalissue.IsWorkspaceBugExpert(ctx, q, a, inst.WorkspaceID)
	if e != nil {
		return res, e
	}
	if !shared {
		return res, err
	}
	user, e := q.FindSyndraBindingMember(ctx, lookup)
	if errors.Is(e, pgx.ErrNoRows) {
		return res, err
	}
	if e != nil {
		return res, e
	}
	if auth.IsTemporarilyDisabledUser(user.ID.String(), user.Email) {
		return res, engine.ErrSenderNotMember
	}
	if unionMember.Valid && unionMember != user.ID {
		return res, err
	}
	config, _ := json.Marshal(map[string]string{"source": "syndra_verified_sender", "syndra_app_id": bot.AppID, "syndra_topic_app": bot.AppID, "syndra_topic_chat": msg.Source.ChatID})
	_, e = q.CreateChannelUserBinding(ctx, db.CreateChannelUserBindingParams{WorkspaceID: inst.WorkspaceID, MulticaUserID: user.ID, InstallationID: inst.ID, ChannelType: "feishu", ChannelUserID: msg.Source.SenderID, Config: config})
	if errors.Is(e, pgx.ErrNoRows) {
		return res, err
	}
	if e != nil {
		return res, e
	}
	if e = tx.Commit(ctx); e != nil {
		return res, e
	}
	return engine.ResolvedIdentity{UserID: user.ID}, nil
}

func (h *Handler) SyndraBindingTopicHint(ctx context.Context, inst lark.Installation) bool {
	ws, e := h.Queries.GetWorkspace(ctx, inst.WorkspaceID)
	if e != nil || ws.Slug != externalissue.ExpertWorkspace {
		return false
	}
	a, e := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{ID: inst.AgentID, WorkspaceID: ws.ID})
	if e != nil {
		return false
	}
	ok, e := externalissue.IsWorkspaceBugExpert(ctx, h.Queries, a, ws.ID)
	return ok && e == nil
}
