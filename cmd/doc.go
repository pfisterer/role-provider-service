// Package main is the entry point for role-provider-service.

// @title			role-provider-service API
// @version			1.0
// @description		Zanzibar-style group membership and token resolution service. Every route under /v1 takes a bearer token: an API token (resolve, read or source upload) everywhere except /v1/manage, which takes only the ID token of a person signed in at the self-service UI. Sync sources are defined by the deployment (SYNC_SOURCES); /v1/manage/sources only shows them.

// @securityDefinitions.apikey	Bearer
// @in							header
// @name						Authorization
// @description					Bearer token — value: "Bearer <token>". An API token for every route except /v1/manage, the ID token of a signed-in person for /v1/manage.
package main
