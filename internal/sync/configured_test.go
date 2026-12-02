package sync

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pfisterer/role-provider-service/internal/common"
	"github.com/pfisterer/role-provider-service/internal/storage"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// Malformed or ambiguous configurations are refused before anything is stored.
func TestValidateSourceConfigs(t *testing.T) {
	id := uuid.New()
	for name, cfgs := range map[string][]SourceConfig{
		"bad name":            {{Name: "a=b", Type: "csv"}},
		"empty name":          {{Name: " ", Type: "csv"}},
		"keycloak type":       {{Name: "kc", Type: "keycloak"}},
		"no type":             {{Name: "kurse"}},
		"name twice":          {{Name: "kurse", Type: "csv"}, {Name: "Kurse", Type: "ldif", DNEmailRegexp: "mail=([^,]+)"}},
		"id twice":            {{ID: id, Name: "a", Type: "csv"}, {ID: id, Name: "b", Type: "csv"}},
		"regexp on csv":       {{Name: "kurse", Type: "csv", DNEmailRegexp: "mail=([^,]+)"}},
		"ldif without regexp": {{Name: "ad", Type: "ldif"}},
		"regexp no capture":   {{Name: "ad", Type: "ldif", DNEmailRegexp: "mail=[^,]+"}},
		"bad reserved name":   {{Name: "kurse", Type: "csv", ReservedNames: []string{"a,b"}}},
	} {
		if _, err := ValidateSourceConfigs(cfgs); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	got, err := ValidateSourceConfigs([]SourceConfig{{Name: " dualis ", Type: "CSV", ReservedNames: []string{"group:Dualis-*", " ", "dualis-*"}}})
	if err != nil || got[0].Name != "dualis" || got[0].Type != "csv" || !slices.Equal(got[0].ReservedNames, []string{"dualis-*"}) {
		t.Errorf("normalized: %+v %v", got, err)
	}
}

// An existing source is taken over by its ID (or name) with everything it has: groups, memberships, sync status; only settings that differ are written, a schedule of an older version is cleared, and a source no longer configured stays with a warning.
func TestApplySourceConfigs(t *testing.T) {
	ctx := context.Background()
	core, logs := observer.New(zapcore.InfoLevel)
	log := zap.New(core).Sugar()
	store := storage.NewMemoryStore(log)
	relations, _ := common.NewRelations(nil)
	engine := NewEngine(store, relations, defaultKinds, log)

	dualis := &common.Source{ID: uuid.New(), Name: "dualis", Type: common.SourceTypeCSV, ReservedNames: []string{"dualis-*"}}
	old := &common.Source{ID: uuid.New(), Name: "alt", Type: common.SourceTypeCSV, Schedule: "0 3 * * *"}
	for _, s := range []*common.Source{dualis, old} {
		if err := store.CreateSource(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := engine.RunSync(ctx, dualis.ID, []byte("group,member\ndualis-ma-tmb26a,anna@x\n")); err != nil {
		t.Fatal(err)
	}
	before, _ := store.GetSource(ctx, dualis.ID)

	cfgs, err := ValidateSourceConfigs([]SourceConfig{
		{ID: dualis.ID, Name: "dualis", Type: "csv", ReservedNames: []string{"dualis-*"}},
		{Name: "ad", Type: "ldif", DNEmailRegexp: "mail=([^,]+)", ReservedNames: []string{"ad-*"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ids, err := ApplySourceConfigs(ctx, store, cfgs, log)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] != dualis.ID {
		t.Fatalf("ids: %v", ids)
	}
	after, _ := store.GetSource(ctx, dualis.ID)
	if after.Name != "dualis" || after.LastSyncStatus != before.LastSyncStatus || after.LastSyncedAt == nil || !after.LastSyncedAt.Equal(*before.LastSyncedAt) || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("an unchanged source was rewritten: %+v → %+v", before, after)
	}
	if toks, _ := store.GetUserTokens(ctx, "anna@x"); !slices.Contains(toks, "group:dualis-ma-tmb26a") {
		t.Errorf("the source lost its memberships: %v", toks)
	}
	ad, err := store.GetSource(ctx, ids[1])
	if err != nil || ad.Type != common.SourceTypeLDIF || ad.DNEmailRegexp != "mail=([^,]+)" || !slices.Equal(ad.ReservedNames, []string{"ad-*"}) {
		t.Errorf("created: %+v %v", ad, err)
	}
	if got, _ := store.GetSource(ctx, old.ID); got == nil || got.Schedule != "0 3 * * *" {
		t.Errorf("an unconfigured source was changed: %+v", got)
	}
	if n := logs.FilterMessageSnippet("not in the configuration").FilterField(zap.String("source", "alt")).Len(); n != 1 {
		t.Errorf("warned %d times about the unconfigured source", n)
	}

	// The ID is the identity: a new name renames, a new reserved name is written, a stored schedule is cleared. Found by name, the ID stays.
	time.Sleep(2 * time.Millisecond)
	cfgs, _ = ValidateSourceConfigs([]SourceConfig{
		{ID: dualis.ID, Name: "dualis-neu", Type: "csv", ReservedNames: []string{"dualis-*", "kurs-*"}},
		{Name: "AD", Type: "ldif", DNEmailRegexp: "mail=([^,]+)", ReservedNames: []string{"ad-*"}},
		{Name: "alt", Type: "csv"},
	})
	ids2, err := ApplySourceConfigs(ctx, store, cfgs, log)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids2, []uuid.UUID{dualis.ID, ad.ID, old.ID}) {
		t.Errorf("ids: %v, want %v", ids2, []uuid.UUID{dualis.ID, ad.ID, old.ID})
	}
	if got, _ := store.GetSource(ctx, dualis.ID); got.Name != "dualis-neu" || len(got.ReservedNames) != 2 || got.LastSyncStatus != before.LastSyncStatus {
		t.Errorf("renamed: %+v", got)
	}
	if got, _ := store.GetSource(ctx, ad.ID); got.Name != "AD" {
		t.Errorf("found by name: %+v", got)
	}
	if got, _ := store.GetSource(ctx, old.ID); got.Schedule != "" {
		t.Errorf("schedule not cleared: %+v", got)
	}
}

// Whatever would change a source's identity or collide with another source stops the start instead.
func TestApplySourceConfigsRefuses(t *testing.T) {
	ctx := context.Background()
	log := zap.NewNop().Sugar()
	store := storage.NewMemoryStore(log)
	relations, _ := common.NewRelations(nil)
	engine := NewEngine(store, relations, defaultKinds, log)
	local := &common.Source{ID: uuid.New(), Name: "ZWR", Type: common.SourceTypeLocal}
	dualis := &common.Source{ID: uuid.New(), Name: "dualis", Type: common.SourceTypeCSV}
	other := &common.Source{ID: uuid.New(), Name: "other", Type: common.SourceTypeCSV}
	for _, s := range []*common.Source{local, dualis, other} {
		if err := store.CreateSource(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := engine.RunSync(ctx, other.ID, []byte("group,member\nwwi23seb,anna@x\n")); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]SourceConfig{
		"name of another id":      {ID: uuid.New(), Name: "dualis", Type: "csv"},
		"rename onto another":     {ID: dualis.ID, Name: "other", Type: "csv"},
		"type changes":            {Name: "dualis", Type: "ldif", DNEmailRegexp: "mail=([^,]+)"},
		"the local source":        {Name: "zwr", Type: "csv"},
		"reserves others' groups": {Name: "dualis", Type: "csv", ReservedNames: []string{"wwi*"}},
		"new, reserves others'":   {Name: "neu", Type: "csv", ReservedNames: []string{"wwi*"}},
	} {
		cfgs, err := ValidateSourceConfigs([]SourceConfig{c})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := ApplySourceConfigs(ctx, store, cfgs, log); err == nil {
			t.Errorf("%s: accepted", name)
		} else if !strings.Contains(err.Error(), "source") {
			t.Errorf("%s: %v", name, err)
		}
	}
	sources, _ := store.ListSources(ctx)
	if len(sources) != 3 {
		t.Errorf("sources: %+v", sources)
	}
	if got, _ := store.GetSource(ctx, dualis.ID); got.Name != "dualis" || got.Type != common.SourceTypeCSV || len(got.ReservedNames) != 0 {
		t.Errorf("dualis changed: %+v", got)
	}
}
