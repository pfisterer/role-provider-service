package webserver

import (
	"bytes"
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pfisterer/role-provider-service/internal/common"
	"github.com/pfisterer/role-provider-service/internal/groupmgmt"
	"github.com/pfisterer/role-provider-service/internal/storage"
	syncp "github.com/pfisterer/role-provider-service/internal/sync"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

const (
	readToken = "read-token"
	// writeToken was a write token before 0.14.0; now it is no token at all.
	writeToken   = "write-token"
	uploadToken  = "upload-token-dualis"
	resolveToken = "resolve-token"
)

type testServer struct {
	router *gin.Engine
	store  storage.Store
	svc    *groupmgmt.Service
	logs   *observer.ObservedLogs
}

// system changes groups in a test's setup, as the service itself does at startup.
var system = groupmgmt.Caller{Actor: "system", Admin: true}

func newTestServer(t *testing.T, store storage.Store, trustedProxies []string) testServer {
	t.Helper()
	core, logs := observer.New(zapcore.InfoLevel)
	log := zap.New(core).Sugar()
	relations, _ := common.NewRelations(nil)
	engine := syncp.NewEngine(store, relations, defaultKinds, log)
	svc := groupmgmt.NewService(store, nil, relations, defaultKinds, uuid.New(), 5*time.Second, log)
	router, err := SetupRouter(SetupConfig{
		Log:                log,
		APITokens:          []string{readToken},
		APIResolveTokens:   []string{resolveToken},
		SourceUploadTokens: []SourceUploadToken{{Source: "dualis", Token: uploadToken}},
		GroupSvc:           svc,
		Store:              store,
		SyncEngine:         engine,
		MaxResponseLimit:   50,
		TrustedProxies:     trustedProxies,
	})
	if err != nil {
		t.Fatal(err)
	}
	return testServer{router: router, store: store, svc: svc, logs: logs}
}

func (s testServer) do(method, path, token, contentType string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	return w
}

func multipartFile(t *testing.T, content []byte) (string, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "groups.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return mw.FormDataContentType(), buf.Bytes()
}

// An upload is capped at 10 MiB; past that the server stops reading and answers 413. A file larger than the 1 MiB JSON limit within it goes through.
func TestUploadBodyLimit(t *testing.T) {
	s := newTestServer(t, storage.NewMemoryStore(zap.NewNop().Sugar()), nil)
	src := &common.Source{ID: uuid.New(), Name: "dualis", Type: common.SourceTypeCSV}
	if err := s.store.CreateSource(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	path := "/v1/sync/sources/" + src.ID.String() + "/upload"

	var csv strings.Builder
	csv.WriteString("group,member\n")
	for csv.Len() < 2*maxJSONBody {
		csv.WriteString("upload-ok,anna@dhbw.de\n")
	}
	ct, body := multipartFile(t, []byte(csv.String()))
	if w := s.do(http.MethodPost, path, uploadToken, ct, body); w.Code != http.StatusOK {
		t.Errorf("upload within the limit: %d %s", w.Code, w.Body)
	}

	ct, body = multipartFile(t, bytes.Repeat([]byte("a"), maxUploadBody+1))
	if w := s.do(http.MethodPost, path, uploadToken, ct, body); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("upload over the limit: %d %s", w.Code, w.Body)
	}
}

// brokenStore fails like a database whose message must not reach the client.
type brokenStore struct{ storage.Store }

const dbMessage = `pq: relation "sources" does not exist at character 15`

func (brokenStore) ListSources(context.Context) ([]common.Source, error) {
	return nil, errors.New(dbMessage)
}

func (brokenStore) ListGroups(context.Context, string, *uuid.UUID, int) ([]common.Group, error) {
	return nil, errors.New(dbMessage)
}

// A database error is answered with a generic 500 and logged in full.
func TestInternalErrorsAreNotReturned(t *testing.T) {
	s := newTestServer(t, brokenStore{storage.NewMemoryStore(zap.NewNop().Sugar())}, nil)
	path := "/v1/groups?source_id=" + uuid.NewString()
	w := s.do(http.MethodGet, path, readToken, "", nil)
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "pq:") {
		t.Errorf("%s: %d %s", path, w.Code, w.Body)
	}
	if n := s.logs.FilterMessage("request failed").FilterField(zap.Error(errors.New(dbMessage))).Len(); n != 1 {
		t.Errorf("logged %d of 1 errors", n)
	}
}

// X-Forwarded-For is believed only from a configured proxy; otherwise any client could pick the address the logs record.
func TestClientIPIsNotSpoofable(t *testing.T) {
	cases := map[string]struct {
		proxies []string
		want    string
	}{
		"no proxy trusted":     {nil, "10.1.2.3"},
		"the peer is a proxy":  {[]string{"10.0.0.0/8"}, "203.0.113.7"},
		"another proxy listed": {[]string{"192.168.0.0/16"}, "10.1.2.3"},
	}
	for name, tc := range cases {
		s := newTestServer(t, storage.NewMemoryStore(zap.NewNop().Sugar()), tc.proxies)
		req := httptest.NewRequest(http.MethodGet, "/v1/groups", nil)
		req.RemoteAddr = "10.1.2.3:4567"
		req.Header.Set("Authorization", "Bearer wrong")
		req.Header.Set("X-Forwarded-For", "203.0.113.7")
		s.router.ServeHTTP(httptest.NewRecorder(), req)

		entries := s.logs.FilterMessage("rejected request with invalid API token").All()
		if len(entries) != 1 || entries[0].ContextMap()["remote_addr"] != tc.want {
			t.Errorf("%s: logged %+v, want remote_addr %s", name, entries, tc.want)
		}

		// The access log of an accepted request names the same client.
		req = httptest.NewRequest(http.MethodGet, "/v1/relations", nil)
		req.RemoteAddr = "10.1.2.3:4567"
		req.Header.Set("Authorization", "Bearer "+readToken)
		req.Header.Set("X-Forwarded-For", "203.0.113.7")
		s.router.ServeHTTP(httptest.NewRecorder(), req)
		if n := s.logs.FilterMessageSnippet("GET /v1/relations → 200").FilterMessageSnippet("from " + tc.want).Len(); n != 1 {
			t.Errorf("%s: access log %+v, want the client %s", name, s.logs.FilterMessageSnippet("/v1/relations").All(), tc.want)
		}
	}
}

// An upload token replaces its own source and nothing else: no other source, no other route, not even a read.
func TestSourceUploadToken(t *testing.T) {
	s := newTestServer(t, storage.NewMemoryStore(zap.NewNop().Sugar()), nil)
	own := &common.Source{ID: uuid.New(), Name: "dualis", Type: common.SourceTypeCSV}
	other := &common.Source{ID: uuid.New(), Name: "kurse", Type: common.SourceTypeCSV}
	for _, src := range []*common.Source{own, other} {
		if err := s.store.CreateSource(context.Background(), src); err != nil {
			t.Fatal(err)
		}
	}
	upload := func(id string) int {
		ct, body := multipartFile(t, []byte("group,member,description\ndualis-ma-tmb26a,user:anna@dhbw.de,Kurs MA-TMB26A\n"))
		return s.do(http.MethodPost, "/v1/sync/sources/"+id+"/upload", uploadToken, ct, body).Code
	}

	if code := upload(own.ID.String()); code != http.StatusOK {
		t.Errorf("upload to own source: %d", code)
	}
	if code := upload(other.ID.String()); code != http.StatusForbidden {
		t.Errorf("upload to another source: %d", code)
	}
	if code := upload(uuid.NewString()); code != http.StatusForbidden {
		t.Errorf("upload to a missing source: %d", code)
	}
	if code := upload("not-a-uuid"); code != http.StatusForbidden {
		t.Errorf("upload to an invalid id: %d", code)
	}
	for _, r := range []struct{ method, path string }{
		{http.MethodGet, "/v1/groups/group:dualis-ma-tmb26a/members"},
		{http.MethodGet, "/v1/groups"},
		{http.MethodGet, "/v1/users/anna@dhbw.de/tokens"},
	} {
		if w := s.do(r.method, r.path, uploadToken, "", nil); w.Code != http.StatusForbidden {
			t.Errorf("%s %s with an upload token: %d %s", r.method, r.path, w.Code, w.Body)
		}
	}

	// No other token uploads: not a read token, not a resolve token.
	ct, body := multipartFile(t, []byte("kurs,anna@dhbw.de\n"))
	for _, token := range []string{readToken, resolveToken} {
		if w := s.do(http.MethodPost, "/v1/sync/sources/"+own.ID.String()+"/upload", token, ct, body); w.Code != http.StatusForbidden {
			t.Errorf("upload with %s: %d %s", token, w.Code, w.Body)
		}
	}
	if w := s.do(http.MethodPost, "/v1/sync/sources/"+own.ID.String()+"/upload", "wrong", ct, body); w.Code != http.StatusUnauthorized {
		t.Errorf("upload with an unknown token: %d %s", w.Code, w.Body)
	}
}

// A resolve token reaches exactly the routes the consuming services call and gets a 403 naming them everywhere else; read and write tokens keep reaching everything they did.
func TestResolveToken(t *testing.T) {
	s := newTestServer(t, storage.NewMemoryStore(zap.NewNop().Sugar()), nil)
	ctx := context.Background()
	addGroup(t, s, "kurs", "user:anna@dhbw.de")
	src := &common.Source{ID: uuid.New(), Name: "kurse", Type: common.SourceTypeCSV}
	if err := s.store.CreateSource(ctx, src); err != nil {
		t.Fatal(err)
	}

	allowed := []string{
		"/v1/users/anna@dhbw.de/tokens",
		"/v1/groups?q=kurs",
		"/v1/groups/group:kurs/members?recursive=true",
		"/v1/users?q=anna",
		"/v1/relations",
	}
	for _, path := range allowed {
		if w := s.do(http.MethodGet, path, resolveToken, "", nil); w.Code != http.StatusOK {
			t.Errorf("GET %s with a resolve token: %d %s", path, w.Code, w.Body)
		}
	}
	if w := s.do(http.MethodGet, "/v1/users/anna@dhbw.de/tokens", resolveToken, "", nil); !strings.Contains(w.Body.String(), "group:kurs") {
		t.Errorf("tokens: %s", w.Body)
	}

	refused := []struct{ method, path string }{
		{http.MethodPost, "/v1/sync/sources/" + src.ID.String() + "/upload"},
	}
	for _, r := range refused {
		w := s.do(r.method, r.path, resolveToken, "application/json", []byte(`{"id":"x","member":"user:mallory@dhbw.de"}`))
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "resolve token") || !strings.Contains(w.Body.String(), "GET /v1/users/{email}/tokens") {
			t.Errorf("%s %s with a resolve token: %d %s", r.method, r.path, w.Code, w.Body)
		}
	}
	if members, _ := s.store.GetDirectMembers(ctx, "kurs", ""); len(members) != 1 {
		t.Errorf("a resolve token changed the group: %v", members)
	}

	// A read token reads every route there is.
	for _, path := range allowed {
		if w := s.do(http.MethodGet, path, readToken, "", nil); w.Code != http.StatusOK {
			t.Errorf("GET %s with a read token: %d %s", path, w.Code, w.Body)
		}
	}
	if w := s.do(http.MethodGet, "/v1/relations", "resolve-token-wrong", "", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("unknown token: %d %s", w.Code, w.Body)
	}
}

// addGroup creates a local group with members, as a test's setup.
func addGroup(t *testing.T, s testServer, id string, members ...string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.svc.CreateGroup(ctx, system, id, "", "", "", nil); err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		if err := s.svc.AddMember(ctx, system, "group:"+id, "", m, nil); err != nil {
			t.Fatal(err)
		}
	}
}

// The routes nobody called are gone: groups and sources change only under /v1/manage, and the token-guarded health and statistics routes are replaced by /healthz and /readyz. They answer 404 whatever the token, before any authentication.
func TestRemovedRoutesAreNotFound(t *testing.T) {
	s := newTestServer(t, storage.NewMemoryStore(zap.NewNop().Sugar()), nil)
	addGroup(t, s, "kurs", "user:anna@dhbw.de")
	id := uuid.NewString()
	for _, r := range []struct{ method, path string }{
		{http.MethodPost, "/v1/groups"},
		{http.MethodGet, "/v1/groups/group:kurs"},
		{http.MethodPatch, "/v1/groups/group:kurs"},
		{http.MethodPut, "/v1/groups/group:kurs"},
		{http.MethodDelete, "/v1/groups/group:kurs"},
		{http.MethodPost, "/v1/groups/group:kurs/members"},
		{http.MethodDelete, "/v1/groups/group:kurs/members/user:anna@dhbw.de"},
		{http.MethodGet, "/v1/sync/sources"},
		{http.MethodPost, "/v1/sync/sources"},
		{http.MethodGet, "/v1/sync/sources/" + id},
		{http.MethodPut, "/v1/sync/sources/" + id},
		{http.MethodDelete, "/v1/sync/sources/" + id},
		{http.MethodPost, "/v1/sync/sources/" + id + "/trigger"},
		{http.MethodGet, "/v1/sync/sources/" + id + "/log"},
		{http.MethodGet, "/v1/admin/health"},
		{http.MethodGet, "/v1/admin/stats"},
	} {
		for _, token := range []string{readToken, resolveToken, uploadToken, "wrong"} {
			if w := s.do(r.method, r.path, token, "application/json", []byte(`{"id":"x"}`)); w.Code != http.StatusNotFound {
				t.Errorf("%s %s with %s: %d %s", r.method, r.path, token, w.Code, w.Body)
			}
		}
	}
	if members, _ := s.store.GetDirectMembers(context.Background(), "kurs", ""); len(members) != 1 {
		t.Errorf("the group changed: %v", members)
	}
}

// The former write token is no token any more: 401 everywhere, on the upload too.
func TestWriteTokenIsGone(t *testing.T) {
	s := newTestServer(t, storage.NewMemoryStore(zap.NewNop().Sugar()), nil)
	src := &common.Source{ID: uuid.New(), Name: "dualis", Type: common.SourceTypeCSV}
	if err := s.store.CreateSource(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if w := s.do(http.MethodGet, "/v1/groups", writeToken, "", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("read with the former write token: %d %s", w.Code, w.Body)
	}
	ct, body := multipartFile(t, []byte("kurs,anna@dhbw.de\n"))
	if w := s.do(http.MethodPost, "/v1/sync/sources/"+src.ID.String()+"/upload", writeToken, ct, body); w.Code != http.StatusUnauthorized {
		t.Errorf("upload with the former write token: %d %s", w.Code, w.Body)
	}
}
