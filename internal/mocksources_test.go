package app

import (
	"context"
	"testing"

	"github.com/pfisterer/role-provider-service/internal/storage"
	syncp "github.com/pfisterer/role-provider-service/internal/sync"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// A development start with mock data and no SYNC_SOURCES configures the two sources the mock data seeds: both count as configured, nothing about them is changed, and the start warns about no left-over source. With SYNC_SOURCES set, that configuration is used as it is.
func TestMockDataSourcesAreConfigured(t *testing.T) {
	t.Setenv("API_TOKENS", "read-token")
	t.Setenv("DB_ADD_MOCK_DATA", "true")
	t.Setenv("SYNC_SOURCES", "")
	cfg, err := loadAppConfiguration()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store := storage.NewMemoryStore(zap.NewNop().Sugar())
	if err := storage.SeedMockData(ctx, store, zap.NewNop().Sugar()); err != nil {
		t.Fatal(err)
	}
	core, logs := observer.New(zapcore.InfoLevel)
	ids, err := syncp.ApplySourceConfigs(ctx, store, cfg.SyncSources, zap.New(core).Sugar())
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 {
		t.Errorf("configured sources = %v", ids)
	}
	if n := logs.FilterLevelExact(zapcore.WarnLevel).Len(); n != 0 {
		t.Errorf("%d warnings: %v", n, logs.All())
	}
	if n := logs.FilterMessage("updating configured source").Len() + logs.FilterMessage("created configured source").Len(); n != 0 {
		t.Errorf("the seeded sources were changed or duplicated: %v", logs.All())
	}

	t.Setenv("SYNC_SOURCES", `[{"name":"dualis","type":"csv"}]`)
	if cfg, err := loadAppConfiguration(); err != nil || len(cfg.SyncSources) != 1 {
		t.Errorf("an explicit configuration: %+v %v", cfg.SyncSources, err)
	}
}
