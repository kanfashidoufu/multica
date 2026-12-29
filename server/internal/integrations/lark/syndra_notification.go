package lark

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
)

const expertReportLimit = 1800

var (
	expertMemberLink = regexp.MustCompile(`\[(@[^\[\]\n]+)\]\(mention://member/[0-9a-fA-F-]+\)`)
	expertBranchMark = regexp.MustCompile(`\[syndra-branch:[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}\]`)
	reportParser     = goldmark.New(goldmark.WithExtensions(extension.Table)).Parser()
	expertHeaderText = strings.NewReplacer(`\`, `\\`, "`", "\\`", "*", `\*`, "_", `\_`, "[", `\[`, "]", `\]`, "&", "&amp;", "<", "&lt;", ">", "&gt;")
)

// FormatExpertNotification decides on the comment body alone. The inbox header
// and the automatic issue link must not promote a short receipt to a card.
func FormatExpertNotification(header, body, issueURL string) (string, bool) {
	body = sanitizeExpertBody(body)
	rich := containsMarkdown(body)
	if rich {
		header = expertHeaderText.Replace(header)
	}
	preview, omitted := expertReportPreview(body)
	parts := []string{header}
	if preview != "" {
		parts = append(parts, preview)
	}
	if omitted {
		parts = append(parts, "正文较长，请到原任务查看完整结果。")
	}
	if issueURL != "" {
		if rich {
			parts = append(parts, "[查看完整结果]("+issueURL+")")
		} else {
			parts = append(parts, issueURL)
		}
	}
	if rich {
		return strings.Join(parts, "\n\n"), true
	}
	return strings.Join(parts, "\n"), false
}

// FormatExpertReply formats a direct agent reply inside a Bug Feishu topic
// without legacy inbox notification headers. The body alone chooses between a
// Markdown card and a plain text bubble.
func FormatExpertReply(body, issueURL string) (string, bool) {
	body = sanitizeExpertBody(body)
	rich := containsMarkdown(body)
	preview, omitted := expertReportPreview(body)
	var parts []string
	if preview != "" {
		parts = append(parts, preview)
	}
	if omitted {
		parts = append(parts, "正文较长，请到原任务查看完整结果。")
		if issueURL != "" {
			if rich {
				parts = append(parts, "[查看完整结果]("+issueURL+")")
			} else {
				parts = append(parts, issueURL)
			}
		}
	}
	if len(parts) == 0 && issueURL != "" {
		return "任务已处理完成，请查看详情：\n" + issueURL, false
	}
	if rich {
		return strings.Join(parts, "\n\n"), true
	}
	return strings.Join(parts, "\n"), false
}

func sanitizeExpertBody(body string) string {
	return strings.TrimSpace(expertBranchMark.ReplaceAllString(expertMemberLink.ReplaceAllString(body, "$1"), ""))
}

func expertReportPreview(body string) (string, bool) {
	limit := 0
	for range expertReportLimit {
		_, size := utf8.DecodeRuneInString(body[limit:])
		limit += size
		if limit == len(body) {
			return body, false
		}
	}
	// Cut before a top-level block, never halfway through a paragraph, list,
	// table or fenced code block. A single oversized block is linked instead.
	end := 0
	doc := reportParser.Parse(text.NewReader([]byte(body)))
	for n := doc.FirstChild(); n != nil; n = n.NextSibling() {
		pos := n.Pos()
		if pos > limit {
			// Trailing paragraph separators don't count against the preview.
			if len(strings.TrimRightFunc(body[:pos], unicode.IsSpace)) <= limit {
				end = pos
			}
			break
		}
		if pos > end {
			end = pos
		}
	}
	return strings.TrimSpace(body[:end]), true
}
