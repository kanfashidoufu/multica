package externalissue

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	htmlstd "html"
	"io"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/imagemetadata"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

var (
	// Matches Syndra's private OSS key policy in qtb-syndra
	// (`service/common_method/syndra_oss_upload_service.py`).
	syndraPrivateObjectKeyRE = regexp.MustCompile(`^syndra/(?:(?:bug_image|bug_video|bug_file|case_image)/)?(20\d{4})/([0-9a-f]{32})\.([a-z0-9]{1,10})$`)
	// Stable UUIDv5 namespace for deduplicating mirrored Syndra Bug assets
	// per (workspace_id, issue_origin_id, object_key).
	syndraBugAssetNamespace = uuid.MustParse("c3e7d21f-4b88-4c5a-9b63-6e2b7a91c402")
)

var trustedSyndraAssetHosts = map[string]bool{
	"syndra.lggj.work":                     true,
	"pre-syndra.lggj.work":                 true,
	"test-syndra.lggj.work":                true,
	"dev-syndra.lggj.work":                 true,
	"pre-api.qingx.cn":                     true,
	"qtb-private-file.linggongguanjia.com": true,
	"qtb-private-file.qtshe.com":           true,
}

var forbiddenMirroredAssetExtensions = map[string]bool{
	"html": true, "htm": true, "xhtml": true, "shtml": true,
	"svg": true, "svgz": true, "xml": true, "xsl": true, "xslt": true,
	"js": true, "mjs": true, "cjs": true, "css": true,
}

var forbiddenMirroredContentTypes = map[string]bool{
	"text/html":                true,
	"application/xhtml+xml":    true,
	"image/svg+xml":            true,
	"text/xml":                 true,
	"application/xml":          true,
	"text/javascript":          true,
	"application/javascript":   true,
	"application/x-javascript": true,
}

type bugAssetMirrorResult struct {
	Description       string
	Attachments       []db.Attachment
	LinkAttachmentIDs []pgtype.UUID
	CreatedByMeIDs    []pgtype.UUID
	Errors            []AttachmentError
}

func syndraBugAssetURL(env string) string {
	return syndraBugEndpoint(env, "asset-presign")
}

func syndraWebOrigin(env string) string {
	switch strings.TrimSpace(env) {
	case "prod":
		return "https://syndra.lggj.work"
	case "test":
		return "https://test-syndra.lggj.work"
	case "dev":
		return "https://dev-syndra.lggj.work"
	case "pre":
		return "https://pre-syndra.lggj.work"
	default:
		return ""
	}
}

// syndraBugAssetProof signs and verifies S2S bug-asset presign exchanges with
// qtb-syndra (`service/open/multica_sync_auth.py:bug_asset_proof`).
func syndraBugAssetProof(secret, direction, env string, bugID int64, objectKey string, extra ...string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fields := []string{"multica:syndra:bug-asset:v1", direction, env, strconv.FormatInt(bugID, 10), objectKey}
	mac.Write([]byte(strings.Join(append(fields, extra...), "\x00")))
	return hex.EncodeToString(mac.Sum(nil))
}

func syndraBugAssetAttachmentID(workspaceID, originID pgtype.UUID, objectKey string) uuid.UUID {
	return uuid.NewSHA1(
		syndraBugAssetNamespace,
		[]byte(util.UUIDToString(workspaceID)+"\x00"+util.UUIDToString(originID)+"\x00"+objectKey),
	)
}

func normalizeSyndraPrivateObjectKey(raw string) (string, bool) {
	key := strings.TrimLeft(strings.TrimSpace(raw), "/")
	if key == "" || strings.Contains(key, "..") || strings.Contains(key, "//") || strings.ContainsAny(key, "\r\n\x00\\") {
		return "", false
	}
	m := syndraPrivateObjectKeyRE.FindStringSubmatch(key)
	if m == nil {
		return "", false
	}
	if forbiddenMirroredAssetExtensions[strings.ToLower(m[3])] {
		return "", false
	}
	return key, true
}

func extractSyndraObjectKeyFromPath(rawPath string, allowBarePrefix bool) (string, bool) {
	cleaned := strings.TrimSpace(rawPath)
	for _, prefix := range []string{"/api/common/oss/file/", "/common/oss/file/"} {
		if strings.HasPrefix(cleaned, prefix) {
			return normalizeSyndraPrivateObjectKey(strings.TrimPrefix(cleaned, prefix))
		}
	}
	if allowBarePrefix {
		return normalizeSyndraPrivateObjectKey(cleaned)
	}
	return "", false
}

// extractSyndraPrivateObjectKey recognizes Syndra private-bucket asset URLs
// (both absolute trusted-host URLs and relative `/api/common/oss/file/syndra/...`
// paths emitted by Syndra's authenticated upload relay).
func extractSyndraPrivateObjectKey(rawSrc string) (objectKey string, isRelative bool, ok bool) {
	src := strings.TrimSpace(htmlstd.UnescapeString(rawSrc))
	if src == "" {
		return "", false, false
	}
	if strings.HasPrefix(src, "/") && !strings.HasPrefix(src, "//") {
		if u, err := url.Parse(src); err == nil {
			if key, matched := extractSyndraObjectKeyFromPath(u.Path, false); matched {
				return key, true, true
			}
		}
		return "", false, false
	}
	parseTarget := src
	if strings.HasPrefix(parseTarget, "//") {
		parseTarget = "https:" + parseTarget
	}
	u, err := url.Parse(parseTarget)
	if err != nil {
		return "", false, false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false, false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if !trustedSyndraAssetHosts[host] {
		return "", false, false
	}
	allowBare := host == "qtb-private-file.linggongguanjia.com" || host == "qtb-private-file.qtshe.com"
	key, matched := extractSyndraObjectKeyFromPath(u.Path, allowBare)
	return key, false, matched
}

func syndraAssetFallbackURL(rawSrc, env, objectKey string, isRelative bool) string {
	if !isRelative {
		return strings.TrimSpace(htmlstd.UnescapeString(rawSrc))
	}
	origin := syndraWebOrigin(env)
	if origin == "" {
		return ""
	}
	return origin + "/api/common/oss/file/" + objectKey
}

func isAllowedSyndraAssetDownloadURL(rawURL, objectKey string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return false
	}
	hostAllowed := trustedSyndraAssetHosts[host] ||
		strings.HasSuffix(host, ".oss-cn-hangzhou.aliyuncs.com") ||
		strings.HasSuffix(host, ".oss-cn-hangzhou-internal.aliyuncs.com")
	if !hostAllowed {
		return false
	}
	cleanPath := strings.TrimLeft(u.Path, "/")
	return cleanPath == objectKey || strings.HasSuffix(cleanPath, "/"+objectKey)
}

func isForbiddenMirroredContentType(contentType string) bool {
	mimeType := strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	return forbiddenMirroredContentTypes[mimeType]
}

func isStaleBugSyncSnapshot(existing db.Issue, metadata map[string]any) bool {
	next, ok := metadata["bug_updated_at"].(string)
	if !ok || strings.TrimSpace(next) == "" {
		return false
	}
	var last struct {
		UpdatedAt string `json:"bug_updated_at"`
	}
	if json.Unmarshal(existing.Metadata, &last) != nil || strings.TrimSpace(last.UpdatedAt) == "" {
		return false
	}
	before, e1 := time.Parse(time.RFC3339Nano, last.UpdatedAt)
	after, e2 := time.Parse(time.RFC3339Nano, next)
	return e1 == nil && e2 == nil && after.Before(before)
}

func bugSyncMediaItems(item BugSyncItem) []BugSyncMedia {
	var out []BugSyncMedia
	if len(item.Attachments) > 0 {
		out = append(out, item.Attachments...)
	} else if len(item.BugDetail.Attachments) > 0 {
		out = append(out, item.BugDetail.Attachments...)
	}
	if len(item.Videos) > 0 {
		out = append(out, item.Videos...)
	} else if len(item.BugDetail.Videos) > 0 {
		out = append(out, item.BugDetail.Videos...)
	}
	return out
}

func (i *Importer) attachmentMarkdownURL(att db.Attachment) string {
	if i.AttachmentMarkdownURL != nil {
		if u := strings.TrimSpace(i.AttachmentMarkdownURL(att)); u != "" {
			return u
		}
	}
	return util.AttachmentDownloadPath(util.UUIDToString(att.ID))
}

func (i *Importer) syndraHTTPClient(timeout time.Duration) *http.Client {
	client := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if i.HTTPClient != nil {
		client.Transport = i.HTTPClient.Transport
	}
	return client
}

func (i *Importer) fetchSyndraPrivateBugAsset(ctx context.Context, env string, bugID int64, objectKey string) ([]byte, string, error) {
	endpoint := syndraBugAssetURL(env)
	secret := strings.TrimSpace(i.Config.WebhookToken)
	if endpoint == "" || secret == "" || bugID <= 0 {
		return nil, "", errors.New("Syndra bug asset presign is not configured")
	}

	reqBody, err := json.Marshal(map[string]any{
		"bug_id":     bugID,
		"object_key": objectKey,
		"source_env": env,
	})
	if err != nil {
		return nil, "", err
	}

	cfg := i.Config.withDefaults()
	presignCtx, presignCancel := context.WithTimeout(ctx, 8*time.Second)
	defer presignCancel()

	presignReq, err := http.NewRequestWithContext(presignCtx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil, "", err
	}
	presignReq.Header.Set("Content-Type", "application/json")
	presignReq.Header.Set("Authorization", "Bearer "+syndraBugAssetProof(secret, "request", env, bugID, objectKey))

	presignResp, err := i.syndraHTTPClient(8 * time.Second).Do(presignReq)
	if err != nil {
		return nil, "", fmt.Errorf("Syndra asset presign request failed: %w", err)
	}
	defer presignResp.Body.Close()

	var reply struct {
		Success bool `json:"success"`
		Code    int  `json:"code"`
		Data    *struct {
			BugID       int64  `json:"bug_id"`
			SourceEnv   string `json:"source_env"`
			ObjectKey   string `json:"object_key"`
			ContentType string `json:"content_type"`
			DownloadURL string `json:"download_url"`
		} `json:"data"`
	}
	if presignResp.StatusCode != http.StatusOK ||
		json.NewDecoder(io.LimitReader(presignResp.Body, 1<<16)).Decode(&reply) != nil ||
		!reply.Success || reply.Code != 4000 || reply.Data == nil {
		return nil, "", fmt.Errorf("Syndra asset presign rejected (HTTP %d)", presignResp.StatusCode)
	}
	if reply.Data.BugID != bugID || reply.Data.SourceEnv != env || reply.Data.ObjectKey != objectKey ||
		!isAllowedSyndraAssetDownloadURL(reply.Data.DownloadURL, objectKey) {
		return nil, "", errors.New("Syndra asset presign response failed validation")
	}
	wantProof := syndraBugAssetProof(secret, "response", env, bugID, objectKey, reply.Data.DownloadURL)
	if !hmac.Equal([]byte(presignResp.Header.Get("X-Multica-Asset-Proof")), []byte(wantProof)) {
		return nil, "", errors.New("unverified Syndra asset presign response")
	}

	dlCtx, dlCancel := context.WithTimeout(ctx, cfg.AttachmentDownloadTimeout)
	defer dlCancel()

	dlReq, err := http.NewRequestWithContext(dlCtx, http.MethodGet, reply.Data.DownloadURL, nil)
	if err != nil {
		return nil, "", err
	}
	dlResp, err := i.syndraHTTPClient(cfg.AttachmentDownloadTimeout).Do(dlReq)
	if err != nil {
		return nil, "", fmt.Errorf("Syndra asset download failed: %w", err)
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode < 200 || dlResp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("Syndra asset download returned HTTP %d", dlResp.StatusCode)
	}

	limit := cfg.AttachmentMaxBytes + 1
	body, err := io.ReadAll(io.LimitReader(dlResp.Body, limit))
	if err != nil {
		return nil, "", err
	}
	if int64(len(body)) >= limit {
		return nil, "", fmt.Errorf("Syndra asset exceeds %d bytes", limit-1)
	}
	if len(body) == 0 {
		return nil, "", errors.New("Syndra asset is empty")
	}

	contentType := firstNonEmpty(
		strings.TrimSpace(strings.SplitN(dlResp.Header.Get("Content-Type"), ";", 2)[0]),
		strings.TrimSpace(reply.Data.ContentType),
	)
	if contentType == "" || contentType == "application/octet-stream" {
		detected := strings.TrimSpace(strings.SplitN(http.DetectContentType(body[:min(len(body), 512)]), ";", 2)[0])
		if detected != "" {
			if contentType == "" || !strings.HasPrefix(reply.Data.ContentType, "application/") {
				contentType = detected
			}
		}
	}
	if isForbiddenMirroredContentType(contentType) {
		return nil, "", fmt.Errorf("refusing active content type %q", contentType)
	}
	if strings.HasPrefix(strings.ToLower(contentType), "image/") {
		sniffed := http.DetectContentType(body[:min(len(body), 512)])
		if isForbiddenMirroredContentType(sniffed) {
			return nil, "", fmt.Errorf("refusing disguised image payload %q", sniffed)
		}
	}
	return body, firstNonEmpty(contentType, "application/octet-stream"), nil
}

func (i *Importer) mirrorSyndraBugAssets(
	ctx context.Context,
	payload BugSyncPayload,
	item BugSyncItem,
	workspaceID pgtype.UUID,
	originID pgtype.UUID,
	existingIssueID pgtype.UUID,
	uploaderID pgtype.UUID,
	existingAttachments []db.Attachment,
) bugAssetMirrorResult {
	cfg := i.Config.withDefaults()
	bugID := item.BugID
	if bugID == 0 {
		bugID = item.BugDetail.BugID
	}

	existingByID := make(map[uuid.UUID]db.Attachment, len(existingAttachments))
	attachmentsByID := make(map[uuid.UUID]db.Attachment, len(existingAttachments))
	attachmentOrder := make([]uuid.UUID, 0, len(existingAttachments))
	for _, att := range existingAttachments {
		if !att.ID.Valid {
			continue
		}
		id := uuid.UUID(att.ID.Bytes)
		existingByID[id] = att
		attachmentsByID[id] = att
		attachmentOrder = append(attachmentOrder, id)
	}

	recordAttachment := func(att db.Attachment) {
		if !att.ID.Valid {
			return
		}
		id := uuid.UUID(att.ID.Bytes)
		if _, exists := attachmentsByID[id]; !exists {
			attachmentOrder = append(attachmentOrder, id)
		}
		attachmentsByID[id] = att
	}

	type cachedMirror struct {
		att db.Attachment
		url string
		err error
	}
	mirroredByKey := make(map[string]cachedMirror)
	var linkIDs []pgtype.UUID
	var createdByMe []pgtype.UUID
	var errs []AttachmentError
	fetchedCount := 0

	mirrorOne := func(objectKey, preferredName string) (db.Attachment, string, error) {
		if cached, ok := mirroredByKey[objectKey]; ok {
			return cached.att, cached.url, cached.err
		}

		detID := syndraBugAssetAttachmentID(workspaceID, originID, objectKey)
		if existing, ok := existingByID[detID]; ok {
			mdURL := i.attachmentMarkdownURL(existing)
			mirroredByKey[objectKey] = cachedMirror{att: existing, url: mdURL}
			return existing, mdURL, nil
		}

		if i.Storage == nil {
			res := cachedMirror{err: ErrStorageNotConfigured}
			mirroredByKey[objectKey] = res
			return db.Attachment{}, "", res.err
		}
		if fetchedCount >= cfg.AttachmentLimit {
			res := cachedMirror{err: fmt.Errorf("attachment mirror limit (%d) reached", cfg.AttachmentLimit)}
			mirroredByKey[objectKey] = res
			return db.Attachment{}, "", res.err
		}
		if ctx.Err() != nil {
			return db.Attachment{}, "", ctx.Err()
		}
		fetchedCount++

		body, contentType, err := i.fetchSyndraPrivateBugAsset(ctx, payload.SourceEnv, bugID, objectKey)
		if err != nil {
			mirroredByKey[objectKey] = cachedMirror{err: err}
			return db.Attachment{}, "", err
		}

		filename := firstNonEmpty(strings.TrimSpace(preferredName), path.Base(objectKey), defaultDownloadFileName)
		ext := strings.ToLower(filepath.Ext(objectKey))
		if ext == "" {
			ext = strings.ToLower(filepath.Ext(filename))
		}
		key := "workspaces/" + util.UUIDToString(workspaceID) + "/" + detID.String() + ext
		link, err := i.Storage.Upload(ctx, key, body, contentType, filename)
		if err != nil {
			mirroredByKey[objectKey] = cachedMirror{err: err}
			return db.Attachment{}, "", err
		}

		var width, height pgtype.Int4
		if strings.HasPrefix(strings.ToLower(contentType), "image/") {
			if sz, ok := imagemetadata.Dimensions(body); ok && sz.Width > 0 && sz.Height > 0 {
				width = pgtype.Int4{Int32: int32(sz.Width), Valid: true}
				height = pgtype.Int4{Int32: int32(sz.Height), Valid: true}
			}
		}

		attID := pgtype.UUID{Bytes: detID, Valid: true}
		created, err := i.Queries.CreateAttachment(ctx, db.CreateAttachmentParams{
			ID:           attID,
			WorkspaceID:  workspaceID,
			IssueID:      existingIssueID,
			UploaderType: "member",
			UploaderID:   uploaderID,
			Filename:     filename,
			Url:          link,
			ContentType:  contentType,
			SizeBytes:    int64(len(body)),
			Width:        width,
			Height:       height,
		})
		if isUniqueViolation(err, "attachment_pkey") {
			existing, getErr := i.Queries.GetAttachment(ctx, db.GetAttachmentParams{
				ID:          attID,
				WorkspaceID: workspaceID,
			})
			if getErr == nil && (!existing.IssueID.Valid || (existingIssueID.Valid && existing.IssueID == existingIssueID)) {
				if existingIssueID.Valid && !existing.IssueID.Valid {
					_, _ = i.Queries.LinkAttachmentsToIssue(ctx, db.LinkAttachmentsToIssueParams{
						IssueID:       existingIssueID,
						WorkspaceID:   workspaceID,
						AttachmentIds: []pgtype.UUID{existing.ID},
					})
					existing.IssueID = existingIssueID
				} else if !existingIssueID.Valid && !existing.IssueID.Valid {
					linkIDs = append(linkIDs, existing.ID)
				}
				recordAttachment(existing)
				mdURL := i.attachmentMarkdownURL(existing)
				mirroredByKey[objectKey] = cachedMirror{att: existing, url: mdURL}
				return existing, mdURL, nil
			}
		}
		if err != nil {
			mirroredByKey[objectKey] = cachedMirror{err: err}
			return db.Attachment{}, "", err
		}

		att := created.Attachment()
		if !existingIssueID.Valid {
			linkIDs = append(linkIDs, att.ID)
			createdByMe = append(createdByMe, att.ID)
		}
		recordAttachment(att)
		mdURL := i.attachmentMarkdownURL(att)
		mirroredByKey[objectKey] = cachedMirror{att: att, url: mdURL}
		return att, mdURL, nil
	}

	inlineKeys := make(map[string]bool)
	resolveInlineImage := func(rawSrc, alt string) (string, bool) {
		objectKey, isRelative, ok := extractSyndraPrivateObjectKey(rawSrc)
		if !ok {
			return rawSrc, false
		}
		inlineKeys[objectKey] = true
		_, mdURL, err := mirrorOne(objectKey, alt)
		if err != nil {
			if !errors.Is(err, ErrStorageNotConfigured) {
				i.warn("external bug sync: failed to mirror Syndra private inline image",
					"bug_id", bugID,
					"source_env", payload.SourceEnv,
					"object_key", objectKey,
					"error", err,
				)
				errs = append(errs, AttachmentError{Name: alt, URL: rawSrc, Error: err.Error()})
			}
			return syndraAssetFallbackURL(rawSrc, payload.SourceEnv, objectKey, isRelative), false
		}
		return mdURL, true
	}

	description := bugIssueDescriptionWithResolver(item, resolveInlineImage)

	var extraBlocks []string
	for _, media := range bugSyncMediaItems(item) {
		rawURL := firstNonEmpty(strings.TrimSpace(media.URL), strings.TrimSpace(media.FileURL))
		objectKey, _, ok := extractSyndraPrivateObjectKey(rawURL)
		if !ok || inlineKeys[objectKey] {
			continue
		}
		inlineKeys[objectKey] = true
		att, mdURL, err := mirrorOne(objectKey, media.Name)
		if err != nil {
			if !errors.Is(err, ErrStorageNotConfigured) {
				i.warn("external bug sync: failed to mirror Syndra private bug attachment",
					"bug_id", bugID,
					"source_env", payload.SourceEnv,
					"object_key", objectKey,
					"error", err,
				)
				errs = append(errs, AttachmentError{Name: media.Name, URL: rawURL, Error: err.Error()})
			}
			continue
		}
		if mdURL == "" || strings.Contains(description, mdURL) {
			continue
		}
		label := escapeMarkdownLabel(firstNonEmpty(strings.TrimSpace(att.Filename), path.Base(objectKey), defaultDownloadFileName))
		if isImageAttachment(att) {
			extraBlocks = append(extraBlocks, fmt.Sprintf("![%s](%s)", label, escapeMarkdownDestination(mdURL)))
		} else {
			extraBlocks = append(extraBlocks, fmt.Sprintf("!file[%s](%s)", label, escapeMarkdownDestination(mdURL)))
		}
	}
	if len(extraBlocks) > 0 {
		if strings.TrimSpace(description) == "" {
			description = strings.Join(extraBlocks, "\n\n")
		} else {
			description = strings.TrimRight(description, "\n") + "\n\n" + strings.Join(extraBlocks, "\n\n")
		}
	}

	allAttachments := make([]db.Attachment, 0, len(attachmentOrder))
	for _, id := range attachmentOrder {
		allAttachments = append(allAttachments, attachmentsByID[id])
	}
	return bugAssetMirrorResult{
		Description:       description,
		Attachments:       allAttachments,
		LinkAttachmentIDs: linkIDs,
		CreatedByMeIDs:    createdByMe,
		Errors:            errs,
	}
}
