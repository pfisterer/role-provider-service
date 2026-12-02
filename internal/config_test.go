package app

import (
	"strings"
	"testing"
)

// A typo in DB_TYPE must not start a service on an empty in-memory store that forgets every write.
func TestUnknownDBTypeIsAnError(t *testing.T) {
	t.Setenv("API_TOKENS", "read-token")
	for _, typ := range []string{"postgress", "Postgres", "sqlite"} {
		t.Setenv("DB_TYPE", typ)
		if _, err := loadAppConfiguration(); err == nil || !strings.Contains(err.Error(), "DB_TYPE") {
			t.Errorf("%q: got %v", typ, err)
		}
	}
	for _, typ := range []string{"memory", "postgres"} {
		t.Setenv("DB_TYPE", typ)
		if _, err := loadAppConfiguration(); err != nil {
			t.Errorf("%q: %v", typ, err)
		}
	}
}

func TestSourceUploadTokens(t *testing.T) {
	t.Setenv("API_TOKENS", "read-token")

	t.Setenv("SOURCE_UPLOAD_TOKENS", "dualis=upload-1, other = upload-2")
	cfg, err := loadAppConfiguration()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.SourceUploadTokens) != 2 || cfg.SourceUploadTokens[0].Source != "dualis" || cfg.SourceUploadTokens[1].Token != "upload-2" {
		t.Errorf("got %+v", cfg.SourceUploadTokens)
	}

	t.Setenv("API_RESOLVE_TOKENS", "resolve-token")
	for _, bad := range []string{"dualis", "=upload-1", "dualis=", "dualis=read-token", "dualis=resolve-token", "a=same,b=same"} {
		t.Setenv("SOURCE_UPLOAD_TOKENS", bad)
		if _, err := loadAppConfiguration(); err == nil || !strings.Contains(err.Error(), "SOURCE_UPLOAD_TOKENS") {
			t.Errorf("%q: got %v", bad, err)
		}
	}
}

// A resolve token is read from API_RESOLVE_TOKENS and may not double as a read token, which would silently widen it.
func TestResolveTokens(t *testing.T) {
	t.Setenv("API_TOKENS", "read-token")

	t.Setenv("API_RESOLVE_TOKENS", "resolve-1, resolve-2")
	cfg, err := loadAppConfiguration()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.APIResolveTokens) != 2 || cfg.APIResolveTokens[1] != "resolve-2" {
		t.Errorf("got %+v", cfg.APIResolveTokens)
	}

	for _, bad := range []string{"read-token", "resolve-1,read-token"} {
		t.Setenv("API_RESOLVE_TOKENS", bad)
		if _, err := loadAppConfiguration(); err == nil || !strings.Contains(err.Error(), "API_RESOLVE_TOKENS") {
			t.Errorf("%q: got %v", bad, err)
		}
	}
}

// The dev sign-in only exists in development mode and never next to a real identity provider; anything else refuses to start instead of ignoring the variable.
func TestDevAuthUser(t *testing.T) {
	t.Setenv("API_TOKENS", "read-token")
	t.Setenv("DEV_AUTH_USER", " Root.Admin@uni.example ")

	t.Setenv("API_MODE", "production")
	if _, err := loadAppConfiguration(); err == nil || !strings.Contains(err.Error(), "DEV_AUTH_USER") {
		t.Errorf("production: got %v", err)
	}

	t.Setenv("API_MODE", "development")
	cfg, err := loadAppConfiguration()
	if err != nil || cfg.DevAuthUser != "root.admin@uni.example" {
		t.Errorf("development: %q %v", cfg.DevAuthUser, err)
	}

	t.Setenv("OIDC_ISSUER_URL", "https://sso.example/realms/main")
	t.Setenv("OIDC_CLIENT_ID", "ui")
	if _, err := loadAppConfiguration(); err == nil || !strings.Contains(err.Error(), "DEV_AUTH_USER") {
		t.Errorf("with OIDC: got %v", err)
	}
}

// Write tokens are gone; a deployment that still sets API_WRITE_TOKENS starts anyway, and its value is no token here.
func TestWriteTokensAreIgnored(t *testing.T) {
	t.Setenv("API_TOKENS", "read-token")
	t.Setenv("API_WRITE_TOKENS", "write-token")
	t.Setenv("SOURCE_UPLOAD_TOKENS", "dualis=write-token")
	t.Setenv("API_RESOLVE_TOKENS", "write-token-2")
	if _, err := loadAppConfiguration(); err != nil {
		t.Errorf("API_WRITE_TOKENS set: %v", err)
	}
}

// SYNC_SOURCES is a JSON list; a misspelt key, a malformed source or a source that is also to be adopted stops the start.
func TestSyncSources(t *testing.T) {
	t.Setenv("API_TOKENS", "read-token")
	t.Setenv("SYNC_SOURCES", `[{"id":"7a86a42b-1f1b-4660-a4c4-d7fe41d1fb86","name":"dualis","type":"csv","reserved_names":["dualis-*"]},{"name":"ad","type":"ldif","dn_email_regexp":"mail=([^,]+)"}]`)
	cfg, err := loadAppConfiguration()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.SyncSources) != 2 || cfg.SyncSources[0].ID.String() != "7a86a42b-1f1b-4660-a4c4-d7fe41d1fb86" || cfg.SyncSources[0].ReservedNames[0] != "dualis-*" || cfg.SyncSources[1].DNEmailRegexp != "mail=([^,]+)" {
		t.Errorf("got %+v", cfg.SyncSources)
	}

	t.Setenv("ADOPT_SOURCES", "dualis")
	if _, err := loadAppConfiguration(); err == nil || !strings.Contains(err.Error(), "ADOPT_SOURCES") {
		t.Errorf("configured and adopted: %v", err)
	}
	t.Setenv("ADOPT_SOURCES", "")

	for _, bad := range []string{`{"name":"dualis"}`, `[{"name":"dualis","type":"csv","reserved":["x"]}]`, `[{"name":"dualis","type":"csv","id":""}]`, `[{"name":"dualis","type":"keycloak"}]`, `[`} {
		t.Setenv("SYNC_SOURCES", bad)
		if _, err := loadAppConfiguration(); err == nil || !strings.Contains(err.Error(), "SYNC_SOURCES") {
			t.Errorf("%s: %v", bad, err)
		}
	}
	t.Setenv("SYNC_SOURCES", " ")
	if cfg, err := loadAppConfiguration(); err != nil || len(cfg.SyncSources) != 0 {
		t.Errorf("empty: %+v %v", cfg.SyncSources, err)
	}
}
