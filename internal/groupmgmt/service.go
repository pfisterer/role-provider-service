package groupmgmt

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pfisterer/role-provider-service/internal/catalog"
	"github.com/pfisterer/role-provider-service/internal/common"
	"github.com/pfisterer/role-provider-service/internal/storage"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// ErrNotFound is returned when a requested resource does not exist.
var ErrNotFound = errors.New("not found")

// ErrAlreadyExists is returned when a resource already exists.
var ErrAlreadyExists = errors.New("already exists")

// ErrOwnedBySource marks a change through the API to a group a sync source
// maintains.
var ErrOwnedBySource = errors.New("owned by a sync source")

// ErrReserved marks a group id a sync source has reserved for itself.
var ErrReserved = errors.New("reserved by a sync source")

// ErrForbidden marks a change the caller may not make: the group is not one they maintain, or the change is for admins.
var ErrForbidden = errors.New("forbidden")

// ErrCycle marks a group that would end up containing itself.
var ErrCycle = errors.New("membership cycle")

// ErrInvalidToken is returned when a token string has an invalid format.
var ErrInvalidToken = fmt.Errorf("invalid token: must start with '%s' or '%s'", common.GroupPrefix, common.UserPrefix)

// ErrInvalidRelation is returned for a relation that is not configured.
var ErrInvalidRelation = errors.New("invalid relation")

// ErrInvalidKind is returned for a group kind that is not configured.
var ErrInvalidKind = errors.New("invalid group kind")

// ErrInvalidExpiry is returned for an expiry that is not in the future.
var ErrInvalidExpiry = errors.New("invalid expiry")

// Caller is who changes a group and with which right. Everything is judged by Tokens, the tokens of the person the request acts as; Actor and OnBehalfOf only go into the history.
type Caller struct {
	// Actor is the person signed in, or "system" for what the service does by itself.
	Actor string
	// OnBehalfOf is the person an admin acts for; empty otherwise.
	OnBehalfOf string
	// Tokens are the tokens of the person the request acts as.
	Tokens []string
	// Admin may maintain every group of the local source, create and delete groups.
	Admin bool
}

// Service handles all group and member management operations.
type Service struct {
	store     storage.Store
	cache     *catalog.GroupCache
	relations common.Relations
	kinds     common.Kinds
	// localID is the local source: every group created here belongs to it, and only its groups can be changed here.
	localID uuid.UUID
	timeout time.Duration
	log     *zap.SugaredLogger
	// userLookup, if set, runs before a user's tokens are resolved.
	userLookup func(ctx context.Context, email string)
	// configured are the sources the deployment defines besides the local one (SYNC_SOURCES, the keycloak source); any other source in the store is shown as not configured.
	configured []uuid.UUID
}

// SetConfiguredSources names the sources the deployment defines besides the local one. Called once at startup, before the service answers requests.
func (s *Service) SetConfiguredSources(ids []uuid.UUID) { s.configured = ids }

func NewService(store storage.Store, cache *catalog.GroupCache, relations common.Relations, kinds common.Kinds, localID uuid.UUID, timeout time.Duration, log *zap.SugaredLogger) *Service {
	return &Service{store: store, cache: cache, relations: relations, kinds: kinds, localID: localID, timeout: timeout, log: log}
}

// Relations lists the relations a group can carry, "member" first.
func (s *Service) Relations() []string { return s.relations.List() }

// Kinds lists the configured group kinds (GROUP_KINDS).
func (s *Service) Kinds() []string { return s.kinds.List() }

// checkKind returns the normalized kind, or ErrInvalidKind naming the allowed ones.
func (s *Service) checkKind(kind string) (string, error) {
	k, err := s.kinds.Check(kind)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidKind, err)
	}
	return k, nil
}

// LocalSourceID is the source the groups maintained here belong to.
func (s *Service) LocalSourceID() uuid.UUID { return s.localID }

func (s *Service) checkRelation(relation string) (string, error) {
	rel, err := s.relations.Check(relation)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidRelation, err)
	}
	return rel, nil
}

func (s *Service) ctx(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, s.timeout)
}

// refreshCache best-effort reloads the group search cache after a catalog change
// (manual group create/update/delete) so edits are searchable immediately,
// without waiting for the background backstop refresh. Non-fatal.
func (s *Service) refreshCache(ctx context.Context) {
	if s.cache == nil {
		return
	}
	if err := s.cache.Refresh(ctx); err != nil {
		s.log.Warnw("group cache refresh failed", zap.Error(err))
	}
}

// record writes one entry of a group's history. The change itself is made by then, so a history that cannot be written is logged rather than turned into an error the caller would read as "nothing happened".
func (s *Service) record(ctx context.Context, caller Caller, c common.Change) {
	c.Actor = caller.Actor
	c.OnBehalfOf = caller.OnBehalfOf
	if err := s.store.AddChange(ctx, &c); err != nil {
		s.log.Errorw("group history not written", "group", c.GroupID, "action", c.Action, "actor", c.Actor, zap.Error(err))
	}
}

// sourceNames maps every source to its name, for the name shown next to a group.
func (s *Service) sourceNames(ctx context.Context) map[uuid.UUID]string {
	names := map[uuid.UUID]string{}
	sources, err := s.store.ListSources(ctx)
	if err != nil {
		s.log.Warnw("source names unavailable", zap.Error(err))
		return names
	}
	for _, src := range sources {
		names[src.ID] = src.Name
	}
	return names
}

// withSourceNames fills SourceName in each group.
func (s *Service) withSourceNames(ctx context.Context, groups []common.Group) []common.Group {
	names := s.sourceNames(ctx)
	for i := range groups {
		if groups[i].SourceID != nil {
			groups[i].SourceName = names[*groups[i].SourceID]
		}
	}
	return groups
}

// ── Groups ────────────────────────────────────────────────────────────────────

// CreateGroup creates a group of the local source, optionally of a kind (GROUP_KINDS). Admins only; managers, if given, may maintain it from then on.
func (s *Service) CreateGroup(ctx context.Context, caller Caller, id, displayName, description, kind string, managers []string) (*common.Group, error) {
	if !caller.Admin {
		return nil, fmt.Errorf("%w: only admins create groups", ErrForbidden)
	}
	kind, err := s.checkKind(kind)
	if err != nil {
		return nil, err
	}
	// Strip prefix if caller accidentally sent "group:foo".
	id = common.NormalizeID(strings.TrimPrefix(strings.TrimSpace(id), common.GroupPrefix))
	if err := common.ValidateGroupID(id); err != nil {
		return nil, err
	}

	ctx, cancel := s.ctx(ctx)
	defer cancel()

	if err := s.checkNotReserved(ctx, id); err != nil {
		return nil, err
	}
	managerTokens := make([]string, 0, len(managers))
	for _, m := range managers {
		token, err := s.checkHolderToken(ctx, m, "manager")
		if err != nil {
			return nil, err
		}
		managerTokens = append(managerTokens, token)
	}

	localID := s.localID
	g := &common.Group{
		ID:          id,
		Token:       common.GroupPrefix + id,
		DisplayName: ifEmpty(displayName, id),
		Description: description,
		Kind:        kind,
		SourceID:    &localID,
	}
	if err := s.store.CreateGroup(ctx, g); err != nil {
		if strings.Contains(err.Error(), "duplicate") || strings.Contains(err.Error(), "unique") || strings.Contains(err.Error(), "already exists") {
			return nil, fmt.Errorf("%w: group '%s'", ErrAlreadyExists, id)
		}
		return nil, err
	}
	s.record(ctx, caller, common.Change{GroupID: id, Action: common.ChangeGroupCreated, Detail: g.DisplayName})
	for _, token := range managerTokens {
		if err := s.store.AddManager(ctx, id, common.Manager{Token: token, CreatedBy: caller.Actor}); err != nil {
			return nil, err
		}
		s.record(ctx, caller, common.Change{GroupID: id, Action: common.ChangeManagerAdded, Member: token})
	}
	s.refreshCache(ctx)
	g.SourceName = s.sourceNames(ctx)[localID]
	return g, nil
}

// checkNotReserved refuses an id another source has reserved, naming the source.
func (s *Service) checkNotReserved(ctx context.Context, id string) error {
	sources, err := s.store.ListSources(ctx)
	if err != nil {
		return err
	}
	for _, src := range sources {
		if src.ID == s.localID {
			continue
		}
		for _, glob := range src.ReservedNames {
			if common.MatchGlob(glob, id) {
				return fmt.Errorf("%w: group id %q is reserved for source %q (%s)", ErrReserved, id, src.Name, glob)
			}
		}
	}
	return nil
}

func (s *Service) getGroup(ctx context.Context, id, token string) (*common.Group, error) {
	g, err := s.store.GetGroup(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: group '%s'", ErrNotFound, token)
		}
		return nil, err
	}
	return g, nil
}

func (s *Service) ListGroups(ctx context.Context, query string, sourceIDStr string, limit int) ([]common.Group, error) {
	// Group search (query, no source filter) is served from the in-memory cache
	// so type-ahead lookups never hit the store. The source-scoped variant keeps
	// the store's tuple-aware semantics ("groups with a tuple from this source").
	if sourceIDStr == "" && s.cache != nil {
		return s.cache.Search(query, limit), nil
	}

	ctx, cancel := s.ctx(ctx)
	defer cancel()

	var sourceID *uuid.UUID
	if sourceIDStr != "" {
		id, err := uuid.Parse(sourceIDStr)
		if err != nil {
			return nil, fmt.Errorf("invalid source_id: %w", err)
		}
		sourceID = &id
	}
	groups, err := s.store.ListGroups(ctx, query, sourceID, limit)
	if err != nil {
		return nil, err
	}
	return s.withSourceNames(ctx, groups), nil
}

// MaxGroupsByID is how many ids one lookup by id may name: far more than the groups a person holds, few enough that the request stays small.
const MaxGroupsByID = 100

// GroupsByID returns the groups with the given ids, sorted by id; ids that do not exist are left out. An id may be a token ("group:x") or carry a relation ("x#dozent"), which stands for the group, so the tokens of a person can be passed as they are. Served from the search cache when there is one.
func (s *Service) GroupsByID(ctx context.Context, raw []string) ([]common.Group, error) {
	var ids []string
	for _, r := range raw {
		id, _ := common.SplitGroupRelation(common.NormalizeID(strings.TrimPrefix(strings.TrimSpace(r), common.GroupPrefix)))
		if id == "" || slices.Contains(ids, id) {
			continue
		}
		if err := common.ValidateGroupID(id); err != nil {
			return nil, err
		}
		if ids = append(ids, id); len(ids) > MaxGroupsByID {
			return nil, fmt.Errorf("%w: at most %d ids per request", common.ErrInvalidID, MaxGroupsByID)
		}
	}
	if s.cache != nil {
		return s.cache.Get(ids), nil
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	out := []common.Group{}
	for _, id := range ids {
		g, err := s.store.GetGroup(ctx, id)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b common.Group) int { return strings.Compare(a.ID, b.ID) })
	return s.withSourceNames(ctx, out), nil
}

// localGroup returns a group of the local source that the caller may maintain: ErrNotFound, ErrOwnedBySource naming the source, or ErrForbidden otherwise.
func (s *Service) localGroup(ctx context.Context, caller Caller, token string) (*common.Group, error) {
	_, id, err := parseGroupToken(token)
	if err != nil {
		return nil, err
	}
	g, err := s.getGroup(ctx, id, token)
	if err != nil {
		return nil, err
	}
	if g.SourceID == nil || *g.SourceID != s.localID {
		name := "another source"
		if g.SourceID != nil {
			if n := s.sourceNames(ctx)[*g.SourceID]; n != "" {
				name = fmt.Sprintf("source %q", n)
			}
		}
		return nil, fmt.Errorf("%w: group '%s' is maintained by %s; change it there", ErrOwnedBySource, token, name)
	}
	ok, err := s.mayManage(ctx, caller, g.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: group '%s' is not one you maintain", ErrForbidden, token)
	}
	return g, nil
}

func (s *Service) isLocal(g *common.Group) bool { return g.SourceID != nil && *g.SourceID == s.localID }

// mayManage reports whether the caller may maintain the group: an admin, or one of the caller's tokens is among its managers.
func (s *Service) mayManage(ctx context.Context, caller Caller, groupID string) (bool, error) {
	if caller.Admin {
		return true, nil
	}
	managers, err := s.store.ListManagers(ctx, groupID)
	if err != nil {
		return false, err
	}
	for _, m := range managers {
		if slices.Contains(caller.Tokens, m.Token) {
			return true, nil
		}
	}
	return false, nil
}

// UpdateGroup changes the display name and description of a group the caller maintains, and its kind when kind is not nil. The kind is for admins only: consumers derive from it what a group is (the course of a person, say), so whoever may set it decides what they read; a manager sending the kind the group already has changes nothing and is not refused.
func (s *Service) UpdateGroup(ctx context.Context, caller Caller, token, displayName, description string, kind *string) (*common.Group, error) {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	g, err := s.localGroup(ctx, caller, token)
	if err != nil {
		return nil, err
	}
	newKind := g.Kind
	if kind != nil {
		if newKind, err = s.checkKind(*kind); err != nil {
			return nil, err
		}
		if newKind != g.Kind && !caller.Admin {
			return nil, fmt.Errorf("%w: only admins set the kind of a group", ErrForbidden)
		}
	}
	displayName = ifEmpty(displayName, g.ID)
	if err := s.store.UpdateGroup(ctx, g.ID, displayName, description, newKind); err != nil {
		return nil, err
	}
	detail := displayName + " · " + description
	if newKind != g.Kind {
		detail += " · kind: " + ifEmpty(newKind, "—")
	}
	s.record(ctx, caller, common.Change{GroupID: g.ID, Action: common.ChangeGroupUpdated, Detail: detail})
	s.refreshCache(ctx)
	updated, err := s.store.GetGroup(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	return &s.withSourceNames(ctx, []common.Group{*updated})[0], nil
}

// DeleteGroup deletes a group of the local source, with its members, its memberships in other groups, its managers and its viewers. Admins only: other groups and every consumer's rules may name it.
func (s *Service) DeleteGroup(ctx context.Context, caller Caller, token string) error {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	// A source's group is exactly its latest data: deleted here, the next run would bring it back. It goes away by leaving the source.
	g, err := s.localGroup(ctx, caller, token)
	if err != nil {
		return err
	}
	if !caller.Admin {
		return fmt.Errorf("%w: only admins delete groups", ErrForbidden)
	}
	if err := s.store.DeleteGroup(ctx, g.ID); err != nil {
		return err
	}
	s.record(ctx, caller, common.Change{GroupID: g.ID, Action: common.ChangeGroupDeleted, Detail: g.DisplayName})
	s.refreshCache(ctx)
	return nil
}

// ManagedGroups lists the local groups the caller may maintain — every one for an admin — optionally narrowed by a search query.
func (s *Service) ManagedGroups(ctx context.Context, caller Caller, query string) ([]common.Group, error) {
	ctx, cancel := s.ctx(ctx)
	defer cancel()

	managed := map[string]bool{}
	if !caller.Admin {
		ids, err := s.store.ManagedGroups(ctx, caller.Tokens)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return []common.Group{}, nil
		}
		for _, id := range ids {
			managed[id] = true
		}
	}

	var candidates []common.Group
	if s.cache != nil {
		candidates = s.cache.Search(query, 0)
	} else {
		var err error
		if candidates, err = s.store.ListGroups(ctx, query, &s.localID, 0); err != nil {
			return nil, err
		}
		candidates = s.withSourceNames(ctx, candidates)
	}
	out := []common.Group{}
	for _, g := range candidates {
		// The search also offers each relation as an entry of its own; maintaining is per group.
		if strings.Contains(g.ID, common.RelationSeparator) || g.SourceID == nil || *g.SourceID != s.localID {
			continue
		}
		if caller.Admin || managed[g.ID] {
			out = append(out, g)
		}
	}
	return out, nil
}

// Adopt hands every group and membership of another source — from nil: those of no source — to the local source, records it in each group's history, and returns the groups moved.
func (s *Service) Adopt(ctx context.Context, caller Caller, from *uuid.UUID, detail string) ([]string, error) {
	ids, err := s.store.MoveToSource(ctx, from, s.localID)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		s.record(ctx, caller, common.Change{GroupID: id, Action: common.ChangeGroupAdopted, Detail: detail})
	}
	if len(ids) > 0 {
		s.refreshCache(ctx)
	}
	return ids, nil
}

// ── Members ───────────────────────────────────────────────────────────────────

// AddMember adds a member (user, group or pattern token) to a group the caller maintains, with the given relation ("" = member). A group token may name a relation, "group:x#studierende": then only the people holding it in x are meant, not everyone in x (see common.MemberGroup). expiresAt, if set, must lie in the future; adding a member that exists sets its expiry.
func (s *Service) AddMember(ctx context.Context, caller Caller, groupToken, relation, memberToken string, expiresAt *time.Time) error {
	relation, err := s.checkRelation(relation)
	if err != nil {
		return err
	}
	memberType, memberID, err := parseMemberToken(memberToken)
	if err != nil {
		return err
	}
	if memberType == "group" {
		if _, memberRel := common.MemberGroup(memberID); memberRel != common.RelationMember {
			if _, err := s.checkRelation(memberRel); err != nil {
				return err
			}
		}
	}
	if expiresAt != nil && !expiresAt.After(time.Now()) {
		return fmt.Errorf("%w: %s is not in the future", ErrInvalidExpiry, expiresAt.Format(time.RFC3339))
	}

	ctx, cancel := s.ctx(ctx)
	defer cancel()
	// The group must exist and belong to the local source: a source's groups
	// are exactly its latest data, and a member added here would either be
	// swept away by its next run or outlive it unnoticed.
	g, err := s.localGroup(ctx, caller, groupToken)
	if err != nil {
		return err
	}
	if memberType == "group" {
		child, _ := common.MemberGroup(memberID)
		if err := s.checkNoCycle(ctx, g.ID, child); err != nil {
			return err
		}
	}
	localID := s.localID
	if err := s.store.AddMember(ctx, g.ID, relation, memberType, memberID, &localID, expiresAt); err != nil {
		return err
	}
	s.record(ctx, caller, common.Change{GroupID: g.ID, Action: common.ChangeMemberAdded, Member: common.BuildToken(memberType, memberID), Relation: relation, ExpiresAt: expiresAt})
	return nil
}

// checkNoCycle refuses a group as member of a group it already contains, directly or further down: the two would then contain each other. Every entry of a group in a group counts, whatever relation it names: the tree the pages show would loop either way.
func (s *Service) checkNoCycle(ctx context.Context, groupID, memberID string) error {
	if groupID == memberID {
		return fmt.Errorf("%w: group '%s' cannot contain itself", ErrCycle, groupID)
	}
	edges, err := s.store.GroupEdges(ctx)
	if err != nil {
		return err
	}
	children := map[string][]string{}
	for _, e := range edges {
		children[e[0]] = append(children[e[0]], e[1])
	}
	seen := map[string]bool{memberID: true}
	queue := []string{memberID}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, c := range children[id] {
			if c == groupID {
				return fmt.Errorf("%w: group '%s' already contains group '%s'", ErrCycle, memberID, groupID)
			}
			if !seen[c] {
				seen[c] = true
				queue = append(queue, c)
			}
		}
	}
	return nil
}

// RemoveMember removes a member's relation ("" = member) from a group the caller maintains.
func (s *Service) RemoveMember(ctx context.Context, caller Caller, groupToken, relation, memberToken string) error {
	relation, err := s.checkRelation(relation)
	if err != nil {
		return err
	}
	memberType, memberID, err := parseMemberToken(memberToken)
	if err != nil {
		return err
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	g, err := s.localGroup(ctx, caller, groupToken)
	if err != nil {
		return err
	}
	if err := s.store.RemoveMember(ctx, g.ID, relation, memberType, memberID); err != nil {
		return err
	}
	s.record(ctx, caller, common.Change{GroupID: g.ID, Action: common.ChangeMemberRemoved, Member: common.BuildToken(memberType, memberID), Relation: relation})
	return nil
}

// ChangeRelation gives an entry of a group the caller maintains another relation, in one step: the person never holds both or neither. Expiry and source stay; if the member holds the new relation already, the two entries become one.
func (s *Service) ChangeRelation(ctx context.Context, caller Caller, groupToken, memberToken, from, to string) error {
	from, err := s.checkRelation(from)
	if err != nil {
		return err
	}
	if to, err = s.checkRelation(to); err != nil {
		return err
	}
	memberType, memberID, err := parseMemberToken(memberToken)
	if err != nil {
		return err
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	g, err := s.localGroup(ctx, caller, groupToken)
	if err != nil {
		return err
	}
	if from == to {
		return nil
	}
	if err := s.store.ChangeRelation(ctx, g.ID, memberType, memberID, from, to); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("%w: %s holds no relation %q in group '%s'", ErrNotFound, memberToken, from, g.ID)
		}
		return err
	}
	s.record(ctx, caller, common.Change{GroupID: g.ID, Action: common.ChangeRelationChanged, Member: common.BuildToken(memberType, memberID), Relation: to, Detail: from})
	return nil
}

// GetAllMembers returns the user+group members holding relation ("" = member,
// i.e. everyone in the group), transitively or direct only.
func (s *Service) GetAllMembers(ctx context.Context, groupToken, relation string, recursive bool) ([]string, error) {
	_, groupID, err := parseGroupToken(groupToken)
	if err != nil {
		return nil, err
	}
	relation, err = s.checkRelation(relation)
	if err != nil {
		return nil, err
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	if recursive {
		return s.store.GetAllMembers(ctx, groupID, relation)
	}
	return s.store.GetDirectMembers(ctx, groupID, relation)
}

// GroupDetail is a group as the people maintaining or viewing it see it.
type GroupDetail struct {
	Group       common.Group        `json:"group"`
	Memberships []common.Membership `json:"memberships"`
	Managers    []common.Manager    `json:"managers"`
	Viewers     []common.Viewer     `json:"viewers"`
	// Editable: a local group the caller maintains; a group of a sync source is shown to admins read-only.
	Editable bool `json:"editable"`
	// ViewOnly: the caller may only look at the group's members — as its viewer, or as manager or viewer of a group it is nested in —, not change it or read its history.
	ViewOnly bool `json:"view_only"`
	// ViewersEditable: the caller may add and remove the group's viewers — its managers for a local group, admins for every group, a sync source's too.
	ViewersEditable bool `json:"viewers_editable"`
	// MayDelete: the caller may delete the group (admins, local groups).
	MayDelete bool `json:"may_delete"`
}

// Detail returns a group with its direct entries, its managers and its viewers: one the caller maintains or may look at (see readableGroup), or for an admin any group, a sync source's read-only.
func (s *Service) Detail(ctx context.Context, caller Caller, groupToken string) (*GroupDetail, error) {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	g, maintains, err := s.readableGroup(ctx, caller, groupToken)
	if err != nil {
		return nil, err
	}
	memberships, err := s.store.ListMemberships(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	managers, err := s.store.ListManagers(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	viewers, err := s.store.ListViewers(ctx, g.ID)
	if err != nil {
		return nil, err
	}
	// Empty lists, not null: the UI reads their length, and a group nobody maintains (every group of a sync source) answered "managers": null and crashed its detail page.
	if memberships == nil {
		memberships = []common.Membership{}
	}
	if managers == nil {
		managers = []common.Manager{}
	}
	if viewers == nil {
		viewers = []common.Viewer{}
	}
	return &GroupDetail{
		Group:       s.withSourceNames(ctx, []common.Group{*g})[0],
		Memberships: memberships,
		Managers:    managers,
		Viewers:     viewers,
		Editable:    maintains && s.isLocal(g),
		ViewOnly:    !maintains,
		// For a non-admin, maintaining implies a local group; an admin sets viewers on every group.
		ViewersEditable: maintains,
		MayDelete:       caller.Admin && s.isLocal(g),
	}, nil
}

// EffectiveMembers returns everyone a group counts in the end (one the caller may look at, see Detail), sub-groups resolved and expired entries left out. Pattern rules are not people and not listed.
func (s *Service) EffectiveMembers(ctx context.Context, caller Caller, groupToken string) ([]string, error) {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	g, _, err := s.readableGroup(ctx, caller, groupToken)
	if err != nil {
		return nil, err
	}
	members, err := s.store.GetAllMembers(ctx, g.ID, "")
	if err != nil {
		return nil, err
	}
	users := []string{}
	for _, m := range members {
		if strings.HasPrefix(m, common.UserPrefix) {
			users = append(users, m)
		}
	}
	return users, nil
}

// History returns the most recent changes of a group the caller maintains, or for an admin of any group. A viewer may look at the members as they are, not at who changed what.
func (s *Service) History(ctx context.Context, caller Caller, groupToken string, limit int) ([]common.Change, error) {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	g, maintains, err := s.readableGroup(ctx, caller, groupToken)
	if err != nil {
		return nil, err
	}
	if !maintains {
		return nil, fmt.Errorf("%w: the history of group '%s' is for the people who maintain it", ErrForbidden, g.ID)
	}
	return s.store.ListChanges(ctx, g.ID, limit)
}

// ── Managers ──────────────────────────────────────────────────────────────────

// checkHolderToken normalizes the token of a manager or viewer ("what", for the error) and checks it names a person or an existing group, optionally with a configured relation.
func (s *Service) checkHolderToken(ctx context.Context, token, what string) (string, error) {
	typ, id, err := parseMemberToken(token)
	if err != nil {
		return "", err
	}
	switch typ {
	case "user":
		return common.BuildToken(typ, id), nil
	case "group":
		group, relation := common.SplitGroupRelation(id)
		if err := common.ValidateGroupID(group); err != nil {
			return "", err
		}
		if relation, err = s.checkRelation(relation); err != nil {
			return "", err
		}
		if _, err := s.getGroup(ctx, group, common.GroupPrefix+group); err != nil {
			return "", err
		}
		return common.GroupToken(group, relation), nil
	default:
		return "", fmt.Errorf("%w: a %s is a person (user:<email>) or a group (group:<id>, group:<id>#<relation>)", common.ErrInvalidID, what)
	}
}

// AddManager lets another person or group maintain a group the caller maintains.
func (s *Service) AddManager(ctx context.Context, caller Caller, groupToken, managerToken string) error {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	g, err := s.localGroup(ctx, caller, groupToken)
	if err != nil {
		return err
	}
	token, err := s.checkHolderToken(ctx, managerToken, "manager")
	if err != nil {
		return err
	}
	if err := s.store.AddManager(ctx, g.ID, common.Manager{Token: token, CreatedBy: caller.Actor}); err != nil {
		return err
	}
	s.record(ctx, caller, common.Change{GroupID: g.ID, Action: common.ChangeManagerAdded, Member: token})
	return nil
}

// RemoveManager takes the right to maintain a group away from a token. Removing the caller's own last way in is allowed; an admin can always give it back.
func (s *Service) RemoveManager(ctx context.Context, caller Caller, groupToken, managerToken string) error {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	g, err := s.localGroup(ctx, caller, groupToken)
	if err != nil {
		return err
	}
	token := normalizeHolderToken(managerToken)
	if err := s.store.RemoveManager(ctx, g.ID, token); err != nil {
		return err
	}
	s.record(ctx, caller, common.Change{GroupID: g.ID, Action: common.ChangeManagerRemoved, Member: token})
	return nil
}

// normalizeHolderToken is a manager or viewer token as stored, for removing it: no check, an entry stored before a rule changed must stay removable.
func normalizeHolderToken(raw string) string {
	token := strings.TrimSpace(raw)
	if t, id := common.ParseToken(token); t != "" {
		token = common.BuildToken(t, common.NormalizeID(id))
	}
	return token
}

// ── Viewers ───────────────────────────────────────────────────────────────────

// viewersGroup returns a group whose viewers the caller may change: a local group they maintain (see localGroup), or for an admin any group, a sync source's too. A sync never writes viewers, so they can be set on its groups — on a course group a sync brings, say — without the next run sweeping them away; those groups have no managers, so only admins set them there.
func (s *Service) viewersGroup(ctx context.Context, caller Caller, token string) (*common.Group, error) {
	_, id, err := parseGroupToken(token)
	if err != nil {
		return nil, err
	}
	g, err := s.getGroup(ctx, id, token)
	if err != nil {
		return nil, err
	}
	if s.isLocal(g) {
		return s.localGroup(ctx, caller, token)
	}
	if !caller.Admin {
		return nil, fmt.Errorf("%w: only admins set the viewers of group '%s', which a sync source maintains", ErrForbidden, token)
	}
	return g, nil
}

// AddViewer lets a person or group look at the members of a group, and at those of every group nested in it: a local group the caller maintains — who may change the managers may change the viewers —, or for an admin any group.
func (s *Service) AddViewer(ctx context.Context, caller Caller, groupToken, viewerToken string) error {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	g, err := s.viewersGroup(ctx, caller, groupToken)
	if err != nil {
		return err
	}
	token, err := s.checkHolderToken(ctx, viewerToken, "viewer")
	if err != nil {
		return err
	}
	if err := s.store.AddViewer(ctx, g.ID, common.Viewer{Token: token, CreatedBy: caller.Actor}); err != nil {
		return err
	}
	s.record(ctx, caller, common.Change{GroupID: g.ID, Action: common.ChangeViewerAdded, Member: token})
	return nil
}

// RemoveViewer takes the right to look at a group's members away from a token (who may do so: see AddViewer).
func (s *Service) RemoveViewer(ctx context.Context, caller Caller, groupToken, viewerToken string) error {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	g, err := s.viewersGroup(ctx, caller, groupToken)
	if err != nil {
		return err
	}
	token := normalizeHolderToken(viewerToken)
	if err := s.store.RemoveViewer(ctx, g.ID, token); err != nil {
		return err
	}
	s.record(ctx, caller, common.Change{GroupID: g.ID, Action: common.ChangeViewerRemoved, Member: token})
	return nil
}

// ── Search ────────────────────────────────────────────────────────────────────

// Principals is what a member or manager field may be filled with.
type Principals struct {
	Groups []common.Group `json:"groups"`
	Users  []string       `json:"users"`
}

// MinPrincipalQuery and MaxPrincipalResults bound the people-facing search (SearchPrincipals, /v1/manage/principals): a query shorter than MinPrincipalQuery characters finds nothing and does not reach the directory, and no kind returns more than MaxPrincipalResults entries, whatever limit the caller asks for. Together they keep the directory from being read out piece by piece through the search box. The service routes (/v1/users, /v1/groups) are for API tokens only and keep their own limits.
const (
	MinPrincipalQuery   = 3
	MaxPrincipalResults = 10
)

// SearchPrincipals searches groups of every source (each relation as an entry of its own) and addresses, both only for a query of at least MinPrincipalQuery characters and at most MaxPrincipalResults per kind — the directory is not browsable. For people who maintain at least one group, or admins; the permission is checked before the query, so a short query from someone without it is still refused.
func (s *Service) SearchPrincipals(ctx context.Context, caller Caller, query string, limit int) (*Principals, error) {
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	if !caller.Admin {
		ids, err := s.store.ManagedGroups(ctx, caller.Tokens)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return nil, fmt.Errorf("%w: searching is for people who maintain a group", ErrForbidden)
		}
	}
	query = strings.TrimSpace(query)
	if len([]rune(query)) < MinPrincipalQuery {
		return &Principals{Groups: []common.Group{}, Users: []string{}}, nil
	}
	if limit <= 0 || limit > MaxPrincipalResults {
		limit = MaxPrincipalResults
	}
	var groups []common.Group
	if s.cache != nil {
		groups = s.cache.Search(query, limit)
	} else {
		var err error
		if groups, err = s.store.ListGroups(ctx, query, nil, limit); err != nil {
			return nil, err
		}
		groups = s.withSourceNames(ctx, groups)
	}
	users, err := s.store.SearchUsers(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	if users == nil {
		users = []string{}
	}
	if groups == nil {
		groups = []common.Group{}
	}
	return &Principals{Groups: groups, Users: users}, nil
}

// ── User token resolution (RoleProvider) ─────────────────────────────────────

// SetUserLookup registers a function run before a user's tokens are resolved,
// which may add memberships for someone no source knew yet (the Keycloak
// source, at a person's first sign-in).
func (s *Service) SetUserLookup(fn func(ctx context.Context, email string)) {
	s.userLookup = fn
}

// GetUserTokens returns all tokens (user: + group:) for a given email.
func (s *Service) GetUserTokens(ctx context.Context, email string) ([]string, error) {
	email = common.NormalizeID(email)
	if email == "" {
		return nil, fmt.Errorf("email must not be empty")
	}
	if s.userLookup != nil {
		s.userLookup(ctx, email)
	}
	ctx, cancel := s.ctx(ctx)
	defer cancel()
	return s.store.GetUserTokens(ctx, email)
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func parseGroupToken(token string) (prefix, id string, err error) {
	token = strings.TrimSpace(token)
	if strings.HasPrefix(token, common.GroupPrefix) {
		return common.GroupPrefix, common.NormalizeID(strings.TrimPrefix(token, common.GroupPrefix)), nil
	}
	// Accept bare ID without prefix for URL path params.
	if token != "" && !strings.Contains(token, ":") {
		return common.GroupPrefix, common.NormalizeID(token), nil
	}
	return "", "", fmt.Errorf("%w: got '%s'", ErrInvalidToken, token)
}

// parseMemberToken splits a member token into type and id, normalized and checked. A group may carry a relation, "group:x#studierende"; "group:x#member" is the plain "x".
func parseMemberToken(token string) (typ, id string, err error) {
	token = strings.TrimSpace(token)
	t, i := common.ParseToken(token)
	if t == "" {
		return "", "", fmt.Errorf("%w: got '%s'", ErrInvalidToken, token)
	}
	i = common.NormalizeID(i)
	if err := common.ValidateMember(t, i); err != nil {
		return "", "", err
	}
	if t == "group" {
		i = common.JoinGroupRelation(common.MemberGroup(i))
	}
	return t, i, nil
}

func ifEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}
