package permissions

import (
	"context"
	"sync"
	"time"
)

type RoleRecord struct {
	ID          string
	Slug        string
	IsBuiltin   bool
	SiteScoped  bool
	Permissions []string
}

type RoleStore interface {
	GetOrganizationRole(ctx context.Context, roleID string) (*RoleRecord, error)
}

type cacheEntry struct {
	perms      []Permission
	siteScoped bool
	at         time.Time
}

type Resolver struct {
	store    RoleStore
	cache    sync.Map
	cacheTTL time.Duration
}

func NewResolver(store RoleStore) *Resolver {
	return &Resolver{
		store:    store,
		cacheTTL: 5 * time.Minute,
	}
}

func (r *Resolver) HasPermission(ctx context.Context, roleID string, perm Permission) (bool, error) {
	perms, err := r.getPermissions(ctx, roleID)
	if err != nil {
		return false, err
	}
	for _, p := range perms {
		if p == perm {
			return true, nil
		}
	}
	return false, nil
}

func (r *Resolver) GetPermissions(ctx context.Context, roleID string) ([]Permission, error) {
	return r.getPermissions(ctx, roleID)
}

// IsSiteScoped returns whether the role restricts access to specific sites.
// The result is read from the cache when fresh; otherwise the store is queried
// and the cache is populated as a side-effect.
func (r *Resolver) IsSiteScoped(ctx context.Context, roleID string) (bool, error) {
	if cached, ok := r.cache.Load(roleID); ok {
		entry := cached.(*cacheEntry)
		if time.Since(entry.at) < r.cacheTTL {
			return entry.siteScoped, nil
		}
	}
	// Populate the cache by fetching permissions.
	if _, err := r.getPermissions(ctx, roleID); err != nil {
		return false, err
	}
	if cached, ok := r.cache.Load(roleID); ok {
		return cached.(*cacheEntry).siteScoped, nil
	}
	return false, nil
}

func (r *Resolver) getPermissions(ctx context.Context, roleID string) ([]Permission, error) {
	if cached, ok := r.cache.Load(roleID); ok {
		entry := cached.(*cacheEntry)
		if time.Since(entry.at) < r.cacheTTL {
			return entry.perms, nil
		}
	}

	role, err := r.store.GetOrganizationRole(ctx, roleID)
	if err != nil {
		return nil, err
	}

	if role.Slug == "owner" {
		r.cache.Store(roleID, &cacheEntry{perms: AllPermissions, siteScoped: false, at: time.Now()})
		return AllPermissions, nil
	}

	perms := make([]Permission, len(role.Permissions))
	for i, p := range role.Permissions {
		perms[i] = Permission(p)
	}
	r.cache.Store(roleID, &cacheEntry{perms: perms, siteScoped: role.SiteScoped, at: time.Now()})
	return perms, nil
}
