package cloudflare

import (
	"context"
	"regexp"
	"strings"
	"unicode"

	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	FailoverAcquire                = "Acquire"
	FailoverRenew                  = "Renew"
	FailoverHold                   = "Hold"
	FailoverDrain                  = "Drain"
	FailoverWait                   = "Wait"
	FailoverAwaitingPromotion      = "AwaitingPromotion"
	FailoverBlocked                = "Blocked"
	FailoverReleased               = "Released"
	ConfigurationMatch             = "Match"
	ConfigurationMismatch          = "Mismatch"
	ConfigurationUnknown           = "Unknown"
	ConfigurationPending           = "Pending"
	ConfigurationBootstrapRequired = "BootstrapRequired"
	failoverPolicyAutomatic        = "Automatic"
	failoverPolicyManual           = "Manual"
	failoverPolicyHealthAware      = "HealthAware"
)

const (
	FailoverHealthHealthy              = "Healthy"
	FailoverHealthUnhealthy            = "Unhealthy"
	FailoverHealthUnknown              = "Unknown"
	HealthDecisionServing              = "Serving"
	HealthDecisionDraining             = "Draining"
	HealthDecisionUnknown              = "HealthUnknown"
	HealthDecisionIneligible           = "Ineligible"
	HealthDecisionWaiting              = "Waiting"
	HealthDecisionCooldown             = "Cooldown"
	HealthDecisionElecting             = "Electing"
	HealthDecisionConfigurationBlocked = "ConfigurationBlocked"
)

// FailoverInput configures a decision, confirmation, or cleanup. Evidence
// selects the V2 decision protocol. HealthAware requires Evidence and
// RequireMatch and selects V3. BlockAcquisition still allows a live incumbent
// to renew. EvidenceExpiresAtMillis and HealthExpiresAtMillis use Unix
// milliseconds. CheckDNS and CheckAccess request additional Release checks.
// SiteID identifies callers in the fake. The coordinator uses the authenticated
// site identity.
type FailoverInput struct {
	Policy                   string
	LeaseSeconds             int32
	ForceToken               string
	CheckDNS                 bool   `json:",omitempty"`
	CheckAccess              bool   `json:",omitempty"`
	SiteID                   string `json:"-"`
	Evidence                 bool   `json:"-"`
	ConfigurationFingerprint string
	RequireMatch             bool
	BlockAcquisition         bool
	EvidenceExpiresAtMillis  int64  `json:",omitempty"`
	HealthState              string `json:",omitempty"`
	HealthExpiresAtMillis    int64  `json:",omitempty"`
	Priority                 int32
	CooldownSeconds          int64
	Maintenance              bool
}

// FailoverRenewalInput revalidates a confirmed incumbent without offering new
// configuration or election evidence.
type FailoverRenewalInput struct {
	LeaseSeconds             int32
	ConfigurationFingerprint string
	SiteID                   string `json:"-"`
}

func (in FailoverRenewalInput) valid(scope Scope) bool {
	return scope.Kind == scopeKindExposure && scope.Group != "" && scope.UID != "" && scope.Hostname != "" &&
		scope.TunnelID != "" && !scope.Cleanup && scope.ConfigurationFingerprint == "" && scope.Generation > 0 &&
		scope.Generation <= maxWireInteger && in.LeaseSeconds >= 30 && in.LeaseSeconds <= 600 &&
		in.ConfigurationFingerprint != "" && validConfigurationFingerprint(in.ConfigurationFingerprint)
}

// FailoverState reports the coordinator's decision and ownership. RenewedAt,
// ExpiresAt, and CooldownUntil use Unix seconds. ConfigurationResult and
// MatchRequired are reported by V2 and V3. V3 also reports HealthDecision and
// the caller's cooldown deadline, if any. CutoverPending means the acquiring
// site still needs to confirm publication while its acquisition gates pass.
// AcquisitionGeneration identifies the owner acquisition across publication
// fences. Generation authorizes writes. Inspect sets PublicationAllowed for a
// matching live owner when the publication gates currently pass.
type FailoverState struct {
	Owner                 string
	TunnelID              string
	Generation            int64
	AcquisitionGeneration int64 `json:",omitempty"`
	PublicationAllowed    bool  `json:",omitempty"`
	RenewedAt             int64
	ExpiresAt             int64
	Action                string
	RetryAfterSeconds     int64
	DNSClaimed            bool
	AccessClaimed         bool
	ConfigurationResult   string
	MatchRequired         bool
	HealthDecision        string `json:",omitempty"`
	CooldownUntil         int64  `json:",omitempty"`
	CutoverPending        bool   `json:",omitempty"`
}

const (
	SwitchoverStart          = "Start"
	SwitchoverPoll           = "Poll"
	SwitchoverCancel         = "Cancel"
	SwitchoverAwaitingTarget = "AwaitingTarget"
	SwitchoverVerifying      = "Verifying"
	SwitchoverSucceeded      = "Succeeded"
	SwitchoverFailed         = "Failed"
	SwitchoverTimedOut       = "TimedOut"
	SwitchoverUncertain      = "Uncertain"
	SwitchoverCancelled      = "Cancelled"
)

// SwitchoverInput controls a planned handoff. Retries use the same request ID,
// deadline (Unix milliseconds), target, and source Scope. SiteID identifies the
// caller in the fake. The coordinator uses the authenticated site identity.
type SwitchoverInput struct {
	Action         string
	RequestID      string
	TargetSite     string
	DeadlineMillis int64
	SiteID         string `json:"-"`
}

// SwitchoverState reports the durable result of a planned handoff.
type SwitchoverState struct {
	Phase            string
	Reason           string
	TargetTunnelID   string
	TargetGeneration int64
}

func (in SwitchoverInput) valid(scope Scope, site string) bool {
	switch in.Action {
	case SwitchoverStart, SwitchoverPoll, SwitchoverCancel:
	default:
		return false
	}
	return coordinatorIdentifier.MatchString(in.RequestID) && coordinatorIdentifier.MatchString(in.TargetSite) &&
		in.TargetSite != site && in.DeadlineMillis > 0 && in.DeadlineMillis <= maxWireInteger &&
		scope.Kind == scopeKindExposure && !scope.Cleanup && coordinatorIdentifier.MatchString(scope.UID) &&
		coordinatorIdentifier.MatchString(scope.TunnelID) && scope.Generation > 0 && scope.Generation <= maxWireInteger &&
		len(scope.Group) >= 3 && len(validation.IsDNS1123Label(scope.Group)) == 0 && validSwitchoverHostname(scope.Hostname) &&
		scope.ConfigurationFingerprint != "" &&
		validConfigurationFingerprint(scope.ConfigurationFingerprint)
}

func validSwitchoverHostname(hostname string) bool {
	if strings.IndexFunc(hostname, func(r rune) bool { return r > unicode.MaxASCII }) >= 0 {
		return false
	}
	hostname = strings.ToLower(strings.TrimSuffix(hostname, "."))
	labels := strings.Split(hostname, ".")
	if len(hostname) > 253 || len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if len(validation.IsDNS1123Label(label)) != 0 {
			return false
		}
	}
	return true
}

var switchoverReasonPattern = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{0,63}$`)

func (s SwitchoverState) valid(source Scope) bool {
	if !switchoverReasonPattern.MatchString(s.Reason) {
		return false
	}
	switch s.Phase {
	case SwitchoverVerifying, SwitchoverSucceeded, SwitchoverUncertain:
		return coordinatorIdentifier.MatchString(s.TargetTunnelID) && s.TargetTunnelID != source.TunnelID &&
			s.TargetGeneration > source.Generation && s.TargetGeneration <= maxWireInteger
	case SwitchoverAwaitingTarget, SwitchoverFailed, SwitchoverTimedOut, SwitchoverCancelled:
		return s.TargetTunnelID == "" && s.TargetGeneration == 0
	default:
		return false
	}
}

type Failover interface {
	Decide(ctx context.Context, in FailoverInput) (*FailoverState, error)
	Renew(ctx context.Context, in FailoverRenewalInput) (*FailoverState, error)
	Confirm(ctx context.Context, in FailoverInput) (*FailoverState, error)
	Inspect(ctx context.Context, in FailoverInput) (*FailoverState, error)
	Release(ctx context.Context, in FailoverInput) (*FailoverState, error)
	Switchover(ctx context.Context, in SwitchoverInput) (*SwitchoverState, error)
}

func (in FailoverInput) validHealthAwareInput() bool {
	if !in.Evidence || !in.RequireMatch || in.Priority < 0 || in.Priority > 1000 ||
		in.CooldownSeconds < 1 || in.CooldownSeconds > 86400 ||
		in.HealthExpiresAtMillis < 0 || in.HealthExpiresAtMillis > maxWireInteger {
		return false
	}
	switch in.HealthState {
	case "", FailoverHealthHealthy, FailoverHealthUnhealthy, FailoverHealthUnknown:
		return true
	default:
		return false
	}
}

// Coordinator integers must be representable exactly in JavaScript.
const maxWireInteger = 1<<53 - 1
