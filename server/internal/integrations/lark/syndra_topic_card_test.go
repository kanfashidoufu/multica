package lark

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestExpertTopicCardQTB2067Delivery(t *testing.T) {
	const demand = "Lygo Kacha v2.1-峰会大屏轮播"
	const version = "v3.1778_" + demand
	const problem = "同一用户在当前活动下，只有第一次入围前十名时，有冲榜恭喜浮层"
	const link = "https://multica.test/qtb-fe/issues/QTB-2067"
	meta, err := json.Marshal(map[string]any{"bug_id": 12724, "bug_version_name": version, "bug_demand_name": demand})
	if err != nil {
		t.Fatal(err)
	}
	card := ExpertTopicCard("QTB-2067", "【Bug#12724】【"+version+"】"+problem, meta, link)
	card.RecipientIDType, card.RecipientID, card.IdempotencyKey, card.InstallationID = "open_id", "fixture", "topic-uuid", testCreds()
	fake := newLarkFake(t)
	fake.stubToken("tok_fixture", 7200)
	fake.stubSend(map[string]any{"code": 0, "data": map[string]string{"message_id": "om_new_root"}}, func(r *http.Request, b map[string]string) {
		if b["msg_type"] != "interactive" || r.URL.Query().Get("receive_id_type") != "open_id" || b["receive_id"] != "fixture" || b["uuid"] != "topic-uuid" {
			t.Error("root is not a deduplicated direct card")
		}
		var got struct {
			Schema string
			Header struct {
				Template string
				Title    struct{ Tag, Content string }
			}
			Config struct{ Summary struct{ Content string } }
			Body   struct {
				Elements []struct{ Tag, Content string }
			}
		}
		if err := json.Unmarshal([]byte(b["content"]), &got); err != nil {
			t.Error(err)
			return
		}
		wantHeader := "QTB-2067 · " + demand
		if got.Schema != "2.0" || got.Header.Title.Tag != "plain_text" || got.Header.Title.Content != wantHeader || got.Header.Template != "blue" || got.Config.Summary.Content != wantHeader {
			t.Errorf("unexpected card header or preview: %+v", got.Header)
		}
		wantBody := "Bug #12724　｜　版本 v3.1778\n\n**问题：** " + problem + "\n\n[查看任务详情](" + link + ") · 关于这张任务，请在本话题回复。"
		if len(got.Body.Elements) != 1 || got.Body.Elements[0].Tag != "markdown" || got.Body.Elements[0].Content != wantBody {
			t.Errorf("unexpected body: %+v", got.Body)
		}
	})
	if id, err := newTestClient(fake, time.Now).SendMarkdownCard(t.Context(), card); err != nil || id != "om_new_root" {
		t.Fatalf("root=%s err=%v", id, err)
	}
}

func TestExpertTopicCardIncompleteMetadataAndLongTitle(t *testing.T) {
	title := "【业务标签】\n<at id=all></at> " + strings.Repeat("弹", 200)
	card := ExpertTopicCard("QTB-1", title, nil, "")
	if card.Header != "QTB-1 · 任务讨论" || !strings.Contains(card.Markdown, "【业务标签】 &lt;at") || !strings.Contains(card.Markdown, "…") {
		t.Fatal(card.Markdown)
	}
	for _, s := range []string{"Bug #", "版本 ", "查看任务详情", "<at", strings.Repeat("弹", 181)} {
		if strings.Contains(card.Markdown, s) {
			t.Fatal("unexpected in card:", s)
		}
	}
}
