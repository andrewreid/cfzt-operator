package cloudflare

import "context"

// Tunnel is the coordinator's view of a Cloudflare Tunnel.
type Tunnel struct {
	ID   string
	Name string
}

type CreateTunnelInput struct {
	Name      string
	ConfigSrc string // "cloudflare" for remotely-managed tunnels (D1)
}

type RenameTunnelInput struct {
	Name string
}

// Tunnels is the sub-interface for tunnel lifecycle operations.
type Tunnels interface {
	Create(ctx context.Context, in CreateTunnelInput) (*Tunnel, error)
	Rename(ctx context.Context, id string, in RenameTunnelInput) (*Tunnel, error)
	List(ctx context.Context, name string) ([]Tunnel, error)
	Get(ctx context.Context, id string) (*Tunnel, error)
	Delete(ctx context.Context, id string) error
	Token(ctx context.Context, id string) (string, error)
}
