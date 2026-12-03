package lark

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestSyndraSenderEvidenceBoundToConnectionAndTenant(t *testing.T) {
	bot := Installation{ID: mustUUID("11111111-1111-4111-8111-111111111111"), AppID: "cli_expert", BindingGeneration: "g1", BotOpenID: "ou_bot"}
	for _, tc := range []struct {
		desc, headerTenant, senderTenant, app, senderType, chat string
		want                                                    bool
	}{
		{"verified", "corp", "corp", bot.AppID, "user", "p2p", true},
		{"external tenant", "corp", "foreign", bot.AppID, "user", "p2p", false},
		{"no app tenant anchor", "", "corp", bot.AppID, "user", "p2p", false},
		{"other connection", "corp", "corp", "cli_other", "user", "p2p", false},
		{"app sender", "corp", "corp", bot.AppID, "app", "p2p", false},
		{"group", "corp", "corp", bot.AppID, "user", "group", false},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			raw, e := json.Marshal(map[string]any{"header": map[string]string{"event_type": "im.message.receive_v1", "app_id": tc.app, "tenant_key": tc.headerTenant, "event_id": "evt"},
				"event": map[string]any{"sender": map[string]any{"sender_type": tc.senderType, "tenant_key": tc.senderTenant, "sender_id": map[string]string{"open_id": "ou_human", "user_id": "employee", "union_id": "on_human"}},
					"message": map[string]any{"chat_id": "oc_chat", "chat_type": tc.chat, "message_id": "om_id", "message_type": "text", "content": `{"text":"@_user_1 帮我修一下"}`, "mentions": []map[string]any{{"key": "@_user_1", "id": map[string]string{"open_id": "ou_bot", "union_id": "on_mentioned"}}}}}})
			if e != nil {
				t.Fatal(e)
			}
			lm, ok, e := NewLarkJSONFrameDecoder().Decode(raw, bot)
			if !ok || e != nil || (lm.SenderEvidence != nil) != tc.want {
				t.Fatal(lm.SenderEvidence, e)
			}
			if tc.want && (lm.SenderEvidence.UserID != "employee" || lm.SenderEvidence.UnionID != "on_human" || lm.SenderEvidence.Generation != "g1") {
				t.Fatal("used the wrong identity")
			}
		})
	}
}

func TestSyndraRepairTextOnlyUsesVisibleOwnWords(t *testing.T) {
	mentions := []LarkMessageMention{{Key: "@_user_1", ID: "ou_expert"}, {Key: "@_user_2", ID: "ou_other", Name: "测试同学"}}
	makePost := func(parts string) string { return `{"title":"","content":[[` + parts + `]]}` }
	for _, tc := range []struct{ name, kind, content, want string }{
		{"self text", "text", `{"text":"@_user_1 帮我修一下"}`, "帮我修一下"},
		{"native post", "post", makePost(`{"tag":"at","user_id":"@_user_1"},{"tag":"text","text":"帮我修一下"}`), "帮我修一下"},
		{"other mentioned", "post", makePost(`{"tag":"at","user_id":"ou_other"},{"tag":"text","text":"报的那个，麻烦你处理一下"}`), "@测试同学报的那个，麻烦你处理一下"},
		{"screenshot caption", "post", makePost(`{"tag":"img","image_key":"not an instruction"},{"tag":"text","text":"能把这个初始化补上吗？"}`), "能把这个初始化补上吗？"},
		{"hidden link", "post", makePost(`{"tag":"a","text":"进度","href":"帮我修一下"}`), "进度"},
		{"code sample", "post", makePost(`{"tag":"code_block","text":"帮我修一下"}`), ""},
		{"forward", "merge_forward", `{"text":"帮我修一下"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RepairRequestText(LarkMessage{MessageType: tc.kind, Content: tc.content, Mentions: mentions}, "ou_expert"); got != tc.want {
				t.Fatalf("%q, want %q", got, tc.want)
			}
		})
	}
}

func TestSyndraBindingHintInOriginalPrivateTopic(t *testing.T) {
	for _, tc := range []struct {
		name         string
		scoped, fail bool
		thread, want string
	}{
		{"card sent", true, false, "omt_root", "卡片已发到"},
		{"card failed", true, true, "omt_root", "没能确认绑定卡片是否发出"},
		{"ordinary bot", false, false, "omt_root", ""},
		{"flat direct", true, false, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubAPIClientWithRecorder{configured: true}
			if tc.fail {
				stub.bindingErr = errors.New("transport error")
			}
			r := NewLarkOutcomeReplier(OutcomeReplierConfig{APIClient: stub, BindingSvc: fakeBindingMinter{raw: "fixture_secret"}, Credentials: stubCredentialsResolver{secret: "fixture"}, Queries: stubReplierQueries{}, AppURL: "https://example.test", BindingTopicHint: func(context.Context, Installation) bool { return tc.scoped }})
			r.Reply(t.Context(), Installation{ID: mustUUID("11111111-1111-4111-8111-111111111111"), AppID: "cli_test"}, InboundMessage{ChatType: ChatTypeP2P, ChatID: "oc_test", MessageID: "om_user_msg", ThreadID: tc.thread, SenderOpenID: "ou_sender"}, DispatchResult{Outcome: OutcomeNeedsBinding, SenderOpenID: "ou_sender"})
			if len(stub.bindingCalls) != 1 {
				t.Fatal("binding card not attempted once")
			}
			if tc.want == "" {
				if len(stub.textOut) != 0 {
					t.Fatal("unexpected topic hint")
				}
				return
			}
			if len(stub.textOut) != 1 {
				t.Fatal("missing hint")
			}
			out := stub.textOut[0]
			if out.ReplyTarget.MessageID != "om_user_msg" || !out.ReplyTarget.InThread || !strings.Contains(out.Text, tc.want) || strings.Contains(out.Text, "fixture_secret") {
				t.Fatal("wrong hint or target", out.Text)
			}
		})
	}
}
