package externalissue

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5/pgtype"
)

// FeishuBranchEvidence grounds an expert interpretation in the bound member's current DM.
type FeishuBranchEvidence struct {
	// UserText and PriorOffer are read from Feishu using the frozen task delivery, not supplied by the agent.
	UserText, PriorOffer, IssueKey, Scope string
	SourceTaskID                          pgtype.UUID
}

func (e FeishuBranchEvidence) AllowsIssue(prefix string, unique bool) bool {
	ref := regexp.MustCompile(`\b` + regexp.QuoteMeta(prefix) + `-[0-9]+\b`)
	if refs := ref.FindAllString(e.UserText, -1); len(refs) > 0 {
		return slices.Contains(refs, e.IssueKey)
	}
	if unique {
		return true
	}
	refs := ref.FindAllString(e.PriorOffer, -1)
	return len(refs) > 0 && !slices.ContainsFunc(refs, func(id string) bool { return id != e.IssueKey })
}

// A supplied ref is data, not natural-language consent. Discovered candidates
// can be selected semantically; any other branch (such as master or hotfix/*)
// must appear as a complete ref in the verified human message.
func (e FeishuBranchEvidence) SupportsBranch(branch string, candidates []string) bool {
	return e.supports(branch, candidates)
}

func (e FeishuBranchEvidence) supports(branch string, candidates []string) bool {
	if len(candidates) > 0 && slices.Contains(candidates, branch) {
		return true
	}
	clean := strings.ReplaceAll(e.UserText, `\_`, "_")
	return slices.Contains(strings.FieldsFunc(clean, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("，。；：“”「」（）`\"<>'[],()：:", r)
	}), branch)
}
