package webserver

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/role-provider-service/internal/groupmgmt"
)

// registerGroupRoutes serves the services: reading groups and their members with an API token. Groups are changed only by the people maintaining them, under /v1/manage.
func registerGroupRoutes(rg *gin.RouterGroup, svc *groupmgmt.Service, maxLimit int) {
	g := rg.Group("/groups")
	g.GET("", listGroups(svc, maxLimit))
	g.GET("/:token/members", listMembers(svc))
	rg.GET("/relations", listRelations(svc))
}

// listRelations godoc
//
//	@Summary		List group relations
//	@Description	Returns the relations a group can carry, "member" first. Every relation implies membership; a user holding relation R in group G gets the token "group:G#R" in addition to "group:G".
//	@Tags			groups
//	@Produce		json
//	@Security		Bearer
//	@Success		200	{array}		string			"Relation names"
//	@Failure		401	{object}	map[string]any	"Unauthorized"
//	@ID				listRelations
//	@Router			/v1/relations [get]
func listRelations(svc *groupmgmt.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(http.StatusOK, svc.Relations())
	}
}

// listGroups godoc
//
//	@Summary		List groups
//	@Description	Returns groups, optionally filtered by search query and/or sync source ID. With id (repeatable, at most 100) it returns exactly the groups with these ids instead, sorted by id, each with its kind and display name — how a consumer looks up the groups of a person's tokens in one call. An id may be given as a token ("group:x") or with a relation ("x#dozent"), which stands for the group; ids that do not exist are left out. id cannot be combined with q or source.
//	@Tags			groups
//	@Produce		json
//	@Security		Bearer
//	@Param			q		query		string		false	"Search query (matches ID, display name, description, kind or source name)"
//	@Param			source	query		string		false	"Filter by sync source UUID"
//	@Param			id		query		[]string	false	"Group ids to look up (repeat the parameter)"	collectionFormat(multi)
//	@Param			limit	query		int			false	"Maximum results to return (not with id)"	default(50)
//	@Success		200		{array}		common.Group
//	@Failure		400		{object}	map[string]any	"id combined with q or source, too many or malformed ids"
//	@Failure		401		{object}	map[string]any	"Unauthorized"
//	@Failure		500		{object}	map[string]any	"Internal server error"
//	@ID				listGroups
//	@Router			/v1/groups [get]
func listGroups(svc *groupmgmt.Service, maxLimit int) gin.HandlerFunc {
	return func(c *gin.Context) {
		query := c.Query("q")
		sourceID := c.Query("source")
		if ids, ok := c.GetQueryArray("id"); ok {
			if query != "" || sourceID != "" {
				c.JSON(http.StatusBadRequest, gin.H{"error": "id cannot be combined with q or source"})
				return
			}
			groups, err := svc.GroupsByID(c.Request.Context(), ids)
			if err != nil {
				respondError(c, err)
				return
			}
			c.JSON(http.StatusOK, groups)
			return
		}
		limit := maxLimit
		if raw := c.Query("limit"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n > 0 {
				limit = n
			}
		}
		if limit > maxLimit {
			limit = maxLimit
		}
		groups, err := svc.ListGroups(c.Request.Context(), query, sourceID, limit)
		if err != nil {
			respondError(c, err)
			return
		}
		c.JSON(http.StatusOK, groups)
	}
}

type createGroupRequest struct {
	ID          string `json:"id" binding:"required"`
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
	// Kind of the group (GROUP_KINDS, see GET /v1/manage/me); empty means none.
	Kind string `json:"kind,omitempty"`
	// Managers may maintain the group: user:<email>, group:<id> or group:<id>#<relation>.
	Managers []string `json:"managers,omitempty"`
}

type updateGroupRequest struct {
	DisplayName string `json:"display_name"`
	Description string `json:"description"`
	// Kind, if present, sets the group's kind ("" clears it); absent leaves it as it is. Admins only.
	Kind *string `json:"kind,omitempty"`
}

// listMembers godoc
//
//	@Summary		List group members
//	@Description	Returns the members of a group holding a relation (default "member", i.e. everyone in the group — every relation implies membership). By default resolves members transitively (recursive=true); a sub-group contributes all of its members, or, entered as group:<id>#<relation>, only those holding that relation in it. Set recursive=false for direct members only. A sub-group entered with a relation is listed as group:<id>#<relation>.
//	@Tags			groups
//	@Produce		json
//	@Security		Bearer
//	@Param			token		path		string	true	"Group token"
//	@Param			recursive	query		bool	false	"Expand sub-groups recursively"	default(true)
//	@Param			relation	query		string	false	"Relation to list (see /v1/relations)"	default(member)
//	@Success		200			{array}		string	"List of member tokens"
//	@Failure		400			{object}	map[string]any	"Unknown relation"
//	@Failure		401			{object}	map[string]any	"Unauthorized"
//	@Failure		404			{object}	map[string]any	"Not found"
//	@Failure		500			{object}	map[string]any	"Internal server error"
//	@ID				listGroupMembers
//	@Router			/v1/groups/{token}/members [get]
func listMembers(svc *groupmgmt.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		recursive := c.Query("recursive") != "false"
		members, err := svc.GetAllMembers(c.Request.Context(), c.Param("token"), c.Query("relation"), recursive)
		if err != nil {
			respondError(c, err)
			return
		}
		c.JSON(http.StatusOK, members)
	}
}

type addMemberRequest struct {
	Member string `json:"member" binding:"required"`
	// Relation the member gets in the group; empty means "member".
	Relation string `json:"relation,omitempty"`
	// ExpiresAt, if set, is when the entry stops counting (RFC 3339, in the future). Adding an entry that exists sets its expiry.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}
