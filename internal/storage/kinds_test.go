package storage

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/pfisterer/role-provider-service/internal/common"
	"go.uber.org/zap"
)

// What an import says about its groups lands on new and existing groups alike, and only on the groups it writes members into: a group of another source it names as a member keeps its own.
func TestReplaceTuples_GroupMeta(t *testing.T) {
	ctx := context.Background()
	for name, s := range storesUnderTest(t) {
		t.Run(name, func(t *testing.T) {
			src, other := uuid.New(), uuid.New()
			must(t, s.CreateSource(ctx, &common.Source{ID: src, Name: "dualis", Type: common.SourceTypeCSV}))
			must(t, s.CreateSource(ctx, &common.Source{ID: other, Name: "zwr", Type: common.SourceTypeLocal}))
			must(t, s.CreateGroup(ctx, &common.Group{ID: "wwi23seb", DisplayName: "WWI23SEB", Kind: "", SourceID: &other}))
			must(t, s.UpdateGroup(ctx, "wwi23seb", "WWI23SEB", "ZWR-Kurs", "")) // a local group, kept as it is

			tuples := []common.TuplePair{
				{GroupID: "dualis-ma-wwi23seb", MemberType: "user", MemberID: "anna@x"},
				{GroupID: "dualis-orga-ma-w-wi", MemberType: "group", MemberID: "dualis-ma-wwi23seb"},
				{GroupID: "dualis-orga-ma-w-wi", MemberType: "group", MemberID: "wwi23seb"},
			}
			_, _, err := s.ReplaceTuples(ctx, src, tuples, map[string]common.GroupMeta{
				"dualis-ma-wwi23seb":  {DisplayName: "MA-WWI23SEB", Description: "Kurs", Kind: "kurs"},
				"dualis-orga-ma-w-wi": {Kind: "studiengang"},
				"wwi23seb":            {Kind: "kurs", DisplayName: "nope"},
			})
			must(t, err)
			check := func(id, displayName, description, kind string) {
				t.Helper()
				g, err := s.GetGroup(ctx, id)
				must(t, err)
				if g.DisplayName != displayName || g.Description != description || g.Kind != kind {
					t.Errorf("%s = %q / %q / %q, want %q / %q / %q", id, g.DisplayName, g.Description, g.Kind, displayName, description, kind)
				}
			}
			check("dualis-ma-wwi23seb", "MA-WWI23SEB", "Kurs", "kurs")
			check("dualis-orga-ma-w-wi", "dualis-orga-ma-w-wi", "", "studiengang")
			check("wwi23seb", "WWI23SEB", "ZWR-Kurs", "")

			// Next run: a new display name, no description and no kind for the course.
			_, _, err = s.ReplaceTuples(ctx, src, tuples, map[string]common.GroupMeta{
				"dualis-ma-wwi23seb":  {DisplayName: "MA-WWI23SEB (neu)"},
				"dualis-orga-ma-w-wi": {Kind: "studiengang", DisplayName: "Wirtschaftsinformatik (MA-W-WI)"},
			})
			must(t, err)
			check("dualis-ma-wwi23seb", "MA-WWI23SEB (neu)", "Kurs", "")
			check("dualis-orga-ma-w-wi", "Wirtschaftsinformatik (MA-W-WI)", "", "studiengang")

			// The kind is searchable and comes back from the listing.
			groups, err := s.ListGroups(ctx, "studiengang", nil, 0)
			must(t, err)
			if len(groups) != 1 || groups[0].ID != "dualis-orga-ma-w-wi" || groups[0].Kind != "studiengang" {
				t.Errorf("search by kind = %+v", groups)
			}
		})
	}
}

// A database from before group kinds gains the column at startup; every group keeps what it had and has no kind.
func TestMigrationAddsKind(t *testing.T) {
	pg := postgresUnderTest(t)
	ctx := context.Background()
	must(t, pg.DB().Exec("ALTER TABLE groups DROP COLUMN kind").Error)
	must(t, pg.DB().Exec("INSERT INTO groups (id, display_name, description, created_at, updated_at) VALUES ('alt', 'Alt', 'vorher', now(), now())").Error)

	migrated, err := NewPostgresStore(os.Getenv("TEST_POSTGRES_DSN"), zap.NewNop().Sugar())
	must(t, err)
	g, err := migrated.GetGroup(ctx, "alt")
	must(t, err)
	if g.DisplayName != "Alt" || g.Description != "vorher" || g.Kind != "" {
		t.Errorf("after the migration: %+v", g)
	}
	must(t, migrated.UpdateGroup(ctx, "alt", "Alt", "vorher", "kurs"))
	if g, _ := migrated.GetGroup(ctx, "alt"); g.Kind != "kurs" {
		t.Errorf("kind not stored: %+v", g)
	}
}
