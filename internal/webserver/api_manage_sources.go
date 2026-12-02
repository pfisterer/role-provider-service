package webserver

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/pfisterer/role-provider-service/internal/common"
	"github.com/pfisterer/role-provider-service/internal/groupmgmt"
	"github.com/pfisterer/role-provider-service/internal/storage"
	syncp "github.com/pfisterer/role-provider-service/internal/sync"
)

// registerManageSourceRoutes lets admins maintain the sync sources through the self-service UI: list, look at, create, change and delete CSV and LDIF sources, run a sync of the keycloak source and read every source's sync log. Upload tokens are not part of it: they stay deployment secrets (SOURCE_UPLOAD_TOKENS), and the upload itself stays with the sync server (POST /v1/sync/sources/{id}/upload).
func registerManageSourceRoutes(rg *gin.RouterGroup, svc *groupmgmt.Service, store storage.Store, engine *syncp.Engine, scheduler *syncp.Scheduler) {
	s := rg.Group("/sources", requireAdmin())
	s.GET("", manageListSources(svc))
	s.POST("", manageCreateSource(svc, store))
	s.GET("/:id", manageGetSource(svc))
	s.PUT("/:id", manageUpdateSource(svc, store, scheduler))
	s.DELETE("/:id", manageDeleteSource(svc, store, scheduler))
	s.POST("/:id/sync", manageSyncSource(svc, engine))
	s.GET("/:id/log", manageSourceLog(store))
}

// requireAdmin refuses everybody but admins — judged, like everything under /v1/manage, on the person the request acts for, so an admin acting for somebody else has that person's rights here too.
func requireAdmin() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !callerOf(c).Admin {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden: only admins manage sources"})
			return
		}
		c.Next()
	}
}

// sourceNamePattern keeps a source name usable as the key of its upload token in SOURCE_UPLOAD_TOKENS ("<source>=<token>,…") and readable next to its groups.
var sourceNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

type manageCreateSourceRequest struct {
	// Name of the source, shown next to its groups; also the key of its upload token in the deployment (SOURCE_UPLOAD_TOKENS).
	Name string `json:"name" binding:"required"`
	// Type is "csv" or "ldif"; the keycloak and the local source come from the configuration.
	Type string `json:"type" binding:"required"`
	// DNEmailRegexp (LDIF only, required there) extracts the address from a member DN; its first capture group is the address.
	DNEmailRegexp string `json:"dn_email_regexp"`
	// GroupRelationRegexp (LDIF only, optional) maps a group CN onto a relation of another group via the named captures "group" and "relation".
	GroupRelationRegexp string `json:"group_relation_regexp"`
	// ReservedNames are globs of the group ids only this source may create ("*" for any run of characters).
	ReservedNames []string `json:"reserved_names"`
}

type manageUpdateSourceRequest struct {
	// Name of the source. Renaming a source that has an upload token needs the deployment's SOURCE_UPLOAD_TOKENS changed too, as the token is issued for the name.
	Name string `json:"name" binding:"required"`
	// DNEmailRegexp (LDIF only, required there) extracts the address from a member DN.
	DNEmailRegexp string `json:"dn_email_regexp"`
	// GroupRelationRegexp (LDIF only, optional) maps a group CN onto a relation of another group.
	GroupRelationRegexp string `json:"group_relation_regexp"`
	// ReservedNames replace the source's reserved names; empty or missing clears them.
	ReservedNames []string `json:"reserved_names"`
}

// manageListSources godoc
//
//	@Summary		Every source
//	@Description	The sources with their number of groups, last sync, type, schedule and reserved names, the local one first: its groups are maintained here, the others are read-only copies of their sync. Admins only.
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

// manageCreateSource godoc
//
//	@Summary		Create a source
//	@Description	Registers a CSV or LDIF source. Such a source takes its data only by upload (POST /v1/sync/sources/{id}/upload, with the upload token the deployment issues for the source's name), so it has no schedule. A name another source has is refused (409), as are reserved names that match a group of another source (409). Admins only.
//	@Tags			manage
//	@Accept			json
//	@Produce		json
//	@Security		Bearer
//	@Param			body	body		manageCreateSourceRequest	true	"The source"
//	@Success		201		{object}	groupmgmt.SourceSummary
//	@Failure		400		{object}	map[string]any	"Bad request"
//	@Failure		403		{object}	map[string]any	"Not an admin"
//	@Failure		409		{object}	map[string]any	"Name taken, or reserved names taken"
//	@ID				manageCreateSource
//	@Router			/v1/manage/sources [post]
func manageCreateSource(svc *groupmgmt.Service, store storage.Store) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req manageCreateSourceRequest
		if !bindJSON(c, &req) {
			return
		}
		typ := strings.ToLower(strings.TrimSpace(req.Type))
		if typ != common.SourceTypeCSV && typ != common.SourceTypeLDIF {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("type must be %q or %q", common.SourceTypeCSV, common.SourceTypeLDIF)})
			return
		}
		src := &common.Source{ID: uuid.New(), Type: typ}
		if !applySourceFields(c, store, src, req.Name, req.DNEmailRegexp, req.GroupRelationRegexp, req.ReservedNames) {
			return
		}
		if err := store.CreateSource(c.Request.Context(), src); err != nil {
			internalError(c, err)
			return
		}
		respondSource(c, svc, src.ID, http.StatusCreated)
	}
}

// manageUpdateSource godoc
//
//	@Summary		Change a source
//	@Description	Replaces name, regexps and reserved names of a CSV or LDIF source; a schedule stored by an older version is cleared, as such a source syncs by upload only. The local and the keycloak source come from the configuration and are refused (409). Renaming a source with an upload token needs SOURCE_UPLOAD_TOKENS changed in the deployment, since the token is issued for the name. Admins only.
//	@Tags			manage
//	@Accept			json
//	@Produce		json
//	@Security		Bearer
//	@Param			id		path		string						true	"Source UUID"
//	@Param			body	body		manageUpdateSourceRequest	true	"The new settings"
//	@Success		200		{object}	groupmgmt.SourceSummary
//	@Failure		400		{object}	map[string]any	"Bad request"
//	@Failure		403		{object}	map[string]any	"Not an admin"
//	@Failure		404		{object}	map[string]any	"Not found"
//	@Failure		409		{object}	map[string]any	"The local or keycloak source, name taken, or reserved names taken"
//	@ID				manageUpdateSource
//	@Router			/v1/manage/sources/{id} [put]
func manageUpdateSource(svc *groupmgmt.Service, store storage.Store, scheduler *syncp.Scheduler) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := sourceID(c)
		if !ok {
			return
		}
		var req manageUpdateSourceRequest
		if !bindJSON(c, &req) {
			return
		}
		src, ok := maintainableSource(c, store, id)
		if !ok {
			return
		}
		if !applySourceFields(c, store, src, req.Name, req.DNEmailRegexp, req.GroupRelationRegexp, req.ReservedNames) {
			return
		}
		src.Schedule = ""
		if err := store.UpdateSource(c.Request.Context(), src); err != nil {
			internalError(c, err)
			return
		}
		scheduler.Unregister(id)
		respondSource(c, svc, id, http.StatusOK)
	}
}

// manageDeleteSource godoc
//
//	@Summary		Delete a source
//	@Description	Deletes a CSV or LDIF source and every membership it brought. Its groups stay, empty, and pass to the local source, where they can be filled again; each group's history records the admin. The local and the keycloak source come from the configuration and are refused (409). Admins only.
//	@Tags			manage
//	@Security		Bearer
//	@Param			id	path	string	true	"Source UUID"
//	@Success		204	"Deleted"
//	@Failure		400	{object}	map[string]any	"Invalid UUID"
//	@Failure		403	{object}	map[string]any	"Not an admin"
//	@Failure		404	{object}	map[string]any	"Not found"
//	@Failure		409	{object}	map[string]any	"The local or keycloak source"
//	@ID				manageDeleteSource
//	@Router			/v1/manage/sources/{id} [delete]
func manageDeleteSource(svc *groupmgmt.Service, store storage.Store, scheduler *syncp.Scheduler) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := sourceID(c)
		if !ok {
			return
		}
		src, ok := maintainableSource(c, store, id)
		if !ok {
			return
		}
		scheduler.Unregister(id)
		if err := store.DeleteSource(c.Request.Context(), id); err != nil {
			internalError(c, err)
			return
		}
		// Every group belongs to a source; the deleted one's pass to the local source rather than to nobody.
		if _, err := svc.Adopt(c.Request.Context(), callerOf(c), nil, fmt.Sprintf("source %q was deleted", src.Name)); err != nil {
			internalError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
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

// maintainableSource loads a source for a change here and answers the request itself when there is none, or when it is one the configuration defines: the local source (its groups are maintained one by one) and the keycloak source (its schedule and reserved names come from KEYCLOAK_* and are restored at every start).
func maintainableSource(c *gin.Context, store storage.Store, id uuid.UUID) (*common.Source, bool) {
	src, err := store.GetSource(c.Request.Context(), id)
	if err != nil {
		respondError(c, err)
		return nil, false
	}
	switch src.Type {
	case common.SourceTypeLocal:
		c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("source %q is the local source; its groups are maintained one by one", src.Name)})
		return nil, false
	case common.SourceTypeKeycloak:
		c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("source %q is configured by the deployment (KEYCLOAK_*)", src.Name)})
		return nil, false
	}
	return src, true
}

// applySourceFields checks and sets what an admin may set on a CSV or LDIF source, answering the request itself when something is wrong: 400 for a malformed name, regexp or reserved name, 409 for a name or reservation another source has.
func applySourceFields(c *gin.Context, store storage.Store, src *common.Source, name, dnEmailRegexp, groupRelationRegexp string, reserved []string) bool {
	name = strings.TrimSpace(name)
	if !sourceNamePattern.MatchString(name) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name must be 1 to 64 letters, digits, '.', '_' or '-', starting with a letter or digit"})
		return false
	}
	sources, err := store.ListSources(c.Request.Context())
	if err != nil {
		internalError(c, err)
		return false
	}
	for _, other := range sources {
		// Upload tokens and the group pages name a source by its name, so two sources of one name would share a token and a tree.
		if other.ID != src.ID && strings.EqualFold(other.Name, name) {
			c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("a source named %q exists", other.Name)})
			return false
		}
	}
	if err := syncp.CheckRegexps(src.Type, dnEmailRegexp, groupRelationRegexp); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return false
	}
	globs, err := syncp.NormalizeReservedNames(reserved)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return false
	}
	if err := syncp.CheckReservation(c.Request.Context(), store, src.ID, globs); err != nil {
		if errors.Is(err, syncp.ErrReservationConflict) {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		} else {
			internalError(c, err)
		}
		return false
	}
	src.Name, src.DNEmailRegexp, src.GroupRelationRegexp, src.ReservedNames = name, dnEmailRegexp, groupRelationRegexp, globs
	return true
}
