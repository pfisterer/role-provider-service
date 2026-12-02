package sync

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/pfisterer/role-provider-service/internal/common"
	"github.com/pfisterer/role-provider-service/internal/storage"
	"go.uber.org/zap"
)

// The optional columns kind and display_name belong to the group, like the description: the last non-empty value wins, an empty cell takes nothing away.
func TestParseCSV_KindAndDisplayName(t *testing.T) {
	const in = `group,member,description,relation,kind,display_name
dualis-ma-wwi23seb,anna@dhbw.de,Kurs MA-WWI23SEB,studierende,kurs,MA-WWI23SEB
dualis-ma-wwi23seb,ben@dhbw.de,,studierende,,
dualis-orga-ma-w-wi,group:dualis-ma-wwi23seb#studierende,,studierende,Studiengang,Wirtschaftsinformatik (MA-W-WI)
plain,carla@dhbw.de,,,,
`
	tuples, meta, err := ParseCSV(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(tuples) != 4 {
		t.Fatalf("tuples = %v", tuples)
	}
	want := map[string]common.GroupMeta{
		"dualis-ma-wwi23seb":  {DisplayName: "MA-WWI23SEB", Description: "Kurs MA-WWI23SEB", Kind: "kurs"},
		"dualis-orga-ma-w-wi": {DisplayName: "Wirtschaftsinformatik (MA-W-WI)", Kind: "studiengang"},
		"plain":               {},
	}
	for id, w := range want {
		if meta[id] != w {
			t.Errorf("meta[%s] = %+v, want %+v", id, meta[id], w)
		}
	}
}

// Two kinds for one group contradict each other; the file is refused rather than one of them picked.
func TestParseCSV_ConflictingKinds(t *testing.T) {
	const in = "group,member,kind\nx,anna@dhbw.de,kurs\nx,ben@dhbw.de,studiengang\n"
	if _, _, err := ParseCSV(strings.NewReader(in)); err == nil || !strings.Contains(err.Error(), "line 3") {
		t.Fatalf("expected the conflict to be refused with its line, got %v", err)
	}
}

func groupOf(t *testing.T, store storage.Store, id string) *common.Group {
	t.Helper()
	g, err := store.GetGroup(context.Background(), id)
	if err != nil {
		t.Fatalf("group %s: %v", id, err)
	}
	return g
}

// A sync sets kind and display name of its groups, also of groups that exist already; an unknown kind refuses the file with nothing changed; a later file without the columns keeps display name and description but clears the kind, because the kind is the source's to say.
func TestEngine_KindAndDisplayName(t *testing.T) {
	ctx := context.Background()
	store := storage.NewMemoryStore(zap.NewNop().Sugar())
	relations, _ := common.NewRelations([]string{"studierende"})
	engine := NewEngine(store, relations, defaultKinds, zap.NewNop().Sugar())
	src := &common.Source{ID: uuid.New(), Name: "dualis", Type: common.SourceTypeCSV}
	if err := store.CreateSource(ctx, src); err != nil {
		t.Fatal(err)
	}

	// Before: the file as the Dualis sync wrote it so far.
	old := "group,member,description,relation\ndualis-ma-wwi23seb,anna@dhbw.de,Kurs MA-WWI23SEB,studierende\n"
	if err := engine.RunSync(ctx, src.ID, []byte(old)); err != nil {
		t.Fatal(err)
	}
	if g := groupOf(t, store, "dualis-ma-wwi23seb"); g.Kind != "" || g.DisplayName != "dualis-ma-wwi23seb" {
		t.Fatalf("before: %+v", g)
	}

	bad := "group,member,description,relation,kind,display_name\ndualis-ma-wwi23seb,anna@dhbw.de,Kurs MA-WWI23SEB,studierende,kurs,MA-WWI23SEB\ndualis-dhbw,group:dualis-ma-wwi23seb,,,uni,DHBW\n"
	if err := engine.RunSync(ctx, src.ID, []byte(bad)); err == nil || !strings.Contains(err.Error(), `"uni"`) {
		t.Fatalf("expected the unknown kind to be refused, got %v", err)
	}
	if g := groupOf(t, store, "dualis-ma-wwi23seb"); g.Kind != "" {
		t.Errorf("a refused file changed the group: %+v", g)
	}

	good := strings.Replace(bad, ",uni,", ",hochschule,", 1)
	if err := engine.RunSync(ctx, src.ID, []byte(good)); err != nil {
		t.Fatal(err)
	}
	if g := groupOf(t, store, "dualis-ma-wwi23seb"); g.Kind != "kurs" || g.DisplayName != "MA-WWI23SEB" || g.Description != "Kurs MA-WWI23SEB" {
		t.Errorf("existing group after the new file: %+v", g)
	}
	if g := groupOf(t, store, "dualis-dhbw"); g.Kind != "hochschule" || g.DisplayName != "DHBW" {
		t.Errorf("new group: %+v", g)
	}

	if err := engine.RunSync(ctx, src.ID, []byte(old+"dualis-dhbw,group:dualis-ma-wwi23seb\n")); err != nil {
		t.Fatal(err)
	}
	if g := groupOf(t, store, "dualis-ma-wwi23seb"); g.Kind != "" || g.DisplayName != "MA-WWI23SEB" || g.Description != "Kurs MA-WWI23SEB" {
		t.Errorf("after a file without the columns: %+v", g)
	}
}
