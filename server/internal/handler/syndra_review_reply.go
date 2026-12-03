package handler

import (
	"regexp"
	"strings"

	"github.com/multica-ai/multica/server/internal/externalissue"
)

// Commands identify an action, not an actor. The caller supplies the bound
// member and the original issue topic. Ambiguous messages remain normal chat.
var reviewRef = regexp.MustCompile(`(?s)^(?:评审\s*)?([a-f0-9]{12})\s+(.+)$`)
var prRequest = regexp.MustCompile(`^(接受风险[，,、 ]+)?(?:请|帮我)?(?:把(?:这次)?(?:改动|修复))?(?:提\s*(?i:PR)\s*(?:到|至)|(?:合并|合入)(?:到|至)?)\s*([^\s，。！？?！]+?)(?:\s*分支)?[。！!]?$`)

func parseReviewReply(body string) *externalissue.ReviewReply {
	d := externalissue.ReviewReply{}
	if m := reviewRef.FindStringSubmatch(body); m != nil {
		d.Code, body = m[1], m[2]
	}
	switch body {
	case "暂不改", "暂不处理", "先不改", "先不提 PR":
		d.Action = "hold"
		return &d
	case "接受风险", "接受风险，暂不修改":
		d.Action = "accept"
		return &d
	case "照建议改", "按评审意见改", "按你的建议修", "按照评审结果修复", "按评审修", "按评审修改", "按建议修", "按评审结果修复":
		d.Action, d.Text = "revise", body
		return &d
	}
	for _, prefix := range []string{"我的改法：", "我的改法:", "按我的方案：", "修复决定："} {
		if v, ok := strings.CutPrefix(body, prefix); ok && strings.TrimSpace(v) != "" {
			d.Action, d.Text = "revise", strings.TrimSpace(v)
			return &d
		}
	}
	if m := prRequest.FindStringSubmatch(body); m != nil && externalissue.ValidBranch(m[2]) && !strings.HasSuffix(m[2], "吗") {
		d.Action, d.Target = "request_pr", m[2]
		if m[1] != "" {
			d.Action = "accept_pr"
		}
		return &d
	}
	return nil
}

func quotedRevision(text string) bool {
	if strings.ContainsAny(text, "?？") || strings.HasSuffix(text, "吗") || strings.HasPrefix(text, "如果") || strings.Contains(text, "合并") || strings.Contains(strings.ToUpper(text), "PR") {
		return false
	}
	for _, verb := range []string{"只改", "只修", "改为", "改成", "请改", "修复第", "按这个方案", "保留", "别动", "替换为", "删除", "增加校验"} {
		if strings.Contains(text, verb) {
			return true
		}
	}
	return false
}
