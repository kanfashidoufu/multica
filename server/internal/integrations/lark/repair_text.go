package lark

import "strings"

// RepairRequestText uses the message read back with this installation's own
// credentials. The REST API returns installation-scoped open IDs for mentions.
func RepairRequestText(m LarkMessage, botOpen string) string {
	mentions := make([]larkMention, 0, len(m.Mentions))
	for _, item := range m.Mentions {
		v := larkMention{Key: item.Key, Name: item.Name}
		v.ID.OpenID = item.ID
		mentions = append(mentions, v)
	}
	if m.MessageType == "text" {
		t, ok := OwnSelectionText(m.MessageType, m.Content)
		if !ok {
			return ""
		}
		return strings.TrimSpace(resolveMentions(t, mentions, botOpen, ""))
	}
	if m.MessageType != "post" {
		return ""
	}
	doc, e := decodePostContent(m.Content)
	if e != nil {
		return ""
	}
	names := map[string]string{}
	for _, mention := range m.Mentions {
		label := "@成员"
		if botOpen != "" && mention.ID == botOpen {
			label = ""
		} else if mention.Name != "" {
			label = "@" + mention.Name
		}
		names[mention.Key], names[mention.ID] = label, label
	}
	parts := []string{doc.Title}
	for _, line := range doc.Content {
		var paragraph strings.Builder
		for _, s := range line {
			switch s.Tag {
			case "text", "a":
				paragraph.WriteString(s.Text)
			case "at":
				if label, known := names[s.UserID]; known {
					paragraph.WriteString(label)
				} else {
					paragraph.WriteString("@成员")
				}
			default:
				// Never read instructions from an attachment, code or quoted span.
				paragraph.WriteByte(' ')
			}
		}
		parts = append(parts, paragraph.String())
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}
