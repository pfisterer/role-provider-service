package webserver

import (
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	syncp "github.com/pfisterer/role-provider-service/internal/sync"
)

// uploadRoute is the one route whose body may be larger than maxJSONBody.
const uploadRoute = "/v1/sync/sources/:id/upload"

// registerSyncRoutes serves the one sync route left for API tokens: a sync server uploading its file with the upload token of its source. Sources are maintained by admins under /v1/manage/sources.
func registerSyncRoutes(rg *gin.RouterGroup, engine *syncp.Engine, upload gin.HandlerFunc) {
	rg.POST("/sync/sources/:id/upload", upload, uploadAndSync(engine))
}

// uploadAndSync godoc
//
//	@Summary		Upload file and sync
//	@Description	Uploads a CSV or LDIF file and immediately runs a sync for the given source. Replaces all tuples owned by this source. Needs the upload token the deployment issues for this source (SOURCE_UPLOAD_TOKENS); no other token may upload.
//	@Tags			sync
//	@Accept			multipart/form-data
//	@Produce		json
//	@Security		Bearer
//	@Param			id		path		string	true	"Source UUID"
//	@Param			file	formData	file	true	"CSV or LDIF file to sync"
//	@Success		200		{object}	map[string]any	"Sync result"
//	@Failure		400		{object}	map[string]any	"Bad request"
//	@Failure		401		{object}	map[string]any	"Unauthorized"
//	@Failure		403		{object}	map[string]any	"Not the upload token of this source"
//	@Failure		422		{object}	map[string]any	"Sync error (parse or apply failure)"
//	@ID				uploadAndSync
//	@Router			/v1/sync/sources/{id}/upload [post]
func uploadAndSync(engine *syncp.Engine) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, err := uuid.Parse(c.Param("id"))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid source id"})
			return
		}
		file, _, err := c.Request.FormFile("file")
		if err != nil {
			if tooLarge(c, err) {
				return
			}
			c.JSON(http.StatusBadRequest, gin.H{"error": "missing 'file' in multipart form"})
			return
		}
		// Read completely below; a failing close of the upload loses nothing.
		defer func() { _ = file.Close() }()

		content, err := io.ReadAll(file)
		if err != nil {
			internalError(c, fmt.Errorf("read uploaded file: %w", err))
			return
		}

		if err := engine.RunSync(c.Request.Context(), id, content); err != nil {
			respondSyncError(c, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "sync completed"})
	}
}

// respondSyncError answers 422 with the message when the source's data was refused, and treats everything else (an unknown source, a database failure) like any other error.
func respondSyncError(c *gin.Context, err error) {
	var importErr *syncp.ImportError
	if errors.As(err, &importErr) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
		return
	}
	respondError(c, err)
}
