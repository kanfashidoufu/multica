package lark

import (
	"encoding/json"
	"net/url"
	"strings"
)

// ExpertTopicCard is the stable cover of a proactive task discussion. Live
// status and results belong in replies, not on a cover that is sent only once.
func ExpertTopicCard(identifier, title string, metadata []byte, issueURL string) SendMarkdownCardParams {
	var bug struct {
		ID      json.Number `json:"bug_id"`
		Version string      `json:"bug_version_name"`
		Demand  string      `json:"bug_demand_name"`
		Module  string      `json:"bug_module_name"`
	}
	_ = json.Unmarshal(metadata, &bug)
	problem := strings.TrimSpace(title)
	var facts []string
	if n, err := bug.ID.Int64(); err == nil && n > 0 {
		label := "Bug#" + bug.ID.String()
		problem = strings.TrimPrefix(problem, "【"+label+"】")
		facts = append(facts, "Bug #"+bug.ID.String())
	}
	if version := strings.TrimSpace(bug.Version); version != "" {
		problem = strings.TrimPrefix(problem, "【"+version+"】")
		if bug.Demand != "" {
			version = strings.TrimSuffix(version, "_"+bug.Demand)
		}
		facts = append(facts, "版本 "+expertHeaderText.Replace(topicSnippet(version, 80)))
	}
	caption := strings.TrimSpace(bug.Demand)
	if caption == "" {
		caption = strings.TrimSpace(bug.Module)
	}
	if caption == "" {
		caption = "任务讨论"
	}
	header := identifier + " · " + topicSnippet(caption, 48)
	parts := []string{}
	if len(facts) != 0 {
		parts = append(parts, strings.Join(facts, "　｜　"))
	}
	if problem = topicSnippet(problem, 180); problem != "" {
		parts = append(parts, "**问题：** "+expertHeaderText.Replace(problem))
	}
	footer := "关于这张任务，请在本话题回复。"
	if u, err := url.Parse(issueURL); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil {
		href := strings.NewReplacer("(", "%28", ")", "%29").Replace(u.String())
		footer = "[查看任务详情](" + href + ") · " + footer
	}
	parts = append(parts, footer)
	return SendMarkdownCardParams{Header: header, Markdown: strings.Join(parts, "\n\n"), Summary: header}
}

func topicSnippet(value string, limit int) string {
	runes := []rune(strings.Join(strings.Fields(value), " "))
	if len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}
	return string(runes)
}
