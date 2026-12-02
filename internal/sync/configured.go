package sync

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/pfisterer/role-provider-service/internal/common"
	"github.com/pfisterer/role-provider-service/internal/storage"
	"go.uber.org/zap"
)

// SourceConfig is a CSV or LDIF source as the deployment defines it (SYNC_SOURCES). The deployment is the only place such a source is created or changed: the service creates it at startup if it is missing and brings an existing one to the configured settings.
type SourceConfig struct {
	// ID, if set, pins the source's identity: the upload path /v1/sync/sources/{id}/upload of its sync server names it, and every group and membership of the source points at it. Without an ID the source is found by name, and a new one gets a random ID.
	ID uuid.UUID `json:"id"`
	// Name is shown next to the source's groups and is the key of its upload token in SOURCE_UPLOAD_TOKENS.
	Name string `json:"name"`
	// Type is "csv" or "ldif".
	Type string `json:"type"`
	// DNEmailRegexp (LDIF only, required there) extracts the address from a member DN; its first capture group is the address.
	DNEmailRegexp string `json:"dn_email_regexp,omitempty"`
	// GroupRelationRegexp (LDIF only, optional) maps a group CN onto a relation of another group via the named captures "group" and "relation".
	GroupRelationRegexp string `json:"group_relation_regexp,omitempty"`
	// ReservedNames are globs of the group ids only this source may create ("*" for any run of characters).
	ReservedNames []string `json:"reserved_names,omitempty"`
}

// sourceNamePattern keeps a source name usable as the key of its upload token in SOURCE_UPLOAD_TOKENS ("<source>=<token>,…") and readable next to its groups.
var sourceNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidateSourceConfigs checks the configured sources on their own, before anything touches the store: names, types, regexps and reserved names well-formed, no name and no ID twice. Returns them normalized (type lowercase, reserved names as the store keeps them).
func ValidateSourceConfigs(cfgs []SourceConfig) ([]SourceConfig, error) {
	out := make([]SourceConfig, 0, len(cfgs))
	names := map[string]bool{}
	ids := map[uuid.UUID]bool{}
	for i, c := range cfgs {
		c.Name = strings.TrimSpace(c.Name)
		c.Type = strings.ToLower(strings.TrimSpace(c.Type))
		if !sourceNamePattern.MatchString(c.Name) {
			return nil, fmt.Errorf("source %d: name %q must be 1 to 64 letters, digits, '.', '_' or '-', starting with a letter or digit", i+1, c.Name)
		}
		if c.Type != common.SourceTypeCSV && c.Type != common.SourceTypeLDIF {
			return nil, fmt.Errorf("source %q: type must be %q or %q, got %q (the keycloak and the local source have settings of their own)", c.Name, common.SourceTypeCSV, common.SourceTypeLDIF, c.Type)
		}
		// Upload tokens and the group pages name a source by its name, so two sources of one name would share a token and a tree.
		if names[strings.ToLower(c.Name)] {
			return nil, fmt.Errorf("source %q is configured twice", c.Name)
		}
		names[strings.ToLower(c.Name)] = true
		if c.ID != uuid.Nil {
			if ids[c.ID] {
				return nil, fmt.Errorf("source %q: id %s is configured for another source too", c.Name, c.ID)
			}
			ids[c.ID] = true
		}
		if err := CheckRegexps(c.Type, c.DNEmailRegexp, c.GroupRelationRegexp); err != nil {
			return nil, fmt.Errorf("source %q: %w", c.Name, err)
		}
		globs, err := NormalizeReservedNames(c.ReservedNames)
		if err != nil {
			return nil, fmt.Errorf("source %q: %w", c.Name, err)
		}
		c.ReservedNames = globs
		out = append(out, c)
	}
	return out, nil
}

// ApplySourceConfigs makes the store hold the configured CSV and LDIF sources (validated by ValidateSourceConfigs) and returns their IDs. A source is found by its ID if one is configured, else by name (regardless of case); found, it keeps its ID, groups, memberships and sync status, and only what differs from the configuration is written; not found, it is created. Anything that would change a source's identity behind the deployment's back is an error: a configured ID whose name belongs to another source, a type that differs, reserved names that match another source's groups.
//
// A CSV or LDIF source in the store that the configuration does not name is left as it is, with a warning: deleting it would take every membership it brought and with it whatever those memberships authorize, and a source that drops out of the configuration by mistake must not cost that. Removing a source on purpose goes through ADOPT_SOURCES, which hands its groups to the local source first.
func ApplySourceConfigs(ctx context.Context, store storage.Store, cfgs []SourceConfig, log *zap.SugaredLogger) ([]uuid.UUID, error) {
	sources, err := store.ListSources(ctx)
	if err != nil {
		return nil, fmt.Errorf("list sources: %w", err)
	}
	find := func(match func(common.Source) bool) *common.Source {
		if i := slices.IndexFunc(sources, match); i >= 0 {
			src := sources[i]
			return &src
		}
		return nil
	}
	var ids []uuid.UUID
	for _, c := range cfgs {
		byName := find(func(s common.Source) bool { return strings.EqualFold(s.Name, c.Name) })
		src := byName
		if c.ID != uuid.Nil {
			src = find(func(s common.Source) bool { return s.ID == c.ID })
			if byName != nil && (src == nil || byName.ID != src.ID) {
				return nil, fmt.Errorf("source %q: the configuration gives it id %s, but a source of that name exists with id %s; give the existing id, or another name", c.Name, c.ID, byName.ID)
			}
		}
		if src == nil {
			id := c.ID
			if id == uuid.Nil {
				id = uuid.New()
			}
			if err := CheckReservation(ctx, store, id, c.ReservedNames); err != nil {
				return nil, fmt.Errorf("source %q: %w", c.Name, err)
			}
			src = &common.Source{ID: id, Name: c.Name, Type: c.Type, DNEmailRegexp: c.DNEmailRegexp, GroupRelationRegexp: c.GroupRelationRegexp, ReservedNames: c.ReservedNames}
			if err := store.CreateSource(ctx, src); err != nil {
				return nil, fmt.Errorf("create source %q: %w", c.Name, err)
			}
			log.Infow("created configured source", "source", c.Name, "source_id", id, "type", c.Type, "reserved_names", c.ReservedNames)
			ids = append(ids, id)
			continue
		}
		if src.Type != c.Type {
			return nil, fmt.Errorf("source %q (id %s) is of type %s, the configuration says %s; a source cannot change its type", src.Name, src.ID, src.Type, c.Type)
		}
		if err := CheckReservation(ctx, store, src.ID, c.ReservedNames); err != nil {
			return nil, fmt.Errorf("source %q: %w", c.Name, err)
		}
		reserved := src.ReservedNames
		if reserved == nil {
			reserved = []string{}
		}
		// A schedule stored by an older version is cleared: such a source syncs by upload only, and a scheduled run would have no content.
		if src.Name != c.Name || src.DNEmailRegexp != c.DNEmailRegexp || src.GroupRelationRegexp != c.GroupRelationRegexp || !slices.Equal(reserved, c.ReservedNames) || src.Schedule != "" {
			log.Infow("updating configured source", "source_id", src.ID,
				"name", []string{src.Name, c.Name}, "reserved_names", []any{src.ReservedNames, c.ReservedNames},
				"dn_email_regexp", []string{src.DNEmailRegexp, c.DNEmailRegexp}, "group_relation_regexp", []string{src.GroupRelationRegexp, c.GroupRelationRegexp},
				"schedule_cleared", src.Schedule != "")
			src.Name, src.DNEmailRegexp, src.GroupRelationRegexp, src.ReservedNames, src.Schedule = c.Name, c.DNEmailRegexp, c.GroupRelationRegexp, c.ReservedNames, ""
			if err := store.UpdateSource(ctx, src); err != nil {
				return nil, fmt.Errorf("update source %q: %w", c.Name, err)
			}
		}
		ids = append(ids, src.ID)
	}
	for _, s := range sources {
		if (s.Type == common.SourceTypeCSV || s.Type == common.SourceTypeLDIF) && !slices.Contains(ids, s.ID) {
			log.Warnw("source is not in the configuration (SYNC_SOURCES): it stays with its groups and memberships, and its upload still works; add it to the configuration, or remove it on purpose with ADOPT_SOURCES, which hands its groups to the local source", "source", s.Name, "source_id", s.ID, "type", s.Type)
		}
	}
	return ids, nil
}
