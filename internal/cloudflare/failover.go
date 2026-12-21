package cloudflare

import "context"

const (
	FailoverAcquire           = "Acquire"
	FailoverRenew             = "Renew"
	FailoverHold              = "Hold"
	FailoverWait              = "Wait"
	FailoverAwaitingPromotion = "AwaitingPromotion"
	FailoverReleased          = "Released"
	failoverPolicyAutomatic   = "Automatic"
	failoverPolicyManual      = "Manual"
)

// FailoverInput configures a decision or cleanup. CheckDNS and CheckAccess
// request additional cleanup checks during Release. SiteID identifies the
// caller in the fake. The coordinator uses the authenticated site identity.
type FailoverInput struct {
	Policy       string
	LeaseSeconds int32
	ForceToken   string
	CheckDNS     bool   `json:",omitempty"`
	CheckAccess  bool   `json:",omitempty"`
	SiteID       string `json:"-"`
}

// FailoverState reports the coordinator's decision and ownership. RenewedAt
// and ExpiresAt use Unix seconds.
type FailoverState struct {
	Owner             string
	TunnelID          string
	Generation        int64
	RenewedAt         int64
	ExpiresAt         int64
	Action            string
	RetryAfterSeconds int64
	DNSClaimed        bool
	AccessClaimed     bool
}

type Failover interface {
	Decide(ctx context.Context, in FailoverInput) (*FailoverState, error)
	Inspect(ctx context.Context, in FailoverInput) (*FailoverState, error)
	Release(ctx context.Context, in FailoverInput) (*FailoverState, error)
}
