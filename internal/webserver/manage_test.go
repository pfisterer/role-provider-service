package webserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pfisterer/cloud-self-service-golib/authn"
	"github.com/pfisterer/cloud-self-service-golib/oidcauth"
	"github.com/pfisterer/role-provider-service/internal/common"
	"github.com/pfisterer/role-provider-service/internal/groupmgmt"
	"github.com/pfisterer/role-provider-service/internal/storage"
	syncp "github.com/pfisterer/role-provider-service/internal/sync"
	"go.uber.org/zap"
)

// fakeVerifier accepts "id-<email>" as the ID token of that person, and "id-down" as a token nobody can judge right now.
type fakeVerifier struct{}

func (fakeVerifier) Verify(_ context.Context, raw string) (*authn.Claims, error) {
	if raw == "id-down" {
		return nil, oidcauth.ErrKeysUnavailable
	}
	if email, ok := strings.CutPrefix(raw, "id-"); ok {
		return &authn.Claims{Email: email}, nil
	}
	return nil, errors.New("not an id token")
}

func newManageServer(t *testing.T) testServer {
	t.Helper()
	log := zap.NewNop().Sugar()
	store := storage.NewMemoryStore(log)
	ctx := context.Background()
	local := &common.Source{ID: uuid.New(), Name: "ZWR", Type: common.SourceTypeLocal}
	if err := store.CreateSource(ctx, local); err != nil {
		t.Fatal(err)
	}
	relations, _ := common.NewRelations([]string{"dozent"})
	engine := syncp.NewEngine(store, relations, log)
	svc := groupmgmt.NewService(store, nil, relations, local.ID, 5*time.Second, log)
	router, err := SetupRouter(SetupConfig{
		Log:                log,
		APITokens:          []string{readToken},
		APIWriteTokens:     []string{writeToken},
		SourceUploadTokens: []SourceUploadToken{{Source: "dualis", Token: uploadToken}},
		GroupSvc:           groupmgmt.NewService(store, nil, relations, local.ID, 5*time.Second, log),
		Store:              store,
		SyncEngine:         engine,
		Scheduler:          syncp.NewScheduler(engine, store, log),
		MaxResponseLimit:   50,
		Verifier:           fakeVerifier{},
		AdminTokens:        []string{"group:root-admin"},
		LocalSourceName:    "ZWR",
	})
	if err != nil {
		t.Fatal(err)
	}
	s := testServer{router: router, store: store, svc: svc}
	addGroup(t, s, "root-admin", "user:root@x")
	addGroup(t, s, "wwi23seb")
	if err := svc.AddManager(ctx, system, "group:wwi23seb", "user:dekan@x"); err != nil {
		t.Fatal(err)
	}
	addGroup(t, s, "other")
	return s
}

func (s testServer) as(method, path, idToken, actAs, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+idToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if actAs != "" {
		req.Header.Set(authn.ActAsHeader, actAs)
	}
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	return w
}

// A person reaches /v1/manage and nothing else; a service token reaches everything but /v1/manage. The person's view of the graph is the groups they maintain, not anybody's tokens or any group's members.
func TestManageIsForPeopleOnly(t *testing.T) {
	s := newManageServer(t)
	for _, path := range []string{"/v1/users/root@x/tokens", "/v1/groups/group:root-admin/members", "/v1/groups"} {
		if w := s.as(http.MethodGet, path, "id-root@x", "", ""); w.Code != http.StatusUnauthorized {
			t.Errorf("an ID token on %s: %d", path, w.Code)
		}
	}
	for _, token := range []string{readToken, writeToken} {
		if w := s.as(http.MethodGet, "/v1/manage/groups", token, "", ""); w.Code != http.StatusUnauthorized {
			t.Errorf("API token %s on /v1/manage: %d", token, w.Code)
		}
	}
	if w := s.as(http.MethodGet, "/v1/manage/groups", "id-down", "", ""); w.Code != http.StatusServiceUnavailable {
		t.Errorf("provider away: %d", w.Code)
	}
}

// What a person sees and may do follows from the groups they maintain, and an admin acting for them sees exactly that.
func TestManageAsManagerAdminAndOnBehalf(t *testing.T) {
	s := newManageServer(t)

	var me manageMeResponse
	w := s.as(http.MethodGet, "/v1/manage/me", "id-dekan@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &me); err != nil || !me.ManagesAny || me.Admin || me.MayActAs || me.SourceName != "ZWR" {
		t.Errorf("dekan /me: %s", w.Body)
	}
	var groups groupmgmt.GroupPage
	w = s.as(http.MethodGet, "/v1/manage/groups", "id-dekan@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &groups); err != nil || groups.Total != 1 || groups.Items[0].ID != "wwi23seb" || groups.Items[0].SourceName != "ZWR" || !groups.Items[0].Editable {
		t.Errorf("dekan's groups: %s", w.Body)
	}

	expires := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	body := `{"member":"user:anna@x","relation":"dozent","expires_at":"` + expires + `"}`
	if w := s.as(http.MethodPost, "/v1/manage/groups/wwi23seb/members", "id-dekan@x", "", body); w.Code != http.StatusNoContent {
		t.Errorf("dekan adds: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPost, "/v1/manage/groups/other/members", "id-dekan@x", "", `{"member":"user:anna@x"}`); w.Code != http.StatusForbidden {
		t.Errorf("dekan adds to a group they do not maintain: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPost, "/v1/manage/groups", "id-dekan@x", "", `{"id":"neu"}`); w.Code != http.StatusForbidden {
		t.Errorf("dekan creates: %d %s", w.Code, w.Body)
	}

	var detail groupmgmt.GroupDetail
	w = s.as(http.MethodGet, "/v1/manage/groups/wwi23seb", "id-dekan@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || len(detail.Memberships) != 1 || detail.Memberships[0].ExpiresAt == nil || detail.MayDelete {
		t.Errorf("detail: %s", w.Body)
	}

	// Somebody who maintains nothing is told so, not shown an error.
	w = s.as(http.MethodGet, "/v1/manage/me", "id-anna@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &me); err != nil || me.ManagesAny {
		t.Errorf("anna /me: %s", w.Body)
	}
	if w := s.as(http.MethodGet, "/v1/manage/me", "id-anna@x", "dekan@x", ""); w.Code != http.StatusForbidden {
		t.Errorf("a non-admin acting on behalf: %d", w.Code)
	}

	// The root admin maintains everything and creates groups ...
	if w := s.as(http.MethodPost, "/v1/manage/groups", "id-root@x", "", `{"id":"neu","managers":["user:dekan@x"]}`); w.Code != http.StatusCreated {
		t.Errorf("admin creates: %d %s", w.Code, w.Body)
	}
	// ... and acting for the dekan sees the dekan's groups, and writes in the dekan's name with the admin recorded.
	w = s.as(http.MethodGet, "/v1/manage/groups", "id-root@x", "dekan@x", "")
	if err := json.Unmarshal(w.Body.Bytes(), &groups); err != nil || groups.Total != 2 {
		t.Errorf("acting for the dekan: %s", w.Body)
	}
	if w := s.as(http.MethodDelete, "/v1/manage/groups/wwi23seb/members?member=user:anna@x&relation=dozent", "id-root@x", "dekan@x", ""); w.Code != http.StatusNoContent {
		t.Errorf("remove on behalf: %d %s", w.Code, w.Body)
	}
	var history []common.Change
	w = s.as(http.MethodGet, "/v1/manage/groups/wwi23seb/history", "id-dekan@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &history); err != nil || len(history) == 0 || history[0].Actor != "root@x" || history[0].OnBehalfOf != "dekan@x" || history[0].Action != common.ChangeMemberRemoved {
		t.Errorf("history: %s", w.Body)
	}
	if w := s.as(http.MethodDelete, "/v1/manage/groups/wwi23seb", "id-root@x", "dekan@x", ""); w.Code != http.StatusForbidden {
		t.Errorf("deleting while acting for a non-admin: %d", w.Code)
	}
	if w := s.as(http.MethodDelete, "/v1/manage/groups/neu", "id-root@x", "", ""); w.Code != http.StatusNoContent {
		t.Errorf("admin deletes: %d %s", w.Code, w.Body)
	}
}

// Viewers are added and removed by the group's managers over /v1/manage, and a viewer reads the group and its members there — read-only, without its history and without changing anything.
func TestManageViewers(t *testing.T) {
	s := newManageServer(t)

	if w := s.as(http.MethodPost, "/v1/manage/groups/wwi23seb/viewers", "id-dekan@x", "", `{"viewer":"user:Sekretariat@x"}`); w.Code != http.StatusNoContent {
		t.Fatalf("dekan adds a viewer: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPost, "/v1/manage/groups/wwi23seb/viewers", "id-dekan@x", "", `{}`); w.Code != http.StatusBadRequest {
		t.Errorf("a viewer without a token: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPost, "/v1/manage/groups/other/viewers", "id-dekan@x", "", `{"viewer":"user:a@x"}`); w.Code != http.StatusForbidden {
		t.Errorf("dekan adds a viewer to a group they do not maintain: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPost, "/v1/manage/groups/wwi23seb/members", "id-dekan@x", "", `{"member":"user:anna@x"}`); w.Code != http.StatusNoContent {
		t.Fatalf("dekan adds a member: %d %s", w.Code, w.Body)
	}

	var me manageMeResponse
	w := s.as(http.MethodGet, "/v1/manage/me", "id-sekretariat@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &me); err != nil || me.ManagesAny || !me.ViewsAny {
		t.Errorf("viewer /me: %s", w.Body)
	}
	var groups groupmgmt.GroupPage
	w = s.as(http.MethodGet, "/v1/manage/groups", "id-sekretariat@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &groups); err != nil || groups.Total != 1 || groups.Items[0].ID != "wwi23seb" || groups.Items[0].Editable {
		t.Errorf("viewer's groups: %s", w.Body)
	}
	var detail groupmgmt.GroupDetail
	w = s.as(http.MethodGet, "/v1/manage/groups/wwi23seb", "id-sekretariat@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || detail.Editable || !detail.ViewOnly || len(detail.Memberships) != 1 || len(detail.Viewers) != 1 || detail.Viewers[0].Token != "user:sekretariat@x" || detail.Viewers[0].CreatedBy != "dekan@x" {
		t.Errorf("viewer's detail: %s", w.Body)
	}
	var people []string
	w = s.as(http.MethodGet, "/v1/manage/groups/wwi23seb/effective", "id-sekretariat@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &people); err != nil || len(people) != 1 || people[0] != "user:anna@x" {
		t.Errorf("viewer's effective members: %d %s", w.Code, w.Body)
	}
	for _, req := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/manage/groups/wwi23seb/history", ""},
		{http.MethodPost, "/v1/manage/groups/wwi23seb/members", `{"member":"user:b@x"}`},
		{http.MethodPatch, "/v1/manage/groups/wwi23seb", `{"display_name":"x"}`},
		{http.MethodPost, "/v1/manage/groups/wwi23seb/viewers", `{"viewer":"user:b@x"}`},
		{http.MethodGet, "/v1/manage/groups/other", ""},
		{http.MethodGet, "/v1/manage/principals?q=x", ""},
	} {
		if w := s.as(req.method, req.path, "id-sekretariat@x", "", req.body); w.Code != http.StatusForbidden {
			t.Errorf("viewer %s %s: %d %s", req.method, req.path, w.Code, w.Body)
		}
	}
	// The manager's own detail lists the viewers too, editable.
	w = s.as(http.MethodGet, "/v1/manage/groups/wwi23seb", "id-dekan@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || !detail.Editable || detail.ViewOnly || len(detail.Viewers) != 1 {
		t.Errorf("manager's detail: %s", w.Body)
	}

	if w := s.as(http.MethodDelete, "/v1/manage/groups/wwi23seb/viewers?viewer=user:sekretariat@x", "id-dekan@x", "", ""); w.Code != http.StatusNoContent {
		t.Errorf("dekan removes the viewer: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodGet, "/v1/manage/groups/wwi23seb", "id-sekretariat@x", "", ""); w.Code != http.StatusForbidden {
		t.Errorf("a former viewer reads: %d %s", w.Code, w.Body)
	}
	var history []common.Change
	w = s.as(http.MethodGet, "/v1/manage/groups/wwi23seb/history", "id-dekan@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &history); err != nil || len(history) < 2 || history[0].Action != common.ChangeViewerRemoved {
		t.Errorf("history: %s", w.Body)
	}
}

// On a sync source's group the viewers endpoints work for admins, and only for them; members and managers stay refused.
func TestManageViewersOnSyncedGroup(t *testing.T) {
	s := newManageServer(t)
	ctx := context.Background()
	src := &common.Source{ID: uuid.New(), Name: "dualis", Type: common.SourceTypeCSV}
	if err := s.store.CreateSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.store.ReplaceTuples(ctx, src.ID, []common.TuplePair{{GroupID: "wwi24", MemberType: "user", MemberID: "s@x"}}, nil); err != nil {
		t.Fatal(err)
	}

	if w := s.as(http.MethodPost, "/v1/manage/groups/wwi24/viewers", "id-dekan@x", "", `{"viewer":"user:v@x"}`); w.Code != http.StatusForbidden {
		t.Errorf("a non-admin sets a viewer on a synced group: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPost, "/v1/manage/groups/wwi24/viewers", "id-root@x", "", `{"viewer":"user:v@x"}`); w.Code != http.StatusNoContent {
		t.Fatalf("admin sets a viewer on a synced group: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPost, "/v1/manage/groups/wwi24/managers", "id-root@x", "", `{"manager":"user:v@x"}`); w.Code != http.StatusConflict {
		t.Errorf("admin sets a manager on a synced group: %d %s", w.Code, w.Body)
	}
	var detail groupmgmt.GroupDetail
	w := s.as(http.MethodGet, "/v1/manage/groups/wwi24", "id-root@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || detail.Editable || !detail.ViewersEditable || len(detail.Viewers) != 1 {
		t.Errorf("admin's detail: %s", w.Body)
	}
	w = s.as(http.MethodGet, "/v1/manage/groups/wwi24", "id-v@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || !detail.ViewOnly || detail.ViewersEditable || len(detail.Memberships) != 1 || len(detail.Viewers) != 1 {
		t.Errorf("viewer's detail: %s", w.Body)
	}
	if w := s.as(http.MethodDelete, "/v1/manage/groups/wwi24/viewers?viewer=user:v@x", "id-v@x", "", ""); w.Code != http.StatusForbidden {
		t.Errorf("the viewer removes themselves: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodDelete, "/v1/manage/groups/wwi24/viewers?viewer=user:v@x", "id-root@x", "", ""); w.Code != http.StatusNoContent {
		t.Errorf("admin removes the viewer: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodGet, "/v1/manage/groups/wwi24", "id-v@x", "", ""); w.Code != http.StatusConflict {
		t.Errorf("a former viewer reads the synced group: %d %s", w.Code, w.Body)
	}
}

// A page from elsewhere cannot make the browser write here: the UI's proxy would turn the session cookie into a valid bearer.
func TestManageRefusesCrossOriginWrites(t *testing.T) {
	s := newManageServer(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/manage/groups/wwi23seb/members", strings.NewReader(`{"member":"user:evil@x"}`))
	req.Header.Set("Authorization", "Bearer id-dekan@x")
	req.Header.Set("Sec-Fetch-Site", "same-site")
	req.Header.Set("Origin", "https://evil.dhbw.cloud")
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("cross-origin write: %d %s", w.Code, w.Body)
	}
}

// /v1/manage/principals answers a query under three characters with nothing, and caps every kind at ten entries whatever limit is asked for.
func TestManageSearchPrincipalsIsBounded(t *testing.T) {
	s := newManageServer(t)
	for i := 1; i <= 12; i++ {
		addGroup(t, s, fmt.Sprintf("suchkurs-%02d", i))
	}
	var p groupmgmt.Principals
	for _, q := range []string{"su", "s", "%20su%20"} {
		w := s.as(http.MethodGet, "/v1/manage/principals?limit=500&q="+q, "id-root@x", "", "")
		if err := json.Unmarshal(w.Body.Bytes(), &p); w.Code != http.StatusOK || err != nil || len(p.Groups) != 0 || len(p.Users) != 0 {
			t.Errorf("q=%q: %d %s", q, w.Code, w.Body)
		}
	}
	w := s.as(http.MethodGet, "/v1/manage/principals?limit=500&q=suchkurs", "id-root@x", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &p); w.Code != http.StatusOK || err != nil || len(p.Groups) != 10 {
		t.Errorf("q=suchkurs limit=500: %d groups, %d %s", len(p.Groups), w.Code, w.Body)
	}
}

// A JSON body is capped at 1 MiB; past that the server stops reading and answers 413.
func TestJSONBodyLimit(t *testing.T) {
	s := newManageServer(t)
	big := `{"id":"kurs","description":"` + strings.Repeat("x", maxJSONBody) + `"}`
	if w := s.as(http.MethodPost, "/v1/manage/groups", "id-root@x", "", big); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("JSON over the limit: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPost, "/v1/manage/groups", "id-root@x", "", `{"id":"kurs"}`); w.Code != http.StatusCreated {
		t.Errorf("small JSON: %d %s", w.Code, w.Body)
	}
}

// Invalid ids are a 400 naming the problem, not a 500.
func TestInvalidIDIsBadRequest(t *testing.T) {
	s := newManageServer(t)
	if w := s.as(http.MethodPost, "/v1/manage/groups", "id-root@x", "", `{"id":"root-admin,kurs-x"}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "group id") {
		t.Errorf("create: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodPost, "/v1/manage/groups/wwi23seb/members", "id-root@x", "", `{"member":"pattern:*"}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "pattern") {
		t.Errorf("add pattern: %d %s", w.Code, w.Body)
	}
}

// Deleting a sync source's group is a 409 that says where it changes.
func TestDeleteSourceGroupIsConflict(t *testing.T) {
	s := newManageServer(t)
	src := uuid.New()
	if err := s.store.CreateGroup(context.Background(), &common.Group{ID: "imported", SourceID: &src}); err != nil {
		t.Fatal(err)
	}
	if w := s.as(http.MethodDelete, "/v1/manage/groups/imported", "id-root@x", "", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "sync source") {
		t.Errorf("delete: %d %s", w.Code, w.Body)
	}
	if w := s.as(http.MethodDelete, "/v1/manage/groups/other", "id-root@x", "", ""); w.Code != http.StatusNoContent {
		t.Errorf("delete a local group: %d %s", w.Code, w.Body)
	}
}
