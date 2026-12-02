package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/joho/godotenv"
	"github.com/pfisterer/cloud-self-service-golib/envconf"
	"github.com/pfisterer/role-provider-service/internal/common"
	"github.com/pfisterer/role-provider-service/internal/storage"
	syncp "github.com/pfisterer/role-provider-service/internal/sync"
	"github.com/pfisterer/role-provider-service/internal/webserver"
)

// AppConfiguration is the top-level service configuration.
type AppConfiguration struct {
	// DBType selects the storage backend: "memory" (default) or "postgres".
	DBType string `json:"db_type"`
	// DBConnectionString is the DSN for the PostgreSQL database (only used when DBType is "postgres").
	DBConnectionString string `json:"db_connection_string"`
	// DBAddMockData seeds the store with development mock data on startup.
	DBAddMockData bool `json:"db_add_mock_data"`
	// API bind address, e.g. ":8085".
	GinBindString string `json:"gin_bind_string"`
	// DevMode enables debug logging and disables HTTP caching.
	DevMode bool `json:"dev_mode"`
	// APITokens are the READ-ONLY Bearer tokens: they may query the graph but
	// not change it. Consumers (openstack-management-api, …) get one of these.
	APITokens []string `json:"api_tokens"`
	// APIResolveTokens may call only the read routes the consuming services need — a person's tokens, group and user search, a group's members, the relations — and nothing else (API_RESOLVE_TOKENS). A consumer holding one cannot read sync sources, their logs or how groups are maintained.
	APIResolveTokens []string `json:"api_resolve_tokens"`
	// SourceUploadTokens each let their holder upload to one sync source and do nothing else (SOURCE_UPLOAD_TOKENS, "<source>=<token>,…"), for a sync server outside the cluster: it may neither read the graph nor reach another source.
	SourceUploadTokens []webserver.SourceUploadToken `json:"-"`
	// CORSAllowedOrigins lists the exact browser origins allowed to call this
	// API cross-origin. Empty (the default) allows none, which is correct here:
	// the consumers are services carrying an API token, not browsers.
	CORSAllowedOrigins []string `json:"cors_allowed_origins"`
	// ServiceTimeoutSeconds is the per-request context timeout.
	ServiceTimeoutSeconds int `json:"service_timeout_seconds"`
	// MaxResponseLimit is the global upper bound on paginated list endpoints (default 50).
	MaxResponseLimit int `json:"max_response_limit"`
	// GroupCacheRefreshSeconds is the background DRIFT-BACKSTOP interval of the
	// in-memory group search cache (default 600). The cache is refreshed
	// event-driven — on startup, after every sync, and after manual group
	// create/update/delete — so this ticker only guards against a missed/failed
	// event. <= 0 disables it entirely (pure event-driven).
	GroupCacheRefreshSeconds int `json:"group_cache_refresh_seconds"`
	// GroupRelations lists the relations a group can carry besides "member",
	// which is always there (e.g. "dozent,studierende"). An import or API call
	// with any other relation is refused rather than silently dropped.
	GroupRelations []string `json:"group_relations"`
	// GroupKinds is the vocabulary of group kinds (GROUP_KINDS, default common.DefaultGroupKinds): what a sync source, the keycloak mapping or an admin may say a group is. An import or API call with any other kind is refused rather than silently dropped.
	GroupKinds []string `json:"group_kinds"`
	// TrustedProxies are the reverse proxies (addresses or CIDRs) whose X-Forwarded-For is believed for the client IP in the logs. Empty (the default) trusts none.
	TrustedProxies []string `json:"trusted_proxies"`
	// Keycloak configures the Keycloak source; an empty RealmURL disables it.
	Keycloak KeycloakConfig `json:"keycloak"`
	// LocalSourceName is the name of the source that holds the groups maintained here, shown next to them ("wwi23seb (ZWR)").
	LocalSourceName string `json:"local_source_name"`
	// SyncSources are the CSV and LDIF sources (SYNC_SOURCES, a JSON list): created at startup if missing, brought to these settings if not, found by ID if one is given, else by name. Like the keycloak and the local source they come from the deployment only; nobody creates, changes or deletes them through the API.
	SyncSources []syncp.SourceConfig `json:"sync_sources"`
	// AdoptSources names CSV/LDIF sources whose groups and memberships pass to the local source at startup, after which the source is deleted. Once done there is nothing left to adopt, so the setting can stay until it is removed.
	AdoptSources []string `json:"adopt_sources"`
	// OIDC verifies the people who maintain groups through the self-service UI; an empty IssuerURL leaves /v1/manage out.
	OIDC OIDCConfig `json:"oidc"`
	// AdminTokens maintain every local group, create and delete groups, and may act on behalf of another person (e.g. group:root-admin).
	AdminTokens []string `json:"admin_tokens"`
	// DevAuthUser is the development sign-in for /v1/manage (DEV_AUTH_USER): a request without an Authorization header is this person, other people are reached with X-Act-As as in production. Only with API_MODE=development and without OIDC; anything else refuses to start.
	DevAuthUser string `json:"dev_auth_user,omitempty"`
}

// OIDCConfig is the identity provider whose ID tokens /v1/manage accepts — the one the self-service UI signs people in with.
type OIDCConfig struct {
	IssuerURL string `json:"issuer_url"`
	ClientID  string `json:"client_id"`
	// JWKSURL, if set, spares the service from reaching the provider at startup (see oidcauth).
	JWKSURL string `json:"jwks_url"`
}

// KeycloakConfig is the connection to Keycloak and the rules that turn user
// attributes into groups (see internal/keycloak).
type KeycloakConfig struct {
	// RealmURL is the realm's issuer URL, e.g. https://sso.example/realms/main.
	RealmURL string `json:"realm_url"`
	ClientID string `json:"client_id"`
	// ClientSecret is the service account's secret; it needs
	// realm-management/view-users and nothing else.
	ClientSecret string `json:"-"`
	// Mapping is the JSON of keycloak.Mapping.
	Mapping string `json:"mapping"`
	// SyncSchedule is the cron schedule of the full read.
	SyncSchedule string `json:"sync_schedule"`
}

// loadAppConfiguration reads config from an optional .env file and environment variables.
func loadAppConfiguration() (AppConfiguration, error) {
	if _, err := os.Stat(".env"); err == nil {
		if err := godotenv.Overload(".env"); err != nil {
			return AppConfiguration{}, fmt.Errorf("failed to load .env: %w", err)
		}
	}

	tokens := envconf.StringSlice("API_TOKENS", nil)
	if len(tokens) == 0 {
		return AppConfiguration{}, fmt.Errorf("API_TOKENS must be set (comma-separated list of valid bearer tokens)")
	}

	cfg := AppConfiguration{
		DBType:                   envconf.String("DB_TYPE", "memory"),
		DBConnectionString:       envconf.String("DB_CONNECTION_STRING", "host=localhost user=postgres password=postgres dbname=group_auth_service port=5432 sslmode=disable TimeZone=UTC"),
		DBAddMockData:            envconf.String("DB_ADD_MOCK_DATA", "false") == "true",
		GinBindString:            envconf.String("API_BIND", ":8085"),
		DevMode:                  envconf.String("API_MODE", "production") == "development",
		APITokens:                tokens,
		APIResolveTokens:         envconf.StringSlice("API_RESOLVE_TOKENS", nil),
		CORSAllowedOrigins:       envconf.StringSlice("CORS_ALLOWED_ORIGINS", nil),
		ServiceTimeoutSeconds:    envconf.Int("SERVICE_TIMEOUT_SECONDS", 30),
		MaxResponseLimit:         envconf.Int("MAX_RESPONSE_LIMIT", 50),
		GroupCacheRefreshSeconds: envconf.Int("GROUP_CACHE_REFRESH_SECONDS", 600),
		GroupRelations:           envconf.StringSlice("GROUP_RELATIONS", nil),
		GroupKinds:               envconf.StringSlice("GROUP_KINDS", common.DefaultGroupKinds),
		TrustedProxies:           envconf.StringSlice("TRUSTED_PROXIES", nil),
		Keycloak: KeycloakConfig{
			RealmURL:     envconf.String("KEYCLOAK_REALM_URL", ""),
			ClientID:     envconf.String("KEYCLOAK_CLIENT_ID", ""),
			ClientSecret: envconf.String("KEYCLOAK_CLIENT_SECRET", ""),
			Mapping:      envconf.String("KEYCLOAK_MAPPING", ""),
			SyncSchedule: envconf.String("KEYCLOAK_SYNC_SCHEDULE", "*/15 * * * *"),
		},
		LocalSourceName: envconf.String("LOCAL_SOURCE_NAME", "local"),
		AdoptSources:    envconf.StringSlice("ADOPT_SOURCES", nil),
		OIDC: OIDCConfig{
			IssuerURL: envconf.String("OIDC_ISSUER_URL", ""),
			ClientID:  envconf.String("OIDC_CLIENT_ID", ""),
			JWKSURL:   envconf.String("OIDC_JWKS_URL", ""),
		},
		AdminTokens: envconf.StringSlice("ADMIN_TOKENS", nil),
		DevAuthUser: common.NormalizeID(envconf.String("DEV_AUTH_USER", "")),
	}
	// A resolve token that is also a read token would silently be the wider one, so the narrowing it is configured for would not hold.
	for _, t := range cfg.APIResolveTokens {
		if slices.Contains(cfg.APITokens, t) {
			return AppConfiguration{}, fmt.Errorf("API_RESOLVE_TOKENS: a resolve token is also a read token")
		}
	}
	syncSources, err := parseSyncSources(envconf.String("SYNC_SOURCES", ""))
	if err != nil {
		return AppConfiguration{}, fmt.Errorf("SYNC_SOURCES: %w", err)
	}
	// The mock data seeds two sources; without a configuration of its own a development start configures exactly those, so they behave like a deployment's sources instead of being reported as left over.
	if cfg.DBAddMockData && len(syncSources) == 0 {
		if syncSources, err = syncp.ValidateSourceConfigs(mockSyncSources()); err != nil {
			return AppConfiguration{}, fmt.Errorf("mock sources: %w", err)
		}
	}
	cfg.SyncSources = syncSources
	// Adopting a source deletes it, configuring it keeps it: both at once is a contradiction, not an order of operations.
	for _, name := range cfg.AdoptSources {
		if slices.ContainsFunc(syncSources, func(c syncp.SourceConfig) bool { return strings.EqualFold(c.Name, name) }) {
			return AppConfiguration{}, fmt.Errorf("source %q is in both SYNC_SOURCES and ADOPT_SOURCES", name)
		}
	}
	uploadTokens, err := parseSourceUploadTokens(envconf.StringSlice("SOURCE_UPLOAD_TOKENS", nil), cfg.APITokens, cfg.APIResolveTokens)
	if err != nil {
		return AppConfiguration{}, fmt.Errorf("SOURCE_UPLOAD_TOKENS: %w", err)
	}
	cfg.SourceUploadTokens = uploadTokens
	// An unknown backend is a typo, and falling back to the in-memory store would start a service that answers from empty data and forgets every write.
	if cfg.DBType != "memory" && cfg.DBType != "postgres" {
		return AppConfiguration{}, fmt.Errorf("DB_TYPE must be \"memory\" or \"postgres\", got %q", cfg.DBType)
	}
	if _, err := common.NewRelations(cfg.GroupRelations); err != nil {
		return AppConfiguration{}, fmt.Errorf("GROUP_RELATIONS: %w", err)
	}
	if _, err := common.NewKinds(cfg.GroupKinds); err != nil {
		return AppConfiguration{}, fmt.Errorf("GROUP_KINDS: %w", err)
	}
	if cfg.OIDC.IssuerURL != "" && cfg.OIDC.ClientID == "" {
		return AppConfiguration{}, fmt.Errorf("OIDC_CLIENT_ID must be set with OIDC_ISSUER_URL")
	}
	// Refused rather than ignored: a dev sign-in in a real deployment would make every request without a bearer a person, and quietly ignoring the variable would hide that somebody tried.
	if cfg.DevAuthUser != "" && !cfg.DevMode {
		return AppConfiguration{}, fmt.Errorf("DEV_AUTH_USER is only allowed with API_MODE=development")
	}
	if cfg.DevAuthUser != "" && cfg.OIDC.IssuerURL != "" {
		return AppConfiguration{}, fmt.Errorf("DEV_AUTH_USER and OIDC_ISSUER_URL exclude each other: the dev sign-in is for running locally without an identity provider")
	}
	for i, t := range cfg.AdminTokens {
		// Compared with resolved tokens, which are lowercase.
		cfg.AdminTokens[i] = common.NormalizeID(t)
	}

	return cfg, nil
}

// mockSyncSources are the sources storage.SeedMockData creates, as SYNC_SOURCES would name them.
func mockSyncSources() []syncp.SourceConfig {
	return []syncp.SourceConfig{
		{Name: storage.MockSourceCSV, Type: common.SourceTypeCSV},
		{Name: storage.MockSourceLDIF, Type: common.SourceTypeLDIF, DNEmailRegexp: storage.MockSourceDNEmailRegexp},
	}
}

// parseSyncSources reads the JSON list of SYNC_SOURCES; empty means none. Unknown keys are refused, so a misspelt setting is an error rather than a default.
func parseSyncSources(raw string) ([]syncp.SourceConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	var cfgs []syncp.SourceConfig
	if err := dec.Decode(&cfgs); err != nil {
		return nil, fmt.Errorf("not a JSON list of sources: %w", err)
	}
	return syncp.ValidateSourceConfigs(cfgs)
}

// parseSourceUploadTokens reads "<source>=<token>" entries. A token that is also a read or resolve token would be both at once, and one shared by two sources would open both, so either is refused.
func parseSourceUploadTokens(entries []string, otherTokens ...[]string) ([]webserver.SourceUploadToken, error) {
	other := map[string]bool{}
	for _, set := range otherTokens {
		for _, t := range set {
			other[t] = true
		}
	}
	seen := map[string]bool{}
	var out []webserver.SourceUploadToken
	for _, e := range entries {
		source, token, ok := strings.Cut(e, "=")
		source, token = strings.TrimSpace(source), strings.TrimSpace(token)
		if !ok || source == "" || token == "" {
			return nil, fmt.Errorf("entry %d is not <source>=<token>", len(out)+1)
		}
		if other[token] {
			return nil, fmt.Errorf("the token for source %q is also a read or resolve token", source)
		}
		if seen[token] {
			return nil, fmt.Errorf("the token for source %q is used for another source too", source)
		}
		seen[token] = true
		out = append(out, webserver.SourceUploadToken{Source: source, Token: token})
	}
	return out, nil
}
