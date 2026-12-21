package cloudflare

import "context"

type fakePendingScope struct {
	kind string
	uid  string
}

func (f *FakeClient) rememberCreatedResourceLocked(ctx context.Context, kind, id string) {
	scope := scopeFromContext(ctx)
	if scope.Kind == kind && scope.UID != "" {
		key := fakePendingScope{kind: scope.Kind, uid: scope.UID}
		f.pendingResources[key] = append(f.pendingResources[key], id)
	}
}

func (f *FakeClient) cleanupPending(ctx context.Context, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	scope := scopeFromContext(ctx)
	key := fakePendingScope{kind: scope.Kind, uid: scope.UID}
	for _, id := range f.pendingResources[key] {
		switch scope.Kind {
		case scopeKindTunnel:
			if f.tunnelHasFailoverOwnerLocked(id) {
				return ErrConflict
			}
			for _, route := range f.tunnelRoutes {
				if route.TunnelID == id {
					return ErrConflict
				}
			}
			delete(f.tunnels, id)
			delete(f.failoverTunnelSites, id)
		case scopeKindTunnelRoute:
			delete(f.tunnelRoutes, id)
		case scopeKindAccessPolicy:
			delete(f.accessPolicies, id)
		}
	}
	delete(f.pendingResources, key)
	return nil
}
