package lark

import (
	"strings"
	"testing"
)

func TestExpertReceiptIgnoresFormattingInEnvelope(t *testing.T) {
	const header = "QTB-1974 · [标题](https://example.test/title)"
	const target = "https://example.test/issues/QTB-1974"
	got, rich := FormatExpertNotification(header, "已记录分支，继续修复。", target)
	if rich || got != header+"\n已记录分支，继续修复。\n"+target {
		t.Fatalf("short receipt: %q, rich=%v", got, rich)
	}
}

func TestExpertReportPreviewKeepsCompleteBlocks(t *testing.T) {
	const link = "https://multica.test/qtb-fe/issues/QTB-1974"
	long := strings.Repeat("测", expertReportLimit)
	for _, tc := range []struct{ name, body, keep string }{
		{"paragraph", "**结论**\n\n已验证。\n\n" + long, "**结论**\n\n已验证。"},
		{"fenced code with blank lines", "**结论**\n\n```text\n证据\n\n" + long + "\n```", "**结论**"},
		{"single block", "**结论** " + long, ""},
		{"paragraph ending at limit", long + "\n\n**下一段**", long},
		{"list", "**结论**\n\n- 第一项\n- " + long, "**结论**"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, rich := FormatExpertNotification("通知", tc.body, link)
			if !rich || !strings.Contains(got, "[查看完整结果]("+link+")") {
				t.Fatal("missing report link")
			}
			if preview, omitted := expertReportPreview(tc.body); !omitted || preview != tc.keep {
				t.Fatalf("unexpected partial block: %q", preview)
			}
		})
	}
	if got, omitted := expertReportPreview(long); got != long || omitted {
		t.Error("exact rune limit must retain the whole paragraph")
	}
}

func TestFormatExpertReplyOmitsLegacyHeader(t *testing.T) {
	const link = "https://multica.test/qtb-fe/issues/QTB-3036"
	got, rich := FormatExpertReply("[@开发](mention://member/00000000-0000-4000-8000-000000000001) 已合并到 test 分支。[syndra-branch:00000000-0000-4000-8000-000000000002]", link)
	if rich || got != "@开发 已合并到 test 分支。" {
		t.Fatalf("unexpected plain reply: got=%q rich=%v", got, rich)
	}
	md, rich := FormatExpertReply("**合并完成**\n\n- 目标：`test`\n- 提交：`abc123`", link)
	if !rich || md != "**合并完成**\n\n- 目标：`test`\n- 提交：`abc123`" {
		t.Fatalf("unexpected markdown reply: got=%q rich=%v", md, rich)
	}
	long := "**分析结论**\n\n" + strings.Repeat("测", expertReportLimit)
	clipped, rich := FormatExpertReply(long, link)
	if !rich || !strings.Contains(clipped, "正文较长") || !strings.Contains(clipped, "[查看完整结果]("+link+")") {
		t.Fatalf("truncated reply missing link: %q", clipped)
	}
}
