package webserver

import (
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pfisterer/role-provider-service/internal/common"
	"github.com/pfisterer/role-provider-service/internal/groupmgmt"
	"github.com/pfisterer/role-provider-service/internal/storage"
	syncp "github.com/pfisterer/role-provider-service/internal/sync"
)

// registerManageSourceRoutes shows admins the sync sources in the self-service UI: list them, look at one, read its sync log and run a sync of the keycloak source now. The sources themselves come from the deployment only (the local source, KEYCLOAK_*, SYNC_SOURCES), so nothing here creates, changes or deletes one; upload tokens stay deployment secrets too (SOURCE_UPLOAD_TOKENS), and the upload stays with the sync server (POST /v1/sync/sources/{id}/upload).
func registerManageSourceRoutes(rg *gin.RouterGroup, svc *groupmgmt.Service, store storage.Store, engine *syncp.Engine) {
	s := rg.Group("/sources", requireAdmin())
	s.GET("", manageListSources(svc))
	s.GET("/:id", manageGetSource(svc))
	s.POST("/:id/sync", manageSyncSource(svc, engine))
	s.GET("/:id/log", manageSourceLog(store))
}

// requireAdmin refuses everybody but admins — judged, like everything under /v1/manage, on the person the request acts for, so an admin acting for somebody else has that person's rights here too.
func requireAdmin() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !callerOf(c).Admin {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden: only admins see the sources"})
			return
		}
		c.Next()
	}
}

// manageListSources godoc
//
//	@Summary		Every source
//	@Description	The sources with their number of groups, last sync, type, schedule, reserved names and whether the deployment configures them, the local one first: its groups are maintained here, the others are read-only copies of their sync. The sources come from the deployment (the local source, KEYCLOAK_*, SYNC_SOURCES); nothing in the API creates, changes or deletes one. Admins only.
//	@Tags			manage
//	@Produce		json
//	@Security		Bearer
//	@Success		200	{array}		groupmgmt.SourceSummary
//	@Failure		401	{object}	map[string]any	"Not signed in"
//	@Failure		403	{object}	map[string]any	"Not an admin"
//	@ID				manageListSources
//	@Router			/v1/manage/sources [get]
func manageListSources(svc *groupmgmt.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		sources, err := svc.Sources(c.Request.Context(), callerOf(c))
		if err != nil {
			respondError(c, err)
			return
		}
		c.JSON(http.StatusOK, sources)
	}
}

// manageGetSource godoc
//
//	@Summary		A source
//	@Description	One source as the list shows it. Admins only.
//	@Tags			manage
//	@Produce		json
//	@Security		Bearer
//	@Param			id	path		string	true	"Source UUID"
//	@Success		200	{object}	groupmgmt.SourceSummary
//	@Failure		400	{object}	map[string]any	"Invalid UUID"
//	@Failure		403	{object}	map[string]any	"Not an admin"
//	@Failure		404	{object}	map[string]any	"Not found"
//	@ID				manageGetSource
//	@Router			/v1/manage/sources/{id} [get]
func manageGetSource(svc *groupmgmt.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := sourceID(c)
		if !ok {
			return
		}
		respondSource(c, svc, id, http.StatusOK)
	}
}

// manageSyncSource godoc
//
//	@Summary		Sync a source now
//	@Description	Runs a sync of a source that reads its data itself, i.e. the keycloak source, and returns the source with its new status. A CSV or LDIF source takes its data only by upload and is refused (422), as is the local source. A sync that fails is a 422 with the reason; it is in the sync log too. Admins only.
//	@Tags			manage
//	@Produce		json
//	@Security		Bearer
//	@Param			id	path		string	true	"Source UUID"
//	@Success		200	{object}	groupmgmt.SourceSummary
//	@Failure		400	{object}	map[string]any	"Invalid UUID"
//	@Failure		403	{object}	map[string]any	"Not an admin"
//	@Failure		404	{object}	map[string]any	"Not found"
//	@Failure		422	{object}	map[string]any	"Not a source that reads its data itself, or the sync failed"
//	@ID				manageSyncSource
//	@Router			/v1/manage/sources/{id}/sync [post]
func manageSyncSource(svc *groupmgmt.Service, engine *syncp.Engine) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := sourceID(c)
		if !ok {
			return
		}
		if err := engine.RunSync(c.Request.Context(), id, nil); err != nil {
			respondSyncError(c, err)
			return
		}
		respondSource(c, svc, id, http.StatusOK)
	}
}

// manageSourceLog godoc
//
//	@Summary		Sync log of a source
//	@Description	The most recent sync runs of a source, newest first: when, how many memberships were added and removed, the error of a failed run and the notes of a successful one (for the keycloak source, attribute values no rule maps). Admins only.
//	@Tags			manage
//	@Produce		json
//	@Security		Bearer
//	@Param			id		path		string	true	"Source UUID"
//	@Param			limit	query		int		false	"Maximum entries (at most 100)"	default(20)
//	@Success		200		{array}		common.SyncLog
//	@Failure		400		{object}	map[string]any	"Invalid UUID"
//	@Failure		403		{object}	map[string]any	"Not an admin"
//	@Failure		404		{object}	map[string]any	"Not found"
//	@ID				manageSourceLog
//	@Router			/v1/manage/sources/{id}/log [get]
func manageSourceLog(store storage.Store) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := sourceID(c)
		if !ok {
			return
		}
		if _, err := store.GetSource(c.Request.Context(), id); err != nil {
			respondError(c, err)
			return
		}
		limit := 20
		if n, err := strconv.Atoi(c.Query("limit")); err == nil && n > 0 && n <= 100 {
			limit = n
		}
		logs, err := store.ListSyncLogs(c.Request.Context(), id, limit)
		if err != nil {
			internalError(c, err)
			return
		}
		if logs == nil {
			logs = []common.SyncLog{}
		}
		c.JSON(http.StatusOK, logs)
	}
}

// sourceID parses the source id of the path and answers 400 itself when it is no UUID.
func sourceID(c *gin.Context) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid source id"})
		return uuid.Nil, false
	}
	return id, true
}

// respondSource answers with the source as the list shows it.
func respondSource(c *gin.Context, svc *groupmgmt.Service, id uuid.UUID, status int) {
	src, err := svc.Source(c.Request.Context(), callerOf(c), id)
	if err != nil {
		respondError(c, err)
		return
	}
	c.JSON(status, src)
}
