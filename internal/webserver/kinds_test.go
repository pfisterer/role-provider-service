package webserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/pfisterer/role-provider-service/internal/common"
	"github.com/pfisterer/role-provider-service/internal/storage"
	"go.uber.org/zap"
)

// A consumer looks up the groups of a person's tokens in one call: GET /v1/groups with repeated id, tokens and relation suffixes accepted, unknown ids left out, kind and display name included. The resolve token may make the call, an upload token may not.
func TestListGroupsByID(t *testing.T) {
	s := newTestServer(t, storage.NewMemoryStore(zap.NewNop().Sugar()), nil)
	ctx := context.Background()
	src := &common.Source{ID: uuid.New(), Name: "dualis", Type: common.SourceTypeCSV}
	if err := s.store.CreateSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.ReplaceTuples(ctx, src.ID, []common.TuplePair{
		{GroupID: "dualis-ma-wwi23seb", Relation: "member", MemberType: "user", MemberID: "anna@x"},
		{GroupID: "dualis-orga-ma-w-wi", Relation: "member", MemberType: "group", MemberID: "dualis-ma-wwi23seb"},
	}, map[string]common.GroupMeta{
		"dualis-ma-wwi23seb":  {DisplayName: "MA-WWI23SEB", Kind: "kurs"},
		"dualis-orga-ma-w-wi": {DisplayName: "Wirtschaftsinformatik (MA-W-WI)", Kind: "studiengang"},
	}); err != nil {
		t.Fatal(err)
	}

	w := s.do(http.MethodGet, "/v1/groups?id=group:dualis-orga-ma-w-wi&id=dualis-ma-wwi23seb%23studierende&id=gibt-es-nicht&id=DUALIS-MA-WWI23SEB", resolveToken, "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("lookup with the resolve token: %d %s", w.Code, w.Body)
	}
	var groups []common.Group
	if err := json.Unmarshal(w.Body.Bytes(), &groups); err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || groups[0].ID != "dualis-ma-wwi23seb" || groups[0].Kind != "kurs" || groups[0].DisplayName != "MA-WWI23SEB" ||
		groups[1].ID != "dualis-orga-ma-w-wi" || groups[1].Kind != "studiengang" || groups[1].SourceName != "dualis" {
		t.Errorf("groups = %+v", groups)
	}

	for _, path := range []string{"/v1/groups?id=a&q=x", "/v1/groups?id=a&source=" + src.ID.String(), "/v1/groups?id=a,b", "/v1/groups?id=" + strings.Repeat("x", 200)} {
		if w := s.do(http.MethodGet, path, resolveToken, "", nil); w.Code != http.StatusBadRequest {
			t.Errorf("GET %s: %d %s", path, w.Code, w.Body)
		}
	}
	var many strings.Builder
	for i := range 101 {
		fmt.Fprintf(&many, "&id=g%d", i)
	}
	if w := s.do(http.MethodGet, "/v1/groups?"+many.String()[1:], resolveToken, "", nil); w.Code != http.StatusBadRequest {
		t.Errorf("101 ids: %d %s", w.Code, w.Body)
	}
	if w := s.do(http.MethodGet, "/v1/groups?id=dualis-dhbw", uploadToken, "", nil); w.Code != http.StatusForbidden {
		t.Errorf("lookup with an upload token: %d %s", w.Code, w.Body)
	}
	// Without id the search works as before, and finds groups by kind.
	w = s.do(http.MethodGet, "/v1/groups?q=studiengang", resolveToken, "", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"dualis-orga-ma-w-wi"`) || strings.Contains(w.Body.String(), `"dualis-ma-wwi23seb"`) {
		t.Errorf("search by kind: %d %s", w.Code, w.Body)
	}
}

// The kind of a local group is for admins: they set and clear it through /v1/manage, a manager may rename and describe the group, sending its kind unchanged or not at all, but not change it. GET /v1/manage/me names the kinds.
func TestManageGroupKind(t *testing.T) {
	s := newManageServer(t)
	if w := s.as(http.MethodGet, "/v1/manage/me", "id-root@x", "", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"kinds":["hochschule","standort","fakultaet","studiendekanat","studiengang","kurs"]`) {
		t.Errorf("me: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPost, "/v1/manage/groups", "id-root@x", "", `{"id":"fak-w","kind":"fakultaet"}`); w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"kind":"fakultaet"`) {
		t.Errorf("create with kind: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPost, "/v1/manage/groups", "id-root@x", "", `{"id":"x","kind":"uni"}`); w.Code != http.StatusBadRequest {
		t.Errorf("create with an unknown kind: %d %s", w.Code, w.Body)
	}

	path := "/v1/manage/groups/wwi23seb"
	if w := s.as(http.MethodPatch, path, "id-dekan@x", "", `{"display_name":"WWI23SEB","description":"Kurs","kind":"kurs"}`); w.Code != http.StatusForbidden {
		t.Errorf("a manager sets the kind: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPatch, path, "id-root@x", "", `{"display_name":"WWI23SEB","description":"Kurs","kind":"Studiengang"}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"kind":"studiengang"`) {
		t.Errorf("an admin sets the kind: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPatch, path, "id-dekan@x", "", `{"display_name":"WWI 23 SEB","description":"Kurs"}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"kind":"studiengang"`) {
		t.Errorf("a manager renames without kind: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPatch, path, "id-dekan@x", "", `{"display_name":"WWI 23 SEB","description":"Kurs","kind":"studiengang"}`); w.Code != http.StatusOK {
		t.Errorf("a manager sends the kind unchanged: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPatch, path, "id-root@x", "", `{"display_name":"WWI 23 SEB","description":"Kurs","kind":"studiengnag"}`); w.Code != http.StatusBadRequest {
		t.Errorf("an unknown kind: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPatch, path, "id-root@x", "", `{"display_name":"WWI 23 SEB","description":"Kurs","kind":""}`); w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"kind"`) {
		t.Errorf("an admin clears the kind: %d %s", w.Code, w.Body)
	}
	w := s.as(http.MethodGet, path+"/history", "id-root@x", "", "")
	if !strings.Contains(w.Body.String(), "kind: studiengang") || !strings.Contains(w.Body.String(), "kind: —") {
		t.Errorf("history: %s", w.Body)
	}
}
