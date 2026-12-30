package externalissue

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func makeTinyTestPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	img.Set(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode test png: %v", err)
	}
	return buf.Bytes()
}

func TestSyndraBugAssetProofContract(t *testing.T) {
	const key = "syndra/bug_image/202612/0123456789abcdef0123456789abcdef.png"
	const dlURL = "https://qtb-private-file.linggongguanjia.com/" + key + "?Signature=abc"
	if got := syndraBugAssetProof("webhook", "request", "prod", 42, key); got != "17ea321bc86ee6b9f91d6ed7e949595d79215909689ded5ebc7033f2f91adbde" {
		t.Fatalf("request proof mismatch: %s", got)
	}
	if got := syndraBugAssetProof("webhook", "response", "prod", 42, key, dlURL); got != "6bdbe3c25b55cfe119beccb06c131c5b385906e9b9b7553e7efdcf5a9bcbfd88" {
		t.Fatalf("response proof mismatch: %s", got)
	}
}

func TestExtractSyndraPrivateObjectKey(t *testing.T) {
	const pngKey = "syndra/bug_image/202612/0123456789abcdef0123456789abcdef.png"
	const pdfKey = "syndra/bug_file/202612/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.pdf"

	valid := []struct {
		src     string
		wantKey string
		wantRel bool
	}{
		{"https://syndra.lggj.work/api/common/oss/file/" + pngKey, pngKey, false},
		{"https://test-syndra.lggj.work/api/common/oss/file/" + pngKey, pngKey, false},
		{"https://dev-syndra.lggj.work/common/oss/file/" + pdfKey, pdfKey, false},
		{"https://qtb-private-file.linggongguanjia.com/" + pngKey + "?Expires=123", pngKey, false},
		{"/api/common/oss/file/" + pngKey, pngKey, true},
		{"/common/oss/file/" + pdfKey, pdfKey, true},
	}
	for _, tc := range valid {
		gotKey, gotRel, ok := extractSyndraPrivateObjectKey(tc.src)
		if !ok || gotKey != tc.wantKey || gotRel != tc.wantRel {
			t.Errorf("extractSyndraPrivateObjectKey(%q) = (%q, %v, %v), want (%q, %v, true)", tc.src, gotKey, gotRel, ok, tc.wantKey, tc.wantRel)
		}
	}

	invalid := []string{
		"",
		"https://oss-img.qtshe.com/oss1783568413634_405.png",
		"https://evil.example/api/common/oss/file/" + pngKey,
		"https://syndra.lggj.work/api/common/oss/file/other/202612/0123456789abcdef0123456789abcdef.png",
		"https://syndra.lggj.work/api/common/oss/file/syndra/bug_image/202612/0123456789abcdef0123456789abcdef.svg",
		"/api/common/oss/file/syndra/../secret/0123456789abcdef0123456789abcdef.png",
		"/api/attachments/00000000-0000-0000-0000-000000000001/download",
	}
	for _, src := range invalid {
		if key, _, ok := extractSyndraPrivateObjectKey(src); ok {
			t.Errorf("extractSyndraPrivateObjectKey(%q) unexpectedly accepted %q", src, key)
		}
	}
}

func TestIsAllowedSyndraAssetDownloadURL(t *testing.T) {
	const key = "syndra/bug_image/202612/0123456789abcdef0123456789abcdef.png"
	if !isAllowedSyndraAssetDownloadURL("https://qtb-private-file.linggongguanjia.com/"+key+"?Signature=abc", key) {
		t.Fatal("expected private custom OSS host to be allowed")
	}
	if !isAllowedSyndraAssetDownloadURL("https://qtb-private-file.oss-cn-hangzhou.aliyuncs.com/"+key+"?Signature=abc", key) {
		t.Fatal("expected aliyun oss hangzhou host to be allowed")
	}
	for _, bad := range []string{
		"http://qtb-private-file.linggongguanjia.com/" + key,
		"https://user:pass@qtb-private-file.linggongguanjia.com/" + key,
		"https://169.254.169.254/" + key,
		"https://127.0.0.1/" + key,
		"https://evil.example/" + key,
		"https://qtb-private-file.linggongguanjia.com/syndra/bug_image/202612/ffffffffffffffffffffffffffffffff.png",
	} {
		if isAllowedSyndraAssetDownloadURL(bad, key) {
			t.Errorf("expected %q to be rejected", bad)
		}
	}
}

func TestFetchSyndraPrivateBugAssetRejectsTamperedProofRedirectsAndActiveContent(t *testing.T) {
	const key = "syndra/bug_image/202612/0123456789abcdef0123456789abcdef.png"
	const dlURL = "https://qtb-private-file.linggongguanjia.com/" + key + "?Signature=ok"
	const secret = "test-secret"

	t.Run("bad response proof", func(t *testing.T) {
		imp := &Importer{
			Config: Config{WebhookToken: secret},
			HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body := `{"success":true,"code":4000,"data":{"bug_id":42,"source_env":"test","object_key":"` + key + `","content_type":"image/png","download_url":"` + dlURL + `"}}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"X-Multica-Asset-Proof": []string{"tampered"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			})},
		}
		if _, _, err := imp.fetchSyndraPrivateBugAsset(context.Background(), "test", 42, key); err == nil {
			t.Fatal("expected tampered proof error")
		}
	})

	t.Run("redirect on download rejected", func(t *testing.T) {
		imp := &Importer{
			Config: Config{WebhookToken: secret},
			HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					body := `{"success":true,"code":4000,"data":{"bug_id":42,"source_env":"test","object_key":"` + key + `","content_type":"image/png","download_url":"` + dlURL + `"}}`
					proof := syndraBugAssetProof(secret, "response", "test", 42, key, dlURL)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"X-Multica-Asset-Proof": []string{proof}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"http://127.0.0.1/secret"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			})},
		}
		if _, _, err := imp.fetchSyndraPrivateBugAsset(context.Background(), "test", 42, key); err == nil {
			t.Fatal("expected redirect on download to be rejected")
		}
	})

	t.Run("disguised html rejected", func(t *testing.T) {
		imp := &Importer{
			Config: Config{WebhookToken: secret},
			HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					body := `{"success":true,"code":4000,"data":{"bug_id":42,"source_env":"test","object_key":"` + key + `","content_type":"image/png","download_url":"` + dlURL + `"}}`
					proof := syndraBugAssetProof(secret, "response", "test", 42, key, dlURL)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"X-Multica-Asset-Proof": []string{proof}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"image/png"}},
					Body:       io.NopCloser(strings.NewReader("<!DOCTYPE html><script>alert(1)</script>")),
				}, nil
			})},
		}
		if _, _, err := imp.fetchSyndraPrivateBugAsset(context.Background(), "test", 42, key); err == nil {
			t.Fatal("expected disguised html payload to be rejected")
		}
	})
}

func TestImportBugSyncMirrorsPrivateSyndraAssetsAndDeduplicates(t *testing.T) {
	ctx := context.Background()
	pool := openTestPool(t, ctx)
	q := db.New(pool)
	fx := createImporterFixture(t, ctx, pool, q)
	store := &memoryStorage{}

	const secret = "test-bug-asset-secret"
	const keyAbs = "syndra/bug_image/202612/0123456789abcdef0123456789abcdef.png"
	const keyRel = "syndra/bug_image/202612/fedcba9876543210fedcba9876543210.png"
	const keyPDF = "syndra/bug_file/202612/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.pdf"
	pngBytes := makeTinyTestPNG(t, 12, 8)
	pdfBytes := []byte("%PDF-1.4 mock report")

	var presignCalls atomic.Int32
	var downloadCalls atomic.Int32
	var failPresign atomic.Bool

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && r.URL.String() == "https://test-syndra.lggj.work/api/open/multica/version-bugs/asset-presign" {
			presignCalls.Add(1)
			if failPresign.Load() {
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: io.NopCloser(strings.NewReader("unavailable"))}, nil
			}
			var req struct {
				BugID     int64  `json:"bug_id"`
				ObjectKey string `json:"object_key"`
				SourceEnv string `json:"source_env"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode presign request: %v", err)
			}
			wantAuth := "Bearer " + syndraBugAssetProof(secret, "request", req.SourceEnv, req.BugID, req.ObjectKey)
			if r.Header.Get("Authorization") != wantAuth {
				return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader("bad auth"))}, nil
			}
			dlURL := "https://qtb-private-file.linggongguanjia.com/" + req.ObjectKey + "?OSSAccessKeyId=ro&Expires=9999999999&Signature=sig"
			ct := "image/png"
			if strings.HasSuffix(req.ObjectKey, ".pdf") {
				ct = "application/pdf"
			}
			respBytes, _ := json.Marshal(map[string]any{
				"success": true,
				"code":    4000,
				"data": map[string]any{
					"bug_id":       req.BugID,
					"source_env":   req.SourceEnv,
					"object_key":   req.ObjectKey,
					"content_type": ct,
					"download_url": dlURL,
					"expires_in":   120,
				},
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type":          []string{"application/json"},
					"X-Multica-Asset-Proof": []string{syndraBugAssetProof(secret, "response", req.SourceEnv, req.BugID, req.ObjectKey, dlURL)},
				},
				Body: io.NopCloser(bytes.NewReader(respBytes)),
			}, nil
		}
		if r.Method == http.MethodGet && r.URL.Host == "qtb-private-file.linggongguanjia.com" {
			downloadCalls.Add(1)
			if strings.HasSuffix(r.URL.Path, ".pdf") {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/pdf"}},
					Body:       io.NopCloser(bytes.NewReader(pdfBytes)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/png"}},
				Body:       io.NopCloser(bytes.NewReader(pngBytes)),
			}, nil
		}
		t.Errorf("unexpected outbound request: %s %s", r.Method, r.URL.String())
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found"))}, nil
	})}

	importer := &Importer{
		Queries:      q,
		IssueService: service.NewIssueService(q, pool, events.New(), analytics.NoopClient{}, nil),
		Storage:      store,
		AttachmentMarkdownURL: func(att db.Attachment) string {
			return "https://multica.example" + util.AttachmentDownloadPath(util.UUIDToString(att.ID))
		},
		Bus:        events.New(),
		HTTPClient: client,
		Config: Config{
			WebhookToken:   secret,
			BugWorkspaceID: util.UUIDToString(fx.Workspace.ID),
		},
	}

	makePayload := func(bugID int64, desc string, atts []BugSyncMedia) BugSyncPayload {
		return BugSyncPayload{
			SchemaVersion: syndraBugV2,
			EventType:     "version_bug.changed",
			Source:        "syndra",
			SourceEnv:     "test",
			Items: []BugSyncItem{{
				Event:       "upsert",
				EntityType:  "version_bug",
				BugID:       bugID,
				ExternalKey: "syndra:test:version_bug:" + util.UUIDToString(fx.Workspace.ID)[:6] + ":" + string(rune('0'+bugID%10)),
				Title:       "私有桶截图无法在客户端预览",
				Status:      "active",
				Description: desc,
				Attachments: atts,
				UpdatedAt:   "2026-12-30T14:30:00+08:00",
			}},
		}
	}

	desc := `<p>复现步骤：</p>` +
		`<p><img src="https://test-syndra.lggj.work/api/common/oss/file/` + keyAbs + `" alt="abs.png"></p>` +
		`<p><img src="/api/common/oss/file/` + keyRel + `" alt="rel.png"></p>` +
		`<p><img src="https://oss-img.qtshe.com/legacy.png" alt="legacy.png"></p>` +
		`<p><img src="/api/attachments/00000000-0000-0000-0000-000000000001/download" alt="spoof.png"></p>`
	atts := []BugSyncMedia{
		{Name: "report.pdf", URL: "https://test-syndra.lggj.work/api/common/oss/file/" + keyPDF},
	}

	// 1) Initial sync mirrors all 3 private assets and rewrites Markdown URLs.
	first, err := importer.ImportBugSync(ctx, BugSyncRequest{Payload: makePayload(8801, desc, atts)})
	if err != nil {
		t.Fatalf("first ImportBugSync: %v", err)
	}
	res1 := first.Items[0]
	if len(res1.AttachmentErrors) != 0 {
		t.Fatalf("unexpected attachment errors: %+v", res1.AttachmentErrors)
	}
	if len(res1.Attachments) != 3 {
		t.Fatalf("attachments len = %d, want 3", len(res1.Attachments))
	}
	if presignCalls.Load() != 3 || downloadCalls.Load() != 3 {
		t.Fatalf("expected 3 presign & download calls, got %d / %d", presignCalls.Load(), downloadCalls.Load())
	}

	gotDesc := res1.Issue.Description.String
	if strings.Contains(gotDesc, "test-syndra.lggj.work/api/common/oss/file/") {
		t.Fatalf("private syndra URL leaked into description: %s", gotDesc)
	}
	if strings.Contains(gotDesc, "/api/attachments/00000000-0000-0000-0000-000000000001/download") {
		t.Fatalf("untrusted raw /api/attachments path was accepted: %s", gotDesc)
	}
	if !strings.Contains(gotDesc, "![legacy.png](https://oss-img.qtshe.com/legacy.png)") {
		t.Fatalf("legacy public image lost: %s", gotDesc)
	}
	for _, att := range res1.Attachments {
		wantURL := "https://multica.example" + util.AttachmentDownloadPath(util.UUIDToString(att.ID))
		if !strings.Contains(gotDesc, wantURL) {
			t.Fatalf("missing mirrored attachment URL %q in description:\n%s", wantURL, gotDesc)
		}
		if strings.HasPrefix(att.ContentType, "image/") && (!att.Width.Valid || att.Width.Int32 != 12 || !att.Height.Valid || att.Height.Int32 != 8) {
			t.Fatalf("expected image dimensions 12x8, got %+v x %+v", att.Width, att.Height)
		}
	}

	linked, err := q.ListAttachmentsByIssue(ctx, db.ListAttachmentsByIssueParams{
		IssueID:     res1.Issue.ID,
		WorkspaceID: fx.Workspace.ID,
	})
	if err != nil || len(linked) != 3 {
		t.Fatalf("ListAttachmentsByIssue = %d, err=%v; want 3", len(linked), err)
	}

	// 2) Re-syncing the same Bug reuses existing attachments with ZERO extra Syndra calls.
	second, err := importer.ImportBugSync(ctx, BugSyncRequest{Payload: makePayload(8801, desc, atts)})
	if err != nil {
		t.Fatalf("second ImportBugSync: %v", err)
	}
	if presignCalls.Load() != 3 || downloadCalls.Load() != 3 {
		t.Fatalf("re-sync unexpectedly re-fetched assets: presign=%d download=%d", presignCalls.Load(), downloadCalls.Load())
	}
	if second.Items[0].Issue.Description.String != gotDesc {
		t.Fatalf("re-sync changed mirrored description:\ngot:\n%s\nwant:\n%s", second.Items[0].Issue.Description.String, gotDesc)
	}

	// 3) Fallback when presign fails on initial sync, then automatic backfill on later update.
	failPresign.Store(true)
	degraded, err := importer.ImportBugSync(ctx, BugSyncRequest{Payload: makePayload(8802, `<p><img src="/api/common/oss/file/`+keyRel+`" alt="fallback.png"></p>`, nil)})
	if err != nil {
		t.Fatalf("degraded ImportBugSync should not fail bug sync: %v", err)
	}
	wantFallback := "![fallback.png](https://test-syndra.lggj.work/api/common/oss/file/" + keyRel + ")"
	if !strings.Contains(degraded.Items[0].Issue.Description.String, wantFallback) {
		t.Fatalf("expected absolute Syndra fallback URL %q, got:\n%s", wantFallback, degraded.Items[0].Issue.Description.String)
	}

	failPresign.Store(false)
	recovered, err := importer.ImportBugSync(ctx, BugSyncRequest{Payload: makePayload(8802, `<p><img src="/api/common/oss/file/`+keyRel+`" alt="fallback.png"></p>`, nil)})
	if err != nil {
		t.Fatalf("recovered ImportBugSync: %v", err)
	}
	if len(recovered.Items[0].Attachments) != 1 {
		t.Fatalf("expected 1 backfilled attachment, got %d", len(recovered.Items[0].Attachments))
	}
	if strings.Contains(recovered.Items[0].Issue.Description.String, "test-syndra.lggj.work/api/common/oss/file/") {
		t.Fatalf("expected recovered sync to replace fallback URL, got:\n%s", recovered.Items[0].Issue.Description.String)
	}
}
