package migrations

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const (
	maxLegacyMigrationPrefix   = 148
	localMigrationPrefixStart  = 900000
	localMigrationPrefixEnd    = 999999
	localMigrationStemMarker   = "_local_"
	localMigrationScaffoldTODO = "TODO(local-migration)"
)

// legacyDuplicateMigrationStems lists prefixes that were already duplicated
// before this lint existed. It is a frozen historical record, not an escape
// hatch: a new collision must be renumbered instead of added here. Prefix 362
// was briefly listed and is deliberately absent again — the later of the two
// migrations was renumbered to 376, which its idempotent DDL made safe.
var legacyDuplicateMigrationStems = map[string][]string{
	"020": {"020_issue_number", "020_task_session"},
	"026": {"026_comment_reactions", "026_task_messages"},
	"029": {"029_attachment", "029_daemon_token", "029_drop_daemon_pairing"},
	"032": {"032_drop_agent_triggers", "032_issue_search_index", "032_runtime_owner", "032_task_usage"},
	"033": {"033_chat", "033_comment_search_index"},
	"035": {"035_project_priority", "035_task_queue_issue_id_index"},
	"040": {"040_agent_custom_env", "040_chat_unread_since"},
	"041": {"041_agent_custom_args", "041_workspace_invitation"},
	"043": {"043_audit_reserved_slugs", "043_fix_orphaned_autopilot_runs"},
	"046": {"046_agent_mcp_config", "046_agent_unique_name", "046_drop_runtime_usage"},
	"050": {"050_add_onboarded_at_to_users", "050_agent_model", "050_issue_first_executed_at"},
	"060": {"060_add_user_language", "060_agent_description_length", "060_chat_session_runtime_id", "060_issue_origin_quick_create"},
	"065": {"065_backfill_onboarded_at", "065_project_resources"},
	"069": {"069_comment_resolved_at", "069_drop_task_last_heartbeat"},
	"079": {"079_autopilot_run_skipped_status", "079_backfill_api_invalid_request", "079_github_integration"},
	"081": {"081_runtime_timezone", "081_user_external_identity"},
	"082": {"082_notification_delivery", "082_rollup_runtime_timezone"},
	"083": {"083_attachment_chat_columns", "083_lark_invitation_delivery", "083_runtime_visibility"},
	"084": {"084_squad", "084_task_usage_dashboard_rollup"},
	"091": {"091_autopilot_webhook_triggers", "091_issue_start_date", "091_pr_ci_conflict"},
	"095": {"095_agent_thinking_level", "095_backfill_starter_content_state"},
	"096": {"096_autopilot_squad_assignee", "096_pending_check_suite", "096_user_profile_description"},
	"098": {"098_contact_sales_inquiries", "098_user_onboarding_runtime_choice"},
	"109": {"109_agent_task_waiting_local_directory", "109_drop_agent_skills_local", "109_issue_pull_request_close_intent", "109_lark_integration"},
	"111": {"111_issue_origin_lark_chat", "111_workspace_avatar"},
	"112": {"112_issue_dates_to_date", "112_lark_installation_bot_union_id"},
	"113": {"113_lark_inbound_dedup_per_installation", "113_sys_cron_executions"},
	"117": {"117_agent_task_queue_initiator_user_id", "117_issue_origin_external_issue"},
	"120": {"120_autopilot_subscriber", "120_comment_source_task_id", "120_github_pending_installation", "120_runtime_profile"},
	"122": {"122_lark_chat_session_binding_thread_reply", "122_task_handoff_note"},
	"124": {"124_autopilot_run_planned_at", "124_channel_generalization", "124_task_prepare_lease"},
	"127": {"127_issue_pull_request_reference_only", "127_task_squad_id", "127_user_composio_connection"},
	"128": {"128_agent_task_queue_runtime_mcp_overlay", "128_autopilot_collaborator", "128_comment_routing_escalation"},
	"132": {"132_agent_task_queue_runtime_connected_apps", "132_issue_origin_type_external_issue_repair"},
	// Keep upstream's published 157 name alongside the downstream migration
	// that had already claimed the same prefix.
	"157": {"157_agent_task_delivered_comments", "157_issue_origin_agent_create_external_issue_repair"},
	// The downstream v0.3.43 release shipped agent_task_delivered_comments as
	// 161 before upstream assigned the same numeric prefix to agent_skill_enabled.
	// Migration identity is the full stem, so preserve this published pair.
	"161": {"161_agent_skill_enabled", "161_agent_task_delivered_comments"},
}

var migrationPrefixPattern = regexp.MustCompile(`^(\d+)_`)

func TestMigrationFilesHaveMatchingDirections(t *testing.T) {
	files := migrationFilesForLint(t, "*.sql")

	directionsByStem := make(map[string]map[string]bool)
	for _, file := range files {
		stem, direction, ok := splitMigrationFilename(filepath.Base(file))
		if !ok {
			continue
		}
		if directionsByStem[stem] == nil {
			directionsByStem[stem] = make(map[string]bool)
		}
		directionsByStem[stem][direction] = true
	}

	for stem, directions := range directionsByStem {
		if !directions["up"] || !directions["down"] {
			t.Errorf("migration %s must have both .up.sql and .down.sql files", stem)
		}
	}
}

func TestMigrationNumericPrefixesStayUniqueAfterLegacySet(t *testing.T) {
	stemsByPrefix := migrationStemsByPrefix(t)

	for prefix, stems := range stemsByPrefix {
		sort.Strings(stems)

		legacyStems, isLegacyDuplicate := legacyDuplicateMigrationStems[prefix]
		if isLegacyDuplicate {
			expected := append([]string(nil), legacyStems...)
			sort.Strings(expected)
			if !reflect.DeepEqual(stems, expected) {
				t.Errorf("legacy duplicate migration prefix %s changed: got %v, want %v; do not add to or rename historical duplicate-prefix migrations", prefix, stems, expected)
			}
			continue
		}

		if len(stems) > 1 {
			t.Errorf("migration prefix %s is reused by %v; use the next unique prefix instead", prefix, stems)
		}
	}
}

func TestNewMigrationPrefixesStartAfterLegacyRange(t *testing.T) {
	stemsByPrefix := migrationStemsByPrefix(t)

	for prefix, stems := range stemsByPrefix {
		n, err := strconv.Atoi(prefix)
		if err != nil {
			t.Fatalf("parse migration prefix %q: %v", prefix, err)
		}
		if n <= maxLegacyMigrationPrefix && !isKnownLegacyPrefix(prefix) {
			t.Errorf("migration prefix %s is in the frozen legacy range 001-%03d: %v; new migrations must start at %03d", prefix, maxLegacyMigrationPrefix, stems, maxLegacyMigrationPrefix+1)
		}
	}
}

func TestLocalMigrationsUseReservedPrefixRange(t *testing.T) {
	stemsByPrefix := migrationStemsByPrefix(t)

	for prefix, stems := range stemsByPrefix {
		n, err := strconv.Atoi(prefix)
		if err != nil {
			t.Fatalf("parse migration prefix %q: %v", prefix, err)
		}
		inLocalRange := n >= localMigrationPrefixStart && n <= localMigrationPrefixEnd
		for _, stem := range stems {
			isLocal := strings.HasPrefix(stem, prefix+localMigrationStemMarker)
			switch {
			case isLocal && !inLocalRange:
				t.Errorf("local migration %s must use reserved prefix range %d-%d; create it with make migration-new-local NAME=<name>", stem, localMigrationPrefixStart, localMigrationPrefixEnd)
			case inLocalRange && !isLocal:
				t.Errorf("migration %s uses the local-only prefix range %d-%d but is missing the %q marker", stem, localMigrationPrefixStart, localMigrationPrefixEnd, localMigrationStemMarker)
			}
		}
	}
}

func TestLocalMigrationScaffoldsAreCompleted(t *testing.T) {
	files := migrationFilesForLint(t, "*.sql")

	for _, file := range files {
		contents, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read migration %s: %v", filepath.Base(file), err)
		}
		if strings.Contains(string(contents), localMigrationScaffoldTODO) {
			t.Errorf("local migration %s still contains its scaffold TODO; add the migration SQL before committing", filepath.Base(file))
		}
	}
}

func TestIssueOriginMigrationsPreserveExternalIssue(t *testing.T) {
	files := migrationFilesForLint(t, "*.sql")

	for _, file := range files {
		base := filepath.Base(file)
		match := migrationPrefixPattern.FindStringSubmatch(base)
		if match == nil {
			continue
		}
		prefix, err := strconv.Atoi(match[1])
		if err != nil {
			t.Fatalf("parse migration prefix for %s: %v", base, err)
		}
		if prefix <= 117 {
			continue
		}

		contents, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read migration %s: %v", base, err)
		}
		sql := string(contents)
		if strings.Contains(sql, "ADD CONSTRAINT issue_origin_type_check") &&
			!strings.Contains(sql, "'external_issue'") {
			t.Errorf("migration %s rebuilds issue_origin_type_check without preserving external_issue", base)
		}
	}
}

func migrationStemsByPrefix(t *testing.T) map[string][]string {
	t.Helper()

	files := migrationFilesForLint(t, "*.up.sql")
	stemsByPrefix := make(map[string][]string)
	for _, file := range files {
		stem := strings.TrimSuffix(filepath.Base(file), ".up.sql")
		match := migrationPrefixPattern.FindStringSubmatch(stem)
		if match == nil {
			t.Fatalf("migration %s does not start with a numeric prefix followed by underscore", stem)
		}
		stemsByPrefix[match[1]] = append(stemsByPrefix[match[1]], stem)
	}
	return stemsByPrefix
}

func migrationFilesForLint(t *testing.T, pattern string) []string {
	t.Helper()

	dir := realMigrationsDir(t)
	files, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("no migration files matched %s in %s", pattern, dir)
	}
	sort.Strings(files)
	return files
}

func realMigrationsDir(t *testing.T) string {
	t.Helper()

	// Relative to the package directory go test runs in; runtime.Caller
	// would return a module path under -trimpath.
	dir, err := filepath.Abs(filepath.Join("..", "..", "migrations"))
	if err != nil {
		t.Fatalf("resolve migrations dir: %v", err)
	}
	return dir
}

func splitMigrationFilename(name string) (stem, direction string, ok bool) {
	for _, candidateDirection := range []string{"up", "down"} {
		suffix := fmt.Sprintf(".%s.sql", candidateDirection)
		if strings.HasSuffix(name, suffix) {
			return strings.TrimSuffix(name, suffix), candidateDirection, true
		}
	}
	return "", "", false
}

func isKnownLegacyPrefix(prefix string) bool {
	if _, ok := legacyDuplicateMigrationStems[prefix]; ok {
		return true
	}

	switch prefix {
	case "001", "002", "003", "004", "005", "006", "007", "008", "009", "010",
		"011", "012", "013", "014", "015", "016", "017", "018", "019", "021",
		"022", "023", "024", "025", "027", "028", "030", "031", "034", "036",
		"037", "038", "039", "042", "044", "045", "047", "048", "049", "051",
		"052", "053", "054", "055", "056", "057", "058", "059", "061", "062",
		"063", "064", "066", "067", "068", "072", "073", "074", "075", "076",
		"077", "078", "080", "085", "086", "087", "088", "089",
		"090", "092", "093", "094", "097", "100", "101", "102", "103", "104",
		"105", "106", "107", "108", "110", "114", "115", "116", "118",
		"119", "121", "123", "125", "126", "129", "130", "131", "133",
		"134", "135", "136", "137", "138", "139", "140", "141", "142", "143",
		"144", "145", "146", "147", "148":
		return true
	default:
		return false
	}
}

var (
	sqlBlockCommentRe   = regexp.MustCompile(`(?s)/\*.*?\*/`)
	sqlLineCommentRe    = regexp.MustCompile(`--[^\n]*`)
	foreignKeyOrCascRe  = regexp.MustCompile(`(?i)\b(?:FOREIGN\s+KEY\b|REFERENCES\s+(?:"?[a-zA-Z_][a-zA-Z0-9_$]*"?(?:\."?[a-zA-Z_][a-zA-Z0-9_$]*"?)?)|ON\s+(?:DELETE|UPDATE)\s+CASCADE\b)`)
	createIndexRe       = regexp.MustCompile(`(?i)\bCREATE\s+(?:UNIQUE\s+)?INDEX\b(\s+CONCURRENTLY\b)?`)
	concurrentIndexOpRe = regexp.MustCompile(`(?i)\b(?:CREATE\s+(?:UNIQUE\s+)?|DROP\s+)INDEX\s+CONCURRENTLY\b`)
)

func stripSQLComments(sqlText string) string {
	noBlock := sqlBlockCommentRe.ReplaceAllString(sqlText, " ")
	return sqlLineCommentRe.ReplaceAllString(noBlock, "")
}

func countSQLStatements(cleanSQL string) int {
	// Split on top-level semicolons, ignoring semicolons inside single-quoted
	// strings or dollar-quoted blocks ($tag$...$tag$).
	count := 0
	hasToken := false
	inSingleQuote := false
	dollarTag := ""

	for i := 0; i < len(cleanSQL); i++ {
		ch := cleanSQL[i]
		if dollarTag != "" {
			if strings.HasPrefix(cleanSQL[i:], dollarTag) {
				i += len(dollarTag) - 1
				dollarTag = ""
			}
			continue
		}
		if inSingleQuote {
			if ch == '\'' {
				if i+1 < len(cleanSQL) && cleanSQL[i+1] == '\'' {
					i++
				} else {
					inSingleQuote = false
				}
			}
			continue
		}
		if ch == '\'' {
			inSingleQuote = true
			hasToken = true
			continue
		}
		if ch == '$' {
			end := i + 1
			for end < len(cleanSQL) && (cleanSQL[end] == '_' || (cleanSQL[end] >= 'a' && cleanSQL[end] <= 'z') || (cleanSQL[end] >= 'A' && cleanSQL[end] <= 'Z') || (cleanSQL[end] >= '0' && cleanSQL[end] <= '9')) {
				end++
			}
			if end < len(cleanSQL) && cleanSQL[end] == '$' {
				dollarTag = cleanSQL[i : end+1]
				hasToken = true
				i = end
				continue
			}
		}
		if ch == ';' {
			if hasToken {
				count++
				hasToken = false
			}
			continue
		}
		if ch != ' ' && ch != '\t' && ch != '\n' && ch != '\r' {
			hasToken = true
		}
	}
	if hasToken {
		count++
	}
	return count
}

func migrationPrefixNumber(name string) (int, bool) {
	stem, _, ok := splitMigrationFilename(name)
	if !ok {
		return 0, false
	}
	prefix, _, ok := strings.Cut(stem, "_")
	if !ok {
		return 0, false
	}
	num, err := strconv.Atoi(prefix)
	if err != nil {
		return 0, false
	}
	return num, true
}

func checkMigrationNoForeignKeys(sqlText string) string {
	clean := stripSQLComments(sqlText)
	if m := foreignKeyOrCascRe.FindString(clean); m != "" {
		return fmt.Sprintf("contains forbidden foreign key / cascade clause %q; enforce relationships and cleanup in application code", m)
	}
	return ""
}

func checkMigrationIndexesUseConcurrently(sqlText string) string {
	clean := stripSQLComments(sqlText)
	for _, match := range createIndexRe.FindAllStringSubmatch(clean, -1) {
		if strings.TrimSpace(match[1]) == "" {
			return fmt.Sprintf("uses %q without CONCURRENTLY; build every migration index with CREATE [UNIQUE] INDEX CONCURRENTLY in its own single-statement file", strings.TrimSpace(match[0]))
		}
	}
	return ""
}

func checkConcurrentIndexSingleStatement(sqlText string) string {
	clean := stripSQLComments(sqlText)
	if !concurrentIndexOpRe.MatchString(clean) {
		return ""
	}
	if n := countSQLStatements(clean); n > 1 {
		return fmt.Sprintf("combines CONCURRENTLY index DDL with %d statements; each concurrent index operation must live in its own single-statement migration file", n)
	}
	return ""
}

func TestMigrationsNoForeignKeysOrCascades(t *testing.T) {
	// Historical migrations through 113 predated the application-layer relationship rule.
	const firstNoForeignKeyMigration = 114
	for _, file := range migrationFilesForLint(t, "*.up.sql") {
		base := filepath.Base(file)
		num, ok := migrationPrefixNumber(base)
		if !ok || num < firstNoForeignKeyMigration {
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", base, err)
		}
		if reason := checkMigrationNoForeignKeys(string(raw)); reason != "" {
			t.Errorf("%s: %s", base, reason)
		}
	}
}

func TestMigrationsIndexesUseConcurrently(t *testing.T) {
	// Historical migrations through 133 predated the CONCURRENTLY-only index rule.
	const firstConcurrentOnlyMigration = 134
	for _, file := range migrationFilesForLint(t, "*.up.sql") {
		base := filepath.Base(file)
		num, ok := migrationPrefixNumber(base)
		if !ok || num < firstConcurrentOnlyMigration {
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", base, err)
		}
		if reason := checkMigrationIndexesUseConcurrently(string(raw)); reason != "" {
			t.Errorf("%s: %s", base, reason)
		}
	}
}

func TestConcurrentIndexMigrationsAreSingleStatement(t *testing.T) {
	for _, file := range migrationFilesForLint(t, "*.sql") {
		base := filepath.Base(file)
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", base, err)
		}
		if reason := checkConcurrentIndexSingleStatement(string(raw)); reason != "" {
			t.Errorf("%s: %s", base, reason)
		}
	}
}

func TestMigrationSQLLintHelpers(t *testing.T) {
	t.Run("foreign key and cascade detection", func(t *testing.T) {
		bad := []string{
			"ALTER TABLE foo ADD CONSTRAINT fk FOREIGN KEY (bar_id) REFERENCES bar(id);",
			"CREATE TABLE foo (id UUID PRIMARY KEY, ws_id UUID REFERENCES workspace(id));",
			"CREATE TABLE foo (id UUID PRIMARY KEY, ws_id UUID REFERENCES workspace ( id ));",
			`CREATE TABLE foo (id UUID PRIMARY KEY, ws_id UUID REFERENCES workspace("id"));`,
			"CREATE TABLE foo (id UUID PRIMARY KEY, ws_id UUID REFERENCES workspace);",
			`CREATE TABLE foo (id UUID PRIMARY KEY, ws_id UUID REFERENCES "workspace"(id));`,
			`CREATE TABLE foo (id UUID PRIMARY KEY, ws_id UUID REFERENCES public."workspace"(id));`,
			"ALTER TABLE foo ADD COLUMN bar_id UUID ON DELETE CASCADE;",
			"ALTER TABLE foo ADD COLUMN bar_id UUID ON UPDATE CASCADE;",
		}
		for _, sql := range bad {
			if checkMigrationNoForeignKeys(sql) == "" {
				t.Errorf("expected violation for %q", sql)
			}
		}
		good := []string{
			"-- No FOREIGN KEY or REFERENCES workspace(id) ON DELETE CASCADE here\nCREATE TABLE foo (id UUID PRIMARY KEY, workspace_id UUID NOT NULL);",
			"/* FOREIGN KEY (a) REFERENCES b(id) */\nALTER TABLE foo ADD COLUMN note TEXT;",
		}
		for _, sql := range good {
			if reason := checkMigrationNoForeignKeys(sql); reason != "" {
				t.Errorf("unexpected violation for %q: %s", sql, reason)
			}
		}
	})

	t.Run("CONCURRENTLY index detection", func(t *testing.T) {
		bad := []string{
			"CREATE INDEX idx_foo_ws ON foo (workspace_id);",
			"CREATE UNIQUE INDEX IF NOT EXISTS idx_foo_ws ON foo (workspace_id);",
		}
		for _, sql := range bad {
			if checkMigrationIndexesUseConcurrently(sql) == "" {
				t.Errorf("expected violation for %q", sql)
			}
		}
		good := []string{
			"-- CREATE INDEX idx_old ON foo (a)\nCREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foo_ws ON foo (workspace_id);",
			"CREATE UNIQUE INDEX CONCURRENTLY idx_foo_uniq ON foo (workspace_id, name);",
		}
		for _, sql := range good {
			if reason := checkMigrationIndexesUseConcurrently(sql); reason != "" {
				t.Errorf("unexpected violation for %q: %s", sql, reason)
			}
		}
	})

	t.Run("single-statement CONCURRENTLY detection", func(t *testing.T) {
		bad := []string{
			"CREATE TABLE foo (id UUID PRIMARY KEY);\nCREATE INDEX CONCURRENTLY idx_foo ON foo (id);",
			"DROP INDEX CONCURRENTLY IF EXISTS idx_a;\nDROP INDEX CONCURRENTLY IF EXISTS idx_b;",
		}
		for _, sql := range bad {
			if checkConcurrentIndexSingleStatement(sql) == "" {
				t.Errorf("expected violation for %q", sql)
			}
		}
		good := []string{
			"-- Leading comment;\nCREATE INDEX CONCURRENTLY IF NOT EXISTS idx_foo ON foo (id) WHERE note <> 'a;b';",
			"DO $$ BEGIN PERFORM 1; PERFORM 2; END $$;",
		}
		for _, sql := range good {
			if reason := checkConcurrentIndexSingleStatement(sql); reason != "" {
				t.Errorf("unexpected violation for %q: %s", sql, reason)
			}
		}
	})
}
