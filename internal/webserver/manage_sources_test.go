package webserver

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/pfisterer/role-provider-service/internal/common"
	"github.com/pfisterer/role-provider-service/internal/groupmgmt"
)

func decodeSource(t *testing.T, body []byte) groupmgmt.SourceSummary {
	t.Helper()
	var src groupmgmt.SourceSummary
	if err := json.Unmarshal(body, &src); err != nil {
		t.Fatalf("source: %v %s", err, body)
	}
	return src
}

// Only admins reach the source routes, and an admin acting for somebody else has that person's rights there too.
func TestManageSourcesAdminsOnly(t *testing.T) {
	s := newManageServer(t)
	sources, _ := s.store.ListSources(context.Background())
	id := sources[0].ID.String()
	for _, r := range []struct{ method, path string }{
		{http.MethodGet, "/v1/manage/sources"},
		{http.MethodGet, "/v1/manage/sources/" + id},
		{http.MethodPost, "/v1/manage/sources/" + id + "/sync"},
		{http.MethodGet, "/v1/manage/sources/" + id + "/log"},
	} {
		if w := s.as(r.method, r.path, "id-dekan@x", "", ""); w.Code != http.StatusForbidden {
			t.Errorf("manager %s %s: %d %s", r.method, r.path, w.Code, w.Body)
		}
		if w := s.as(r.method, r.path, "id-root@x", "dekan@x", ""); w.Code != http.StatusForbidden {
			t.Errorf("admin acting for a manager %s %s: %d %s", r.method, r.path, w.Code, w.Body)
		}
		if w := s.do(r.method, r.path, readToken, "", nil); w.Code != http.StatusUnauthorized {
			t.Errorf("API token %s %s: %d %s", r.method, r.path, w.Code, w.Body)
		}
	}
}

// Sources come from the deployment only: creating, changing and deleting one through the API are gone (404 even for an admin), and the source stays as it was.
func TestManageSourcesAreReadOnly(t *testing.T) {
	s := newManageServer(t)
	ctx := context.Background()
	src := &common.Source{ID: uuid.New(), Name: "dualis", Type: common.SourceTypeCSV, ReservedNames: []string{"dualis-*"}}
	if err := s.store.CreateSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	id := src.ID.String()
	for _, r := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/manage/sources", `{"name":"kurse","type":"csv"}`},
		{http.MethodPut, "/v1/manage/sources/" + id, `{"name":"x"}`},
		{http.MethodDelete, "/v1/manage/sources/" + id, ""},
	} {
		if w := s.as(r.method, r.path, "id-root@x", "", r.body); w.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d %s", r.method, r.path, w.Code, w.Body)
		}
	}
	sources, _ := s.store.ListSources(ctx)
	if got, _ := s.store.GetSource(ctx, src.ID); len(sources) != 2 || got.Name != "dualis" || len(got.ReservedNames) != 1 {
		t.Errorf("sources changed: %+v", sources)
	}
}

// The sync server uploads into a CSV source with the upload token issued for its name, and the admin reads the source's status and log; whether the deployment configures a source is part of the list.
func TestManageSourcesStatusAndLog(t *testing.T) {
	s := newManageServer(t)
	ctx := context.Background()
	src := &common.Source{ID: uuid.New(), Name: "dualis", Type: common.SourceTypeCSV, ReservedNames: []string{"dualis-*"}}
	orphan := &common.Source{ID: uuid.New(), Name: "alt", Type: common.SourceTypeLDIF, DNEmailRegexp: "mail=([^,]+)"}
	for _, x := range []*common.Source{src, orphan} {
		if err := s.store.CreateSource(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	s.svc.SetConfiguredSources([]uuid.UUID{src.ID})
	id := src.ID.String()

	ct, body := multipartFile(t, []byte("group,member,description\ndualis-ma-tmb26a,user:anna@x,Kurs MA-TMB26A\n"))
	if w := s.do(http.MethodPost, "/v1/sync/sources/"+id+"/upload", uploadToken, ct, body); w.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}

	w := s.as(http.MethodGet, "/v1/manage/sources/"+id, "id-root@x", "", "")
	got := decodeSource(t, w.Body.Bytes())
	if w.Code != http.StatusOK || got.Groups != 1 || got.LastSyncStatus == "" || got.LastSyncedAt == nil || !got.Configured || got.ReservedNames[0] != "dualis-*" {
		t.Errorf("after upload: %d %s", w.Code, w.Body)
	}
	var logs []common.SyncLog
	w = s.as(http.MethodGet, "/v1/manage/sources/"+id+"/log?limit=5", "id-root@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &logs); err != nil || len(logs) != 1 || logs[0].TuplesAdded != 1 || logs[0].ErrorMessage != "" {
		t.Errorf("log: %d %s", w.Code, w.Body)
	}

	// A CSV source syncs by upload only.
	if w := s.as(http.MethodPost, "/v1/manage/sources/"+id+"/sync", "id-root@x", "", ""); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "upload") {
		t.Errorf("sync a CSV source: %d %s", w.Code, w.Body)
	}

	var list []groupmgmt.SourceSummary
	w = s.as(http.MethodGet, "/v1/manage/sources", "id-root@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list) != 3 || !list[0].Local || !list[0].Configured || list[0].ReservedNames == nil {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	for _, x := range list[1:] {
		if x.Configured != (x.ID == src.ID) {
			t.Errorf("configured of %s: %v", x.Name, x.Configured)
		}
	}

	for _, path := range []string{"/v1/manage/sources/not-a-uuid", "/v1/manage/sources/not-a-uuid/log"} {
		if w := s.as(http.MethodGet, path, "id-root@x", "", ""); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	for _, path := range []string{"/v1/manage/sources/" + uuid.NewString(), "/v1/manage/sources/" + uuid.NewString() + "/log"} {
		if w := s.as(http.MethodGet, path, "id-root@x", "", ""); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}

// Only the keycloak source can be synced on demand; the local one is refused.
func TestManageSourcesSync(t *testing.T) {
	s := newManageServer(t)
	ctx := context.Background()
	sources, _ := s.store.ListSources(ctx)
	local := sources[0].ID.String()
	kc := &common.Source{ID: uuid.New(), Name: "keycloak", Type: common.SourceTypeKeycloak, Schedule: "*/15 * * * *"}
	if err := s.store.CreateSource(ctx, kc); err != nil {
		t.Fatal(err)
	}
	if w := s.as(http.MethodPost, "/v1/manage/sources/"+local+"/sync", "id-root@x", "", ""); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("sync the local source: %d %s", w.Code, w.Body)
	}
	// Without a Keycloak connection configured the run fails, and says so, rather than reporting success.
	if w := s.as(http.MethodPost, "/v1/manage/sources/"+kc.ID.String()+"/sync", "id-root@x", "", ""); w.Code == http.StatusOK {
		t.Errorf("sync keycloak without a connection: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPost, "/v1/manage/sources/"+uuid.NewString()+"/sync", "id-root@x", "", ""); w.Code != http.StatusNotFound {
		t.Errorf("sync an unknown source: %d %s", w.Code, w.Body)
	}
}
