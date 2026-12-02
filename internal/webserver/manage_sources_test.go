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
	for _, r := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/manage/sources", ""},
		{http.MethodPost, "/v1/manage/sources", `{"name":"kurse","type":"csv"}`},
		{http.MethodGet, "/v1/manage/sources/" + id, ""},
		{http.MethodPut, "/v1/manage/sources/" + id, `{"name":"x"}`},
		{http.MethodDelete, "/v1/manage/sources/" + id, ""},
		{http.MethodPost, "/v1/manage/sources/" + id + "/sync", ""},
		{http.MethodGet, "/v1/manage/sources/" + id + "/log", ""},
	} {
		if w := s.as(r.method, r.path, "id-dekan@x", "", r.body); w.Code != http.StatusForbidden {
			t.Errorf("manager %s %s: %d %s", r.method, r.path, w.Code, w.Body)
		}
		if w := s.as(r.method, r.path, "id-root@x", "dekan@x", r.body); w.Code != http.StatusForbidden {
			t.Errorf("admin acting for a manager %s %s: %d %s", r.method, r.path, w.Code, w.Body)
		}
		if w := s.do(r.method, r.path, writeToken, "application/json", []byte(r.body)); w.Code != http.StatusUnauthorized {
			t.Errorf("API token %s %s: %d %s", r.method, r.path, w.Code, w.Body)
		}
	}
	if sources, _ := s.store.ListSources(context.Background()); len(sources) != 1 {
		t.Errorf("sources changed: %+v", sources)
	}
}

// An admin creates a CSV source, the sync server uploads into it with the upload token issued for its name, and the admin reads its status and log, renames it, changes its reserved names and deletes it; its groups pass to the local source with the admin in their history.
func TestManageSourcesLifecycle(t *testing.T) {
	s := newManageServer(t)
	ctx := context.Background()

	w := s.as(http.MethodPost, "/v1/manage/sources", "id-root@x", "", `{"name":"dualis","type":"CSV","reserved_names":["group:Dualis-*"," "]}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	created := decodeSource(t, w.Body.Bytes())
	if created.ID == uuid.Nil || created.Type != common.SourceTypeCSV || created.Local || len(created.ReservedNames) != 1 || created.ReservedNames[0] != "dualis-*" {
		t.Errorf("created: %s", w.Body)
	}
	id := created.ID.String()

	// The upload route still takes the source's upload token.
	ct, body := multipartFile(t, []byte("group,member,description\ndualis-ma-tmb26a,user:anna@x,Kurs MA-TMB26A\n"))
	if w := s.do(http.MethodPost, "/v1/sync/sources/"+id+"/upload", uploadToken, ct, body); w.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}

	w = s.as(http.MethodGet, "/v1/manage/sources/"+id, "id-root@x", "", "")
	got := decodeSource(t, w.Body.Bytes())
	if w.Code != http.StatusOK || got.Groups != 1 || got.LastSyncStatus == "" || got.LastSyncedAt == nil {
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

	// A schedule stored by an older version is cleared by any change.
	src, _ := s.store.GetSource(ctx, created.ID)
	src.Schedule = "0 3 * * *"
	if err := s.store.UpdateSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	w = s.as(http.MethodPut, "/v1/manage/sources/"+id, "id-root@x", "", `{"name":"dualis-neu","reserved_names":["dualis-*","kurs-*"]}`)
	got = decodeSource(t, w.Body.Bytes())
	if w.Code != http.StatusOK || got.Name != "dualis-neu" || len(got.ReservedNames) != 2 || got.Schedule != "" {
		t.Errorf("update: %d %s", w.Code, w.Body)
	}
	// The upload token is issued for the name, so after a rename it no longer fits.
	if w := s.do(http.MethodPost, "/v1/sync/sources/"+id+"/upload", uploadToken, ct, body); w.Code != http.StatusForbidden {
		t.Errorf("upload after a rename: %d %s", w.Code, w.Body)
	}

	var list []groupmgmt.SourceSummary
	w = s.as(http.MethodGet, "/v1/manage/sources", "id-root@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list) != 2 || !list[0].Local || list[0].ReservedNames == nil || list[1].ID != created.ID {
		t.Errorf("list: %d %s", w.Code, w.Body)
	}

	if w := s.as(http.MethodDelete, "/v1/manage/sources/"+id, "id-root@x", "", ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodGet, "/v1/manage/sources/"+id, "id-root@x", "", ""); w.Code != http.StatusNotFound {
		t.Errorf("deleted source: %d %s", w.Code, w.Body)
	}
	var history []common.Change
	w = s.as(http.MethodGet, "/v1/manage/groups/dualis-ma-tmb26a/history", "id-root@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &history); err != nil || len(history) == 0 || history[0].Action != common.ChangeGroupAdopted || history[0].Actor != "root@x" {
		t.Errorf("history of a group of the deleted source: %d %s", w.Code, w.Body)
	}
}

// Malformed and colliding settings are refused before anything is stored.
func TestManageSourcesValidation(t *testing.T) {
	s := newManageServer(t)
	ctx := context.Background()
	for _, r := range []struct {
		body string
		code int
	}{
		{`{"name":"kurse","type":"keycloak"}`, http.StatusBadRequest},
		{`{"name":"kurse"}`, http.StatusBadRequest},
		{`{"name":"a=b","type":"csv"}`, http.StatusBadRequest},
		{`{"name":"","type":"csv"}`, http.StatusBadRequest},
		{`{"name":"zwr","type":"csv"}`, http.StatusConflict},
		{`{"name":"kurse","type":"csv","reserved_names":["wwi*"]}`, http.StatusConflict},
		{`{"name":"kurse","type":"csv","reserved_names":["a,b"]}`, http.StatusBadRequest},
		{`{"name":"kurse","type":"csv","dn_email_regexp":"mail=([^,]+)"}`, http.StatusBadRequest},
		{`{"name":"ad","type":"ldif"}`, http.StatusBadRequest},
		{`{"name":"ad","type":"ldif","dn_email_regexp":"mail=[^,]+"}`, http.StatusBadRequest},
		{`{"name":"ad","type":"ldif","dn_email_regexp":"mail=([^,]+)","group_relation_regexp":"^(.+)-dozent$"}`, http.StatusBadRequest},
	} {
		if w := s.as(http.MethodPost, "/v1/manage/sources", "id-root@x", "", r.body); w.Code != r.code {
			t.Errorf("create %s: %d %s", r.body, w.Code, w.Body)
		}
	}
	if sources, _ := s.store.ListSources(ctx); len(sources) != 1 {
		t.Fatalf("stored: %+v", sources)
	}
	w := s.as(http.MethodPost, "/v1/manage/sources", "id-root@x", "", `{"name":"ad","type":"ldif","dn_email_regexp":"mail=([^,]+)","group_relation_regexp":"^(?P<group>.+)-(?P<relation>dozent)$"}`)
	if w.Code != http.StatusCreated {
		t.Errorf("valid LDIF source: %d %s", w.Code, w.Body)
	}
	ldif := decodeSource(t, w.Body.Bytes())
	if w := s.as(http.MethodPut, "/v1/manage/sources/"+ldif.ID.String(), "id-root@x", "", `{"name":"ad","dn_email_regexp":"("}`); w.Code != http.StatusBadRequest {
		t.Errorf("update with a broken regexp: %d %s", w.Code, w.Body)
	}
	if got, _ := s.store.GetSource(ctx, ldif.ID); got.DNEmailRegexp != "mail=([^,]+)" {
		t.Errorf("regexp changed to %q", got.DNEmailRegexp)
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

// The local and the keycloak source come from the configuration: neither is changed or deleted here, and only the keycloak source can be synced on demand.
func TestManageSourcesFromConfiguration(t *testing.T) {
	s := newManageServer(t)
	ctx := context.Background()
	sources, _ := s.store.ListSources(ctx)
	local := sources[0].ID.String()
	kc := &common.Source{ID: uuid.New(), Name: "keycloak", Type: common.SourceTypeKeycloak, Schedule: "*/15 * * * *"}
	if err := s.store.CreateSource(ctx, kc); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{local, kc.ID.String()} {
		if w := s.as(http.MethodPut, "/v1/manage/sources/"+id, "id-root@x", "", `{"name":"x"}`); w.Code != http.StatusConflict {
			t.Errorf("update %s: %d %s", id, w.Code, w.Body)
		}
		if w := s.as(http.MethodDelete, "/v1/manage/sources/"+id, "id-root@x", "", ""); w.Code != http.StatusConflict {
			t.Errorf("delete %s: %d %s", id, w.Code, w.Body)
		}
	}
	if w := s.as(http.MethodPost, "/v1/manage/sources/"+local+"/sync", "id-root@x", "", ""); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("sync the local source: %d %s", w.Code, w.Body)
	}
	// Without a Keycloak connection configured the run fails, and says so, rather than reporting success.
	if w := s.as(http.MethodPost, "/v1/manage/sources/"+kc.ID.String()+"/sync", "id-root@x", "", ""); w.Code == http.StatusOK {
		t.Errorf("sync keycloak without a connection: %d %s", w.Code, w.Body)
	}
	if got, _ := s.store.GetSource(ctx, kc.ID); got.Name != "keycloak" || got.Schedule != "*/15 * * * *" {
		t.Errorf("keycloak source changed: %+v", got)
	}
	if w := s.as(http.MethodPost, "/v1/manage/sources/"+uuid.NewString()+"/sync", "id-root@x", "", ""); w.Code != http.StatusNotFound {
		t.Errorf("sync an unknown source: %d %s", w.Code, w.Body)
	}
}
