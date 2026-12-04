package externalissue

import "testing"

func TestFeishuBranchEvidence(t *testing.T) {
	const a, b = "feature/两期整合", "feature/验收"
	e := FeishuBranchEvidence{UserText: "两期一起上的那个，能沿用吗？"}
	if !e.supports(a, []string{a, b}) || e.supports("invented", []string{a, b}) {
		t.Fatal("a semantic choice must select a real candidate")
	}
	e.UserText = "用 `feature/两期整合`，后面再测"
	if !e.supports(a, nil) || e.supports("两期整合", nil) {
		t.Fatal("an undiscovered ref requires its exact visible name")
	}
	e.IssueKey = "QTB-42"
	e.UserText = "QTB-420 这张"
	if e.AllowsIssue("QTB", true) {
		t.Fatal("cross-issue interpretation")
	}
}
