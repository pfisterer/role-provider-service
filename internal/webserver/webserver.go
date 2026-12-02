package webserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"gorm.io/gorm"

	ginzap "github.com/gin-contrib/zap"
	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/ginweb"
	"github.com/pfisterer/cloud-self-service-golib/logging"
	"github.com/pfisterer/role-provider-service/internal/generated_docs"
	"github.com/pfisterer/role-provider-service/internal/groupmgmt"
	"github.com/pfisterer/role-provider-service/internal/storage"
	syncp "github.com/pfisterer/role-provider-service/internal/sync"
	"go.uber.org/zap"
)

// SetupConfig holds all dependencies needed to wire the HTTP router.
type SetupConfig struct {
	DevMode        bool
	Log            *zap.SugaredLogger
	// APITokens are the read tokens: every GET under /v1 outside /v1/manage. Nothing under /v1 writes with an API token; groups change under /v1/manage, sources in the deployment (SYNC_SOURCES), the upload takes an upload token.
	APITokens []string
	// APIResolveTokens may call only the read routes the consuming services need (see resolveRoutes).
	APIResolveTokens []string
	// SourceUploadTokens may each upload to one sync source and do nothing else.
	SourceUploadTokens []SourceUploadToken
	GroupSvc           *groupmgmt.Service
	Store              storage.Store
	SyncEngine         *syncp.Engine
	MaxResponseLimit   int // global upper bound on list endpoints; 0 → default of 50
	// CORSAllowedOrigins are the browser origins allowed to call /v1
	// cross-origin. Empty means none — see ginweb.EnableCORS.
	CORSAllowedOrigins []string
	// TrustedProxies are the addresses or CIDRs of reverse proxies whose X-Forwarded-For is believed. Empty trusts none, so the client IP in the logs is the peer's address and cannot be set by the client.
	TrustedProxies []string
	// Verifier checks the ID tokens of people signed in at the self-service UI. Nil (and no DevAuthUser) leaves /v1/manage out entirely.
	Verifier TokenVerifier
	// DevAuthUser is the development sign-in for /v1/manage: every request without an Authorization header is this person. Only with DevMode and without a Verifier; SetupRouter refuses anything else, so a production configuration can never reach it.
	DevAuthUser string
	// AdminTokens maintain every local group and may act on behalf of another person (e.g. group:root-admin).
	AdminTokens []string
	// LocalSourceName is the name of the local source, shown next to its groups.
	LocalSourceName string
}

// SetupRouter configures and returns the Gin engine.
func SetupRouter(cfg SetupConfig) (*gin.Engine, error) {
	if cfg.DevMode {
		gin.SetMode(gin.TestMode)
	} else {
		gin.SetMode(gin.ReleaseMode)
	}

	router := gin.New()
	// Gin trusts every proxy by default, which lets any client choose the address c.ClientIP() reports.
	if err := router.SetTrustedProxies(cfg.TrustedProxies); err != nil {
		return nil, fmt.Errorf("trusted proxies: %w", err)
	}

	if cfg.DevMode {
		router.Use(ginweb.DisableCaching())
	}

	// Pipe Gin logs through Zap.
	ginLogWriter := &logging.Writer{Logger: cfg.Log, Level: cfg.Log.Level()}
	gin.DefaultWriter = ginLogWriter
	gin.DefaultErrorWriter = ginLogWriter
	router.Use(ginzap.RecoveryWithZap(cfg.Log.Desugar(), true))

	// The probes, without authentication: /healthz (the process serves) and /readyz (the database answers), so a new pod gets traffic only once it can answer and Kubernetes has something to wait for during a rollout.
	probes(cfg.Store).Mount(router)

	// Documentation routes (unauthenticated).
	router.GET("/swagger.json", func(c *gin.Context) {
		c.Header("Content-Type", "application/json; charset=utf-8")
		c.String(http.StatusOK, generated_docs.SwaggerJSON)
	})
	router.GET("/", func(c *gin.Context) {
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, strings.ReplaceAll(indexHTML, "__VERSION__", appVersion))
	})

	// People maintaining groups, through the self-service UI: an ID token instead of an API token, and nothing but /v1/manage. Registered as a group of its own, so the API-token middleware below never sees these requests and the person middleware never sees the others.
	identify, err := manageIdentity(cfg)
	if err != nil {
		return nil, err
	}
	if identify != nil {
		manage := router.Group("/v1/manage")
		// No CORS here: the UI calls through its own proxy, same-origin. What stays necessary is refusing writes a page from elsewhere makes the browser send — the proxy turns the session cookie into the bearer this route accepts.
		manage.Use(ginweb.RejectCrossOriginWrites(ginweb.CrossOriginOptions{DevMode: cfg.DevMode, Log: cfg.Log}))
		manage.Use(limitRequestBody(), personAuthMiddleware(identify, cfg.GroupSvc, cfg.AdminTokens, cfg.Log))
		if cfg.DevMode {
			manage.Use(debugLoggingMiddleware(cfg.Log))
		} else {
			manage.Use(accessLoggingMiddleware(cfg.Log))
		}
		registerManageRoutes(manage, cfg.GroupSvc, cfg.LocalSourceName, cfg.MaxResponseLimit)
		registerManageSourceRoutes(manage, cfg.GroupSvc, cfg.Store, cfg.SyncEngine)
	}

	// CORS.
	apiGroup := router.Group("/v1")
	ginweb.EnableCORS(apiGroup, ginweb.CORSOptions{
		AllowedOrigins: cfg.CORSAllowedOrigins,
		DevMode:        cfg.DevMode,
		AllowMethods:   []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		Log:            cfg.Log,
	})

	apiGroup.Use(limitRequestBody())

	// Authentication.
	apiGroup.Use(BearerAuthMiddleware(cfg.APITokens, cfg.APIResolveTokens, cfg.SourceUploadTokens, cfg.Log))
	// Response bodies here are group memberships: names and mail addresses of
	// real people. That belongs in a local debug session, never in the cluster's
	// central log storage — so this middleware exists only in dev mode.
	if cfg.DevMode {
		apiGroup.Use(debugLoggingMiddleware(cfg.Log))
	} else {
		apiGroup.Use(accessLoggingMiddleware(cfg.Log))
	}

	// Route registration: reads for the services, and the upload of a sync server. Everything that changes groups or sources is under /v1/manage.
	registerGroupRoutes(apiGroup, cfg.GroupSvc, cfg.MaxResponseLimit)
	registerUserRoutes(apiGroup, cfg.GroupSvc, cfg.Store, cfg.MaxResponseLimit)
	registerSyncRoutes(apiGroup, cfg.SyncEngine, requireOwnSource(cfg.Store, cfg.Log))

	return router, nil
}

// manageIdentity decides how /v1/manage tells who a request comes from: the ID token, or in development the dev user. Nil leaves /v1/manage out. The dev sign-in needs development mode and excludes OIDC: with an identity provider configured the deployment is a real one, and a request without a bearer silently becoming somebody there is exactly what must never happen.
func manageIdentity(cfg SetupConfig) (identifyFunc, error) {
	devUser := strings.ToLower(strings.TrimSpace(cfg.DevAuthUser))
	switch {
	case devUser == "" && cfg.Verifier == nil:
		return nil, nil
	case devUser == "":
		return oidcIdentity(cfg.Verifier, cfg.Log), nil
	case !cfg.DevMode:
		return nil, fmt.Errorf("DEV_AUTH_USER is only allowed in development mode (API_MODE=development)")
	case cfg.Verifier != nil:
		return nil, fmt.Errorf("DEV_AUTH_USER and OIDC exclude each other: set one of them")
	}
	cfg.Log.Warnw("DEVELOPMENT SIGN-IN ACTIVE: every /v1/manage request without an Authorization header is this person, nothing is verified — never run this way anywhere but locally", "dev_auth_user", devUser)
	return devIdentity(devUser), nil
}

// indexHTML is a plain landing page. It deliberately embeds NO third-party
// script: the previous version pulled swagger-ui from unpkg.com on every load —
// an unpinned, unverified script from a foreign host running on one of our own
// origins. The spec is served next door as swagger.json; point any local
// swagger-ui / editor at it, or read it with curl.
const indexHTML = `<!DOCTYPE html>
<html>
<head>
  <title>role-provider-service API</title>
  <meta charset="utf-8"/>
  <meta name="viewport" content="width=device-width, initial-scale=1"/>
  <style>
    body { font: 15px/1.5 system-ui, sans-serif; margin: 3rem auto; max-width: 42rem; padding: 0 1rem; color: #222; }
    code { background: #f2f2f2; padding: .1rem .3rem; border-radius: 3px; }
    footer { margin-top: 3rem; color: #888; font-size: 12px; }
    @media (prefers-color-scheme: dark) {
      body { background: #111; color: #eee; }
      code { background: #222; }
      a { color: #7ab7ff; }
    }
  </style>
</head>
<body>
  <h1>role-provider-service</h1>
  <p>Group and role directory. Every <code>/v1</code> endpoint requires a bearer token:
     <code>Authorization: Bearer &lt;token&gt;</code>. Services use API tokens: resolve tokens reach only the routes consumers call (a person's tokens, group and user search, a group's members, relations), read tokens may read every route outside <code>/v1/manage</code>, and an upload token only replaces its one sync source. No API token changes groups or sources.
     <code>/v1/manage</code> takes no API token but the ID token of a person signed in at the self-service UI; groups are maintained there, and admins see the sources, which the deployment defines.</p>
  <p>API specification: <a href="swagger.json">swagger.json</a> (OpenAPI 2.0).</p>
  <footer>v__VERSION__</footer>
</body>
</html>`

type capturingWriter struct {
	gin.ResponseWriter
	body *bytes.Buffer
}

func (w *capturingWriter) Write(b []byte) (int, error) {
	w.body.Write(b)
	return w.ResponseWriter.Write(b)
}

// accessLoggingMiddleware is the production counterpart of
// debugLoggingMiddleware: same one line per request, but without the response
// body, which on this service is personal data. It names the client: behind a proxy listed in TRUSTED_PROXIES the address it forwards (X-Forwarded-For), otherwise the peer.
func accessLoggingMiddleware(log *zap.SugaredLogger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		log.Infof("%s %s → %d (%s) from %s", c.Request.Method, requestPath(c),
			c.Writer.Status(), time.Since(start).Round(time.Millisecond), c.ClientIP())
		logRequestErrors(c, log)
	}
}

// logRequestErrors logs the errors a handler attached with c.Error — those whose text the client does not get (see internalError).
func logRequestErrors(c *gin.Context, log *zap.SugaredLogger) {
	for _, e := range c.Errors {
		// A client that hangs up before the answer (closed tab, timeout on its side) cancels the request context; that is not a fault of this service, so it is no error line.
		if errors.Is(e.Err, context.Canceled) {
			log.Infow("request canceled by client", "method", c.Request.Method, "path", c.Request.URL.Path, zap.Error(e.Err))
			continue
		}
		log.Errorw("request failed", "method", c.Request.Method, "path", c.Request.URL.Path, "status", c.Writer.Status(), zap.Error(e.Err))
	}
}

// requestPath is the request path with its query string, if any.
func requestPath(c *gin.Context) string {
	path := c.Request.URL.Path
	if q := c.Request.URL.RawQuery; q != "" {
		path += "?" + q
	}
	return path
}

// debugLoggingMiddleware additionally logs the response body. Dev mode only —
// see the wiring in SetupRouter.
func debugLoggingMiddleware(log *zap.SugaredLogger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		cw := &capturingWriter{ResponseWriter: c.Writer, body: &bytes.Buffer{}}
		c.Writer = cw
		c.Next()
		path := requestPath(c)
		elapsed := time.Since(start).Round(time.Millisecond)
		body := bytes.TrimSpace(cw.body.Bytes())
		if len(body) > 0 {
			var pretty bytes.Buffer
			if err := json.Indent(&pretty, body, "  ", "  "); err == nil {
				log.Infof("%s %s (%s)\n  %s", c.Request.Method, path, elapsed, pretty.String())
			} else {
				log.Infof("%s %s (%s)", c.Request.Method, path, elapsed)
			}
		} else {
			log.Infof("%s %s (%s)", c.Request.Method, path, elapsed)
		}
		logRequestErrors(c, log)
	}
}

// probes are the readiness checks of /readyz: the database, when the store has one (PostgresStore). The identity provider is not checked: API tokens work without it, and the person routes report its errors themselves.
func probes(store storage.Store) *ginweb.Health {
	h := &ginweb.Health{}
	if pg, ok := store.(interface{ DB() *gorm.DB }); ok && pg.DB() != nil {
		db := pg.DB()
		h.AddCheck("database", func(ctx context.Context) error {
			sqlDB, err := db.DB()
			if err != nil {
				return err
			}
			return sqlDB.PingContext(ctx)
		})
	}
	return h
}
