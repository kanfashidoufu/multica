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
