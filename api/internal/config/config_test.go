package config

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadDefaultsAndBackendValidation(t *testing.T) {
	for _, key := range []string{"FLOW_DATABASE_DRIVER", "FLOW_DATABASE_URL", "FLOW_WORKSPACE_STATE_MAX_BYTES", "FLOW_REDIS_MODE", "FLOW_REDIS_URL", "FLOW_REDIS_ADDRS", "FLOW_STORAGE_DRIVER", "FLOW_S3_BUCKET", "FLOW_S3_REGION", "FLOW_AUTH_GOOGLE_ENABLED", "FLOW_AUTH_OIDC_ENABLED", "FLOW_AUTH_SAML_ENABLED", "FLOW_AGENT_ENABLED", "FLOW_AGENT_PROTOCOL", "FLOW_AGENT_BASE_URL", "FLOW_AGENT_MODEL", "FLOW_AGENT_MAX_OUTPUT_TOKENS", "FLOW_TELEMETRY_ENABLED", "OTEL_EXPORTER_OTLP_ENDPOINT"} {
		t.Setenv(key, "")
	}
	loaded, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Database.Driver != "sqlite" || loaded.Database.MaxStateBytes != 64<<20 || loaded.Storage.Driver != "local" || loaded.Agent.Enabled || loaded.Agent.Protocol != "openai-responses" || loaded.Agent.MaxOutputTokens != 4096 || !loaded.Agent.ToolsEnabled || loaded.Telemetry.Enabled || loaded.Auth.OIDC.IdentityClaim != "sub" || loaded.Auth.AutoProvision {
		t.Fatalf("unexpected defaults: %#v", loaded)
	}
	t.Setenv("FLOW_DATABASE_DRIVER", "postgres")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_DATABASE_URL") {
		t.Fatalf("postgres without URL error = %v", err)
	}
	t.Setenv("FLOW_DATABASE_DRIVER", "sqlite")
	t.Setenv("FLOW_WORKSPACE_STATE_MAX_BYTES", "1024")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_WORKSPACE_STATE_MAX_BYTES") {
		t.Fatalf("workspace state size validation error = %v", err)
	}
	t.Setenv("FLOW_WORKSPACE_STATE_MAX_BYTES", "67108864")
	t.Setenv("FLOW_OIDC_IDENTITY_CLAIM", "employeeNumber")
	if loaded, err := Load(); err != nil || loaded.Auth.OIDC.IdentityClaim != "employeeNumber" {
		t.Fatalf("OIDC identity claim config = %#v, %v", loaded.Auth.OIDC.IdentityClaim, err)
	}
	t.Setenv("FLOW_STORAGE_DRIVER", "s3")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_S3_BUCKET") {
		t.Fatalf("S3 without bucket error = %v", err)
	}
}

func TestDevAllowLoopbackCodeHosts(t *testing.T) {
	for _, key := range []string{"FLOW_DEV_ALLOW_LOOPBACK_CODE_HOSTS", "FLOW_ENV", "FLOW_ENVIRONMENT", "FLOW_APP_URL"} {
		t.Setenv(key, "")
	}
	loaded, err := Load()
	if err != nil || loaded.DevAllowLoopbackCodeHosts {
		t.Fatalf("loopback code hosts on by default: %v %v", loaded.DevAllowLoopbackCodeHosts, err)
	}
	t.Setenv("FLOW_DEV_ALLOW_LOOPBACK_CODE_HOSTS", "true")
	if loaded, err := Load(); err != nil || !loaded.DevAllowLoopbackCodeHosts {
		t.Fatalf("dev switch on a local app URL: %v %v", loaded.DevAllowLoopbackCodeHosts, err)
	}
	t.Setenv("FLOW_APP_URL", "http://127.0.0.1:8080")
	if loaded, err := Load(); err != nil || !loaded.DevAllowLoopbackCodeHosts {
		t.Fatalf("dev switch on a loopback app URL: %v %v", loaded.DevAllowLoopbackCodeHosts, err)
	}
	for key, value := range map[string]string{"FLOW_ENV": "production", "FLOW_ENVIRONMENT": "Prod"} {
		t.Setenv(key, value)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_DEV_ALLOW_LOOPBACK_CODE_HOSTS") {
			t.Fatalf("dev switch accepted with %s=%s: %v", key, value, err)
		}
		t.Setenv(key, "")
	}
	t.Setenv("FLOW_APP_URL", "https://flow.example.com")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_APP_URL") {
		t.Fatalf("dev switch accepted on a public app URL: %v", err)
	}
	t.Setenv("FLOW_DEV_ALLOW_LOOPBACK_CODE_HOSTS", "false")
	t.Setenv("FLOW_ENV", "production")
	if loaded, err := Load(); err != nil || loaded.DevAllowLoopbackCodeHosts {
		t.Fatalf("production with the switch off: %v %v", loaded.DevAllowLoopbackCodeHosts, err)
	}
}

func TestTrustedPrivateEndpointsConfig(t *testing.T) {
	t.Setenv("FLOW_TRUSTED_PRIVATE_ENDPOINTS", "hsb.haier.net, *.corp.example.com")
	t.Setenv("FLOW_TRUSTED_PRIVATE_NETWORKS", "10.218.0.0/16")
	t.Setenv("FLOW_TRUSTED_CA_FILE", "")
	t.Setenv("FLOW_CODING_MCP_SERVERS", "mcp-sourcebot-production")
	loaded, err := Load()
	if err != nil || len(loaded.Outbound.TrustedHosts) != 2 || len(loaded.Outbound.TrustedNetworks) != 1 || len(loaded.Coding.MCPServers) != 1 {
		t.Fatalf("trusted endpoints: %+v %+v %v", loaded.Outbound, loaded.Coding.MCPServers, err)
	}
	for name, values := range map[string][2]string{
		"bare wildcard":    {"*", "10.218.0.0/16"},
		"no networks":      {"hsb.haier.net", ""},
		"every address":    {"hsb.haier.net", "0.0.0.0/0"},
		"metadata host":    {"metadata.google.internal", "10.0.0.0/8"},
		"not a CIDR":       {"hsb.haier.net", "10.218/16"},
		"top-level suffix": {"*.net", "10.218.0.0/16"},
	} {
		t.Setenv("FLOW_TRUSTED_PRIVATE_ENDPOINTS", values[0])
		t.Setenv("FLOW_TRUSTED_PRIVATE_NETWORKS", values[1])
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_TRUSTED_PRIVATE") {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
}

func TestWorkspaceRegionSelectorConfig(t *testing.T) {
	t.Setenv("FLOW_WORKSPACE_REGION_SELECTOR_ENABLED", "false")
	t.Setenv("FLOW_WORKSPACE_DEFAULT_REGION", "eu")
	loaded, err := Load()
	if err != nil || loaded.WorkspaceRegionSelectorEnabled || loaded.WorkspaceDefaultRegion != "eu" {
		t.Fatalf("workspace region config = enabled=%v region=%q err=%v", loaded.WorkspaceRegionSelectorEnabled, loaded.WorkspaceDefaultRegion, err)
	}
	t.Setenv("FLOW_WORKSPACE_DEFAULT_REGION", "invalid")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_WORKSPACE_DEFAULT_REGION") {
		t.Fatalf("invalid default region error = %v", err)
	}
}

// The upload limit is a config-file-only setting: the file sets it, the
// environment cannot.
func TestUploadMaxBytesConfig(t *testing.T) {
	t.Setenv(ConfigFileEnv, "")
	t.Cleanup(func() { useFileSettings(FileSettings{}) })
	loadWithFile := func(content string) (Config, error) {
		t.Helper()
		args := []string{}
		if content != "" {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			args = []string{"--config", path}
		}
		if _, err := LoadFileFromArgs(args); err != nil {
			return Config{}, err
		}
		return Load()
	}

	// No file: the default.
	if loaded, err := loadWithFile(""); err != nil || loaded.UploadMaxBytes != 100<<20 || DefaultUploadMaxBytes != 104857600 {
		t.Fatalf("default upload limit = %d err=%v, want 100 MiB", loaded.UploadMaxBytes, err)
	}
	// A file without the key: the default.
	if loaded, err := loadWithFile("server:\n  log:\n    level: info\n"); err != nil || loaded.UploadMaxBytes != 100<<20 {
		t.Fatalf("file without the key: limit=%d err=%v", loaded.UploadMaxBytes, err)
	}
	for value, want := range map[string]int64{"1048576": 1 << 20, "262144000": 250 << 20, "10737418240": 10 << 30} {
		if loaded, err := loadWithFile("server:\n  storage:\n    uploadMaxBytes: " + value + "\n"); err != nil || loaded.UploadMaxBytes != want {
			t.Fatalf("uploadMaxBytes %s: limit=%d err=%v, want %d", value, loaded.UploadMaxBytes, err, want)
		}
	}

	// The environment has no effect, with or without the file's value.
	t.Setenv("FLOW_UPLOAD_MAX_BYTES", "5242880")
	if loaded, err := loadWithFile("server:\n  storage:\n    uploadMaxBytes: 262144000\n"); err != nil || loaded.UploadMaxBytes != 250<<20 {
		t.Fatalf("environment overrode the file: limit=%d err=%v", loaded.UploadMaxBytes, err)
	}
	if loaded, err := loadWithFile(""); err != nil || loaded.UploadMaxBytes != 100<<20 {
		t.Fatalf("environment set the limit: limit=%d err=%v", loaded.UploadMaxBytes, err)
	}
	t.Setenv("FLOW_UPLOAD_MAX_BYTES", "not a number")
	if loaded, err := loadWithFile(""); err != nil || loaded.UploadMaxBytes != 100<<20 {
		t.Fatalf("an invalid environment value was read: limit=%d err=%v", loaded.UploadMaxBytes, err)
	}

	// Invalid file values are refused, naming the key and its line.
	for value, want := range map[string]string{
		"0": "must be between 1048576 and", "1048575": "must be between 1048576 and", "10737418241": "must be between 1048576 and",
		"-1": "must be between", "100MB": "must be a whole number", "1e8": "must be a whole number", "abc": "must be a whole number", `"262144000"`: "must be a whole number",
	} {
		_, err := loadWithFile("server:\n  storage:\n    uploadMaxBytes: " + value + "\n")
		if err == nil || !strings.Contains(err.Error(), "config.yaml:3: server.storage.uploadMaxBytes: "+want) {
			t.Fatalf("uploadMaxBytes %s accepted: %v", value, err)
		}
	}

	// Validate still bounds the value however it was set.
	invalid := Config{UploadMaxBytes: 1024}
	if err := invalid.validateUploadMaxBytes(); err == nil || !strings.Contains(err.Error(), "server.storage.uploadMaxBytes") {
		t.Fatalf("out of bounds limit accepted: %v", err)
	}
}

// The document request limit is a config-file-only setting: unset it is 0
// (the server derives it), the file sets it, the environment cannot.
func TestDocumentRequestBodyMaxBytesConfig(t *testing.T) {
	t.Setenv(ConfigFileEnv, "")
	t.Cleanup(func() { useFileSettings(FileSettings{}) })
	loadWithFile := func(content string) (Config, error) {
		t.Helper()
		args := []string{}
		if content != "" {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			args = []string{"--config", path}
		}
		if _, err := LoadFileFromArgs(args); err != nil {
			return Config{}, err
		}
		return Load()
	}
	if loaded, err := loadWithFile(""); err != nil || loaded.DocumentRequestBodyMaxBytes != 0 {
		t.Fatalf("unset document limit = %d err=%v, want 0 (automatic)", loaded.DocumentRequestBodyMaxBytes, err)
	}
	for value, want := range map[string]int64{"1048576": 1 << 20, "134217728": 128 << 20, "1073741824": 1 << 30} {
		if loaded, err := loadWithFile("server:\n  documents:\n    requestBodyMaxBytes: " + value + "\n"); err != nil || loaded.DocumentRequestBodyMaxBytes != want {
			t.Fatalf("requestBodyMaxBytes %s: limit=%d err=%v, want %d", value, loaded.DocumentRequestBodyMaxBytes, err, want)
		}
	}
	t.Setenv("FLOW_DOCUMENT_REQUEST_BODY_MAX_BYTES", "5242880")
	if loaded, err := loadWithFile(""); err != nil || loaded.DocumentRequestBodyMaxBytes != 0 {
		t.Fatalf("environment set the document limit: limit=%d err=%v", loaded.DocumentRequestBodyMaxBytes, err)
	}
	for value, want := range map[string]string{"0": "must be between 1048576 and", "1073741825": "must be between 1048576 and", "64MB": "must be a whole number"} {
		_, err := loadWithFile("server:\n  documents:\n    requestBodyMaxBytes: " + value + "\n")
		if err == nil || !strings.Contains(err.Error(), "config.yaml:3: server.documents.requestBodyMaxBytes: "+want) {
			t.Fatalf("requestBodyMaxBytes %s accepted: %v", value, err)
		}
	}
	invalid := Config{UploadMaxBytes: DefaultUploadMaxBytes, DocumentRequestBodyMaxBytes: 1024}
	if err := invalid.validateDocumentRequestBodyMaxBytes(); err == nil || !strings.Contains(err.Error(), "server.documents.requestBodyMaxBytes") {
		t.Fatalf("out of bounds document limit accepted: %v", err)
	}
}

func TestDocumentTeamRestrictionsConfig(t *testing.T) {
	t.Cleanup(func() { useFileSettings(FileSettings{}) })
	for _, test := range []struct {
		name, content string
		want          bool
	}{
		{"no file", "", true},
		{"unset", "server:\n  documents: {}\n", true},
		{"true", "server:\n  documents: {teamRestrictions: true}\n", true},
		{"false", "server:\n  documents: {teamRestrictions: false}\n", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			useFileSettings(mustParse(t, test.content).Settings)
			loaded, err := Load()
			if err != nil || loaded.DocumentTeamRestrictions != test.want {
				t.Fatalf("teamRestrictions = %v, err = %v, want %v", loaded.DocumentTeamRestrictions, err, test.want)
			}
		})
	}
}

func TestWorkspaceTutorialConfig(t *testing.T) {
	for value, want := range map[string]bool{"": true, "on": true, "true": true, "off": false, "OFF": false, "false": false, "0": false} {
		t.Setenv("FLOW_WORKSPACE_TUTORIAL", value)
		loaded, err := Load()
		if err != nil || loaded.WorkspaceTutorial != want {
			t.Fatalf("FLOW_WORKSPACE_TUTORIAL=%q: tutorial=%v err=%v, want %v", value, loaded.WorkspaceTutorial, err, want)
		}
	}
}

func TestRedisResultArtifactsOptIn(t *testing.T) {
	t.Setenv("FLOW_REDIS_CACHE", "on")
	t.Setenv("FLOW_REDIS_CACHE_VIEWER", "")
	t.Setenv("FLOW_REDIS_CACHE_SYNC_PAGE", "")
	loaded, err := Load()
	if err != nil || loaded.Redis.Cache.Disabled || loaded.Redis.Cache.Viewer || loaded.Redis.Cache.SyncPage {
		t.Fatalf("default Redis result artifacts: %+v, %v", loaded.Redis.Cache, err)
	}
	t.Setenv("FLOW_REDIS_CACHE_VIEWER", "true")
	t.Setenv("FLOW_REDIS_CACHE_SYNC_PAGE", "1")
	loaded, err = Load()
	if err != nil || loaded.Redis.Cache.Disabled || !loaded.Redis.Cache.Viewer || !loaded.Redis.Cache.SyncPage {
		t.Fatalf("opted-in Redis result artifacts: %+v, %v", loaded.Redis.Cache, err)
	}
}

func TestRedisResultCacheOptIn(t *testing.T) {
	for setting, disabled := range map[string]bool{"": true, "off": true, "0": true, "on": false, " TRUE ": false, "1": false} {
		t.Setenv("FLOW_REDIS_CACHE", setting)
		loaded, err := Load()
		if err != nil || loaded.Redis.Cache.Disabled != disabled {
			t.Fatalf("FLOW_REDIS_CACHE=%q: disabled=%v err=%v, want %v", setting, loaded.Redis.Cache.Disabled, err, disabled)
		}
	}
}

func TestAssetFallbackConfig(t *testing.T) {
	t.Setenv("FLOW_ASSET_PREVIOUS_PATH", "/app/web-previous")
	t.Setenv("FLOW_ASSET_SHARED_PATH", "/var/lib/flow-assets")
	t.Setenv("FLOW_ASSET_PEERS", "flow-peers.flow.svc:8080")
	t.Setenv("FLOW_ASSET_FALLBACK_URL", "https://cdn.example.com/flow, http://flow-blue:8080")
	loaded, err := Load()
	if err != nil || loaded.Assets.PreviousPath != "/app/web-previous" || loaded.Assets.SharedPath != "/var/lib/flow-assets" || loaded.Assets.SharedKeepReleases != DefaultAssetSharedKeepReleases || len(loaded.Assets.Peers) != 1 || len(loaded.Assets.FallbackURLs) != 2 {
		t.Fatalf("assets config = %#v, %v", loaded.Assets, err)
	}
	for name, value := range map[string]string{
		"FLOW_ASSET_SHARED_KEEP_RELEASES": "1",
		"FLOW_ASSET_PEERS":                "flow-peers",
		"FLOW_ASSET_FALLBACK_URL":         "ftp://cdn.example.com",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("%s=%s error = %v", name, value, err)
			}
		})
	}
	t.Setenv("FLOW_ASSET_FALLBACK_URL", "https://user:secret@cdn.example.com")
	if _, err := Load(); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("credentials in FLOW_ASSET_FALLBACK_URL: error = %v", err)
	}
}

func TestLoadRedisClusterValidation(t *testing.T) {
	t.Setenv("FLOW_REDIS_MODE", "cluster")
	t.Setenv("FLOW_REDIS_ADDRS", "redis-1:6379, redis-2:6379,redis-3:6379")
	t.Setenv("FLOW_DATABASE_DRIVER", "postgres")
	t.Setenv("FLOW_DATABASE_URL", "postgres://flow:flow@postgres/flow")
	loaded, err := Load()
	if err != nil || loaded.Redis.Mode != "cluster" || len(loaded.Redis.Addrs) != 3 || loaded.Redis.PoolSize != 40 {
		t.Fatalf("Redis cluster config = %#v, %v", loaded.Redis, err)
	}

	t.Setenv("FLOW_REDIS_DB", "1")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_REDIS_DB") {
		t.Fatalf("cluster DB validation error = %v", err)
	}
	t.Setenv("FLOW_REDIS_DB", "0")
	t.Setenv("FLOW_DATABASE_DRIVER", "sqlite")
	t.Setenv("FLOW_DATABASE_URL", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "SQLite") {
		t.Fatalf("Redis with SQLite validation error = %v", err)
	}
}

func TestLoadAgentValidation(t *testing.T) {
	t.Setenv("FLOW_AGENT_ENABLED", "true")
	t.Setenv("FLOW_AGENT_BASE_URL", "http://agent.example/v1")
	t.Setenv("FLOW_AGENT_MODEL", "flow-test")
	loaded, err := Load()
	if err != nil || !loaded.Agent.Enabled || loaded.Agent.Model != "flow-test" || loaded.Agent.Protocol != "openai-responses" {
		t.Fatalf("agent config = %#v, %v", loaded.Agent, err)
	}
	t.Setenv("FLOW_AGENT_PROTOCOL", "anthropic-messages")
	if loaded, err := Load(); err != nil || loaded.Agent.Protocol != "anthropic-messages" {
		t.Fatalf("Anthropic agent config = %#v, %v", loaded.Agent, err)
	}
	t.Setenv("FLOW_AGENT_PROTOCOL", "invalid")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_AGENT_PROTOCOL") {
		t.Fatalf("invalid agent protocol error = %v", err)
	}
	t.Setenv("FLOW_AGENT_PROTOCOL", "openai-responses")
	t.Setenv("FLOW_AGENT_REASONING_EFFORT", "Medium")
	if loaded, err := Load(); err != nil || loaded.Agent.ReasoningEffort != "medium" {
		t.Fatalf("reasoning effort config = %#v, %v", loaded.Agent, err)
	}
	t.Setenv("FLOW_AGENT_REASONING_EFFORT", "extreme")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_AGENT_REASONING_EFFORT") {
		t.Fatalf("invalid reasoning effort error = %v", err)
	}
}

func TestLoadAuthAndTelemetryValidation(t *testing.T) {
	t.Setenv("FLOW_AUTH_GOOGLE_ENABLED", "true")
	t.Setenv("FLOW_GOOGLE_CLIENT_ID", "")
	t.Setenv("FLOW_GOOGLE_CLIENT_SECRET", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_GOOGLE_CLIENT_ID") {
		t.Fatalf("Google validation error = %v", err)
	}
	t.Setenv("FLOW_AUTH_GOOGLE_ENABLED", "false")
	t.Setenv("FLOW_TELEMETRY_ENABLED", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "OTEL_EXPORTER_OTLP_ENDPOINT") {
		t.Fatalf("telemetry validation error = %v", err)
	}
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector:4318")
	loaded, err := Load()
	if err != nil || !loaded.Telemetry.Enabled || loaded.Telemetry.Endpoint == "" {
		t.Fatalf("telemetry config = %#v, %v", loaded.Telemetry, err)
	}
}

func TestLoadOIDCRoleMapping(t *testing.T) {
	t.Setenv("FLOW_OIDC_ROLE_CLAIM", "groups")
	t.Setenv("FLOW_OIDC_ROLE_MAPPING", "staff=admin,contractors:guest")
	t.Setenv("FLOW_OIDC_DEFAULT_ROLE", "member")
	loaded, err := Load()
	if err != nil || loaded.Auth.OIDC.RoleClaim != "groups" || loaded.Auth.OIDC.RoleMapping["staff"] != "admin" || loaded.Auth.OIDC.RoleMapping["contractors"] != "guest" || loaded.Auth.OIDC.DefaultRole != "member" {
		t.Fatalf("OIDC role mapping config = %#v, %v", loaded.Auth.OIDC, err)
	}
	t.Setenv("FLOW_OIDC_DEFAULT_ROLE", "superuser")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_OIDC_DEFAULT_ROLE") {
		t.Fatalf("invalid OIDC default role error = %v", err)
	}
}

func TestLoadWebSearchConfig(t *testing.T) {
	for _, key := range []string{"FLOW_WEB_SEARCH_PROVIDER", "FLOW_WEB_SEARCH_API_KEY", "FLOW_WEB_SEARCH_URL"} {
		t.Setenv(key, "")
	}
	loaded, err := Load()
	if err != nil || loaded.WebSearch.Enabled() || loaded.WebSearch.Provider != "" {
		t.Fatalf("default web search = %#v, %v", loaded.WebSearch, err)
	}
	t.Setenv("FLOW_WEB_SEARCH_PROVIDER", "Tavily")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_WEB_SEARCH_API_KEY") {
		t.Fatalf("tavily without key error = %v", err)
	}
	t.Setenv("FLOW_WEB_SEARCH_API_KEY", "tvly-test")
	if loaded, err := Load(); err != nil || loaded.WebSearch.Provider != "tavily" || loaded.WebSearch.APIKey != "tvly-test" || !loaded.WebSearch.Enabled() {
		t.Fatalf("tavily config = %#v, %v", loaded.WebSearch, err)
	}
	t.Setenv("FLOW_WEB_SEARCH_PROVIDER", "brave")
	if loaded, err := Load(); err != nil || loaded.WebSearch.Provider != "brave" {
		t.Fatalf("brave config = %#v, %v", loaded.WebSearch, err)
	}
	t.Setenv("FLOW_WEB_SEARCH_PROVIDER", "searxng")
	t.Setenv("FLOW_WEB_SEARCH_API_KEY", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_WEB_SEARCH_URL") {
		t.Fatalf("searxng without URL error = %v", err)
	}
	t.Setenv("FLOW_WEB_SEARCH_URL", "https://search.example.com/")
	if loaded, err := Load(); err != nil || loaded.WebSearch.URL != "https://search.example.com" {
		t.Fatalf("searxng config = %#v, %v", loaded.WebSearch, err)
	}
	t.Setenv("FLOW_WEB_SEARCH_URL", "ftp://search.example.com")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "http(s)") {
		t.Fatalf("non-http URL error = %v", err)
	}
	t.Setenv("FLOW_WEB_SEARCH_URL", "")
	t.Setenv("FLOW_WEB_SEARCH_PROVIDER", "google")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_WEB_SEARCH_PROVIDER") {
		t.Fatalf("unknown provider error = %v", err)
	}
}

func TestLoadTTSDefaultsFollowAgentProvider(t *testing.T) {
	for _, key := range []string{"FLOW_TTS_ENABLED", "FLOW_TTS_BASE_URL", "FLOW_TTS_API_KEY", "FLOW_TTS_MODEL", "FLOW_TTS_VOICE"} {
		t.Setenv(key, "")
	}
	t.Setenv("FLOW_AGENT_BASE_URL", "https://llm.example.test/v1/")
	t.Setenv("FLOW_AGENT_API_KEY", "agent-key")
	loaded, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.TTS.Enabled || loaded.TTS.BaseURL != "https://llm.example.test/v1" || loaded.TTS.APIKey != "agent-key" || loaded.TTS.Model != "gpt-4o-mini-tts" || loaded.TTS.Voice != "alloy" {
		t.Fatalf("TTS defaults = %#v", loaded.TTS)
	}
	t.Setenv("FLOW_TTS_ENABLED", "true")
	t.Setenv("FLOW_TTS_BASE_URL", "https://speech.example.test")
	t.Setenv("FLOW_TTS_API_KEY", "speech-key")
	t.Setenv("FLOW_TTS_VOICE", "nova")
	loaded, err = Load()
	if err != nil || !loaded.TTS.Enabled || loaded.TTS.BaseURL != "https://speech.example.test" || loaded.TTS.APIKey != "speech-key" || loaded.TTS.Voice != "nova" {
		t.Fatalf("TTS overrides = %#v, %v", loaded.TTS, err)
	}
	t.Setenv("FLOW_TTS_BASE_URL", "speech.example.test")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_TTS_BASE_URL") {
		t.Fatalf("invalid TTS URL error = %v", err)
	}
}

// The Agent key goes only to the Agent host: a speech endpoint elsewhere
// needs its own key, and without one Pulse audio is off with a warning.
func TestLoadTTSKeyFallsBackOnlyToTheAgentHost(t *testing.T) {
	for _, key := range []string{"FLOW_TTS_ENABLED", "FLOW_TTS_BASE_URL", "FLOW_TTS_API_KEY", "FLOW_TTS_MODEL", "FLOW_TTS_VOICE"} {
		t.Setenv(key, "")
	}
	t.Setenv("FLOW_AGENT_BASE_URL", "https://llm.example.test/v1")
	t.Setenv("FLOW_AGENT_API_KEY", "agent-key")
	t.Setenv("FLOW_TTS_ENABLED", "true")
	t.Setenv("FLOW_TTS_BASE_URL", "https://llm.example.test/v1/")
	loaded, err := Load()
	if err != nil || !loaded.TTS.Enabled || loaded.TTS.APIKey != "agent-key" || len(loaded.Warnings) != 0 {
		t.Fatalf("same host TTS = %#v %v %v", loaded.TTS, loaded.Warnings, err)
	}
	t.Setenv("FLOW_TTS_BASE_URL", "https://speech.example.test/v1")
	loaded, err = Load()
	if err != nil || loaded.TTS.Enabled || loaded.TTS.APIKey != "" || len(loaded.Warnings) != 1 || !strings.Contains(loaded.Warnings[0], "FLOW_TTS_API_KEY") {
		t.Fatalf("other host TTS without a key = %#v %v %v", loaded.TTS, loaded.Warnings, err)
	}
	t.Setenv("FLOW_TTS_API_KEY", "speech-key")
	loaded, err = Load()
	if err != nil || !loaded.TTS.Enabled || loaded.TTS.APIKey != "speech-key" || len(loaded.Warnings) != 0 {
		t.Fatalf("other host TTS with a key = %#v %v %v", loaded.TTS, loaded.Warnings, err)
	}
}

func TestLoadAgentRuntimeValidation(t *testing.T) {
	for _, key := range []string{"FLOW_DATABASE_DRIVER", "FLOW_DATABASE_URL", "FLOW_STORAGE_DRIVER", "FLOW_REDIS_MODE", "FLOW_AGENT_RUNTIME", "FLOW_AGENT_WORKER_SECRET", "FLOW_AGENT_WORKER_SECRET_FILE", "FLOW_AGENT_WORKSPACE_CONCURRENCY", "FLOW_AGENT_WORKER_CLAIM_TIMEOUT"} {
		t.Setenv(key, "")
	}
	loaded, err := Load()
	if err != nil || loaded.Agent.Runtime != AgentRuntimeInProcess || loaded.Agent.WorkerSecret != "" || loaded.Agent.WorkspaceRunConcurrency != 4 || loaded.Agent.WorkerClaimTimeout != 2*time.Minute {
		t.Fatalf("runtime defaults = %+v, %v", loaded.Agent, err)
	}
	t.Setenv("FLOW_AGENT_RUNTIME", "sidecar")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_AGENT_RUNTIME") {
		t.Fatalf("unknown runtime error = %v", err)
	}
	t.Setenv("FLOW_AGENT_RUNTIME", "worker")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_AGENT_WORKER_SECRET is required") {
		t.Fatalf("worker without secret error = %v", err)
	}
	t.Setenv("FLOW_AGENT_WORKER_SECRET", "short")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "at least 32") {
		t.Fatalf("short secret error = %v", err)
	}
	t.Setenv("FLOW_AGENT_WORKER_SECRET", strings.Repeat("s", 32))
	t.Setenv("FLOW_AGENT_WORKSPACE_CONCURRENCY", "2")
	if loaded, err := Load(); err != nil || loaded.Agent.Runtime != AgentRuntimeWorker || loaded.Agent.WorkspaceRunConcurrency != 2 {
		t.Fatalf("worker runtime = %+v, %v", loaded.Agent.Runtime, err)
	}
	t.Setenv("FLOW_AGENT_WORKER_CLAIM_TIMEOUT", "1s")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_AGENT_WORKER_CLAIM_TIMEOUT") {
		t.Fatalf("short claim timeout error = %v", err)
	}
	t.Setenv("FLOW_AGENT_WORKER_CLAIM_TIMEOUT", "5m")
	if loaded, err := Load(); err != nil || loaded.Agent.WorkerClaimTimeout != 5*time.Minute {
		t.Fatalf("claim timeout = %v, %v", loaded.Agent.WorkerClaimTimeout, err)
	}
}

func TestResolveAgentMediaKeyReuse(t *testing.T) {
	cases := []struct {
		name    string
		media   AgentMediaConfig
		wantURL string
		wantKey string
	}{
		{"defaults to agent", AgentMediaConfig{}, "https://agent.test/v1", "agent-key"},
		{"same url with slash", AgentMediaConfig{BaseURL: "https://agent.test/v1/"}, "https://agent.test/v1", "agent-key"},
		{"other url gets no key", AgentMediaConfig{BaseURL: "https://other.test/v1"}, "https://other.test/v1", ""},
		{"own key kept", AgentMediaConfig{BaseURL: "https://other.test/v1", APIKey: "media-key"}, "https://other.test/v1", "media-key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Config{}
			c.Agent.BaseURL = "https://agent.test/v1/"
			c.Agent.APIKey = "agent-key"
			c.Agent.Media = tc.media
			c.resolveAgentMedia()
			if c.Agent.Media.BaseURL != tc.wantURL || c.Agent.Media.APIKey != tc.wantKey {
				t.Errorf("got %q %q", c.Agent.Media.BaseURL, c.Agent.Media.APIKey)
			}
		})
	}
}

func TestAgentToolBudgetSettings(t *testing.T) {
	t.Setenv("FLOW_AGENT_MAX_TOOL_TURNS", "")
	t.Setenv("FLOW_AGENT_MAX_TOOL_CALLS", "")
	loaded, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Agent.MaxToolTurns != DefaultAgentMaxToolTurns || loaded.Agent.MaxToolCalls != DefaultAgentMaxToolCalls {
		t.Fatalf("defaults: %d turns, %d calls", loaded.Agent.MaxToolTurns, loaded.Agent.MaxToolCalls)
	}
	t.Setenv("FLOW_AGENT_MAX_TOOL_TURNS", "60")
	t.Setenv("FLOW_AGENT_MAX_TOOL_CALLS", "300")
	if loaded, err = Load(); err != nil || loaded.Agent.MaxToolTurns != 60 || loaded.Agent.MaxToolCalls != 300 {
		t.Fatalf("configured budget: %+v %v", loaded.Agent, err)
	}
	for _, budget := range [][2]string{{"3", "150"}, {"201", "300"}, {"40", "39"}, {"40", "2001"}} {
		t.Setenv("FLOW_AGENT_MAX_TOOL_TURNS", budget[0])
		t.Setenv("FLOW_AGENT_MAX_TOOL_CALLS", budget[1])
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "FLOW_AGENT_MAX_TOOL_") {
			t.Fatalf("%s turns, %s calls must be rejected: %v", budget[0], budget[1], err)
		}
	}
}

// A number too large for an int keeps its size (the largest int) instead of
// silently falling back to the default; on 32-bit builds that is any value
// from 2^31, such as a 4 GiB cache.
func TestIntegerTooLargeForAnInt(t *testing.T) {
	t.Setenv("FLOW_TEST_INTEGER", "99999999999999999999")
	if got := integer("FLOW_TEST_INTEGER", 7); got != math.MaxInt {
		t.Fatalf("overflow = %d, want %d", got, math.MaxInt)
	}
	t.Setenv("FLOW_TEST_INTEGER", "-99999999999999999999")
	if got := integer("FLOW_TEST_INTEGER", 7); got != math.MinInt {
		t.Fatalf("underflow = %d, want %d", got, math.MinInt)
	}
	for _, value := range []string{"", "many", "1.5"} {
		t.Setenv("FLOW_TEST_INTEGER", value)
		if got := integer("FLOW_TEST_INTEGER", 7); got != 7 {
			t.Fatalf("%q = %d, want the fallback", value, got)
		}
	}
	t.Setenv("FLOW_TEST_INTEGER", " 42 ")
	if got := integer("FLOW_TEST_INTEGER", 7); got != 42 {
		t.Fatalf("42 = %d", got)
	}
}
