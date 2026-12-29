package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	coordinatorPath             = "/v1/execute"
	maxCoordinatorResponseBytes = 16 << 20
)

var coordinatorHTTPClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

var (
	coordinatorIdentifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	coordinatorCredential = regexp.MustCompile(`^[a-zA-Z0-9_-]{43,128}$`)
)

type coordinatorClient struct {
	endpoint   string
	accountID  string
	siteID     string
	token      string
	httpClient *http.Client
}

var _ Client = (*coordinatorClient)(nil)

// NewCoordinator constructs the production Cloudflare client for one site and account.
func NewCoordinator(endpoint, accountID, siteID, token string) (Client, error) {
	executeURL, err := coordinatorURL(endpoint)
	if err != nil {
		return nil, err
	}
	if !coordinatorIdentifier.MatchString(accountID) {
		return nil, errors.New("cloudflare: valid coordinator account ID required")
	}
	if err := ValidateSiteID(siteID); err != nil {
		return nil, err
	}
	if !coordinatorCredential.MatchString(token) {
		return nil, errors.New("cloudflare: coordinator token must contain 43 to 128 base64url characters")
	}
	return &coordinatorClient{
		endpoint:   executeURL,
		accountID:  accountID,
		siteID:     siteID,
		token:      token,
		httpClient: coordinatorHTTPClient,
	}, nil
}

// ValidateCoordinatorURL checks the configured HTTPS coordinator endpoint.
func ValidateCoordinatorURL(endpoint string) error {
	_, err := coordinatorURL(endpoint)
	return err
}

// ValidateSiteID checks the configured site identifier against the coordinator format.
func ValidateSiteID(siteID string) error {
	if !coordinatorIdentifier.MatchString(siteID) {
		return errors.New("cloudflare: site ID must be 1 to 128 characters with alphanumeric first character and letters, digits, dots, hyphens or underscores thereafter")
	}
	return nil
}

func coordinatorURL(endpoint string) (string, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != httpsScheme || parsed.Hostname() == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.ForceQuery || strings.Contains(endpoint, "#") {
		return "", errors.New("cloudflare: coordinator URL must be an HTTPS origin or an HTTPS /v1/execute endpoint")
	}
	switch parsed.EscapedPath() {
	case "", "/", coordinatorPath:
		parsed.Path = coordinatorPath
		return parsed.String(), nil
	default:
		return "", errors.New("cloudflare: coordinator URL path must be /v1/execute")
	}
}

type coordinatorRequest struct {
	AccountID string
	SiteID    string
	Op        string
	Scope     Scope
	ID        string `json:",omitempty"`
	Input     any    `json:",omitempty"`
	Name      string `json:",omitempty"`
	ZoneID    string `json:",omitempty"`
	Type      string `json:",omitempty"`
	Hostname  string `json:",omitempty"`
}

func (c *coordinatorClient) execute(ctx context.Context, req coordinatorRequest, dest any) (requestErr error) {
	req.AccountID, req.SiteID = c.accountID, c.siteID
	req.Scope = scopeFromContext(ctx)
	if req.Scope.Kind == "" || req.Scope.UID == "" {
		return fmt.Errorf("cloudflare: coordinator %s requires resource kind and UID: %w", req.Op, ErrInvalid)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("cloudflare: encode coordinator %s request: %w", req.Op, ErrInvalid)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("cloudflare: create coordinator %s request: %w", req.Op, ErrInvalid)
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.token)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Cache-Control", "no-store")

	started := time.Now()
	defer func() {
		recordCoordinatorRequest(req.Op, req.Scope.Kind, c.siteID, time.Since(started), requestErr)
	}()
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return coordinatorTransportError(ctx, req.Op)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return fmt.Errorf("cloudflare: coordinator %s rejected redirect: %w", req.Op, ErrUnavailable)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCoordinatorResponseBytes+1))
	if err != nil {
		return coordinatorTransportError(ctx, req.Op)
	}
	var envelope struct {
		Result json.RawMessage
		Code   string
	}
	if len(data) > maxCoordinatorResponseBytes || json.Unmarshal(data, &envelope) != nil {
		return fmt.Errorf("cloudflare: invalid coordinator %s response: %w", req.Op, ErrUnavailable)
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("cloudflare: coordinator %s: %w", req.Op, coordinatorError(envelope.Code))
	}

	if resp.StatusCode != http.StatusOK || envelope.Code != "" || len(envelope.Result) == 0 {
		return fmt.Errorf("cloudflare: invalid coordinator %s response: %w", req.Op, ErrUnavailable)
	}
	if dest == nil {
		if !bytes.Equal(envelope.Result, []byte("null")) {
			return fmt.Errorf("cloudflare: invalid coordinator %s result: %w", req.Op, ErrUnavailable)
		}
		return nil
	}
	if err := json.Unmarshal(envelope.Result, dest); err != nil {
		return fmt.Errorf("cloudflare: invalid coordinator %s result: %w", req.Op, ErrUnavailable)
	}
	return nil
}

func coordinatorTransportError(ctx context.Context, op string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("cloudflare: coordinator %s transport failed: %w", op, ErrUnavailable)
}

func coordinatorError(code string) error {
	switch code {
	case "NotFound":
		return ErrNotFound
	case "UnsupportedAccessRule":
		return ErrUnsupportedAccessRule
	case "AccessPending":
		return ErrAccessPending
	case "Conflict":
		return ErrConflict
	case "Forbidden":
		return ErrForbidden
	case "Invalid":
		return ErrInvalid
	case "RateLimited":
		return ErrRateLimited
	default:
		return ErrUnavailable
	}
}

func coordinatorList[T any](ctx context.Context, c *coordinatorClient, req coordinatorRequest) ([]T, error) {
	var result []T
	if err := c.execute(ctx, req, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func coordinatorValue[T any](ctx context.Context, c *coordinatorClient, req coordinatorRequest) (*T, error) {
	var result *T
	if err := c.execute(ctx, req, &result); err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("cloudflare: empty coordinator %s result: %w", req.Op, ErrUnavailable)
	}
	return result, nil
}

func (c *coordinatorClient) Tunnels() Tunnels {
	return coordinatorTunnels{c}
}

func (c *coordinatorClient) Configurations() Configurations {
	return coordinatorConfigurations{c}
}

func (c *coordinatorClient) TunnelRoutes() TunnelRoutes {
	return coordinatorTunnelRoutes{c}
}

func (c *coordinatorClient) DNSRecords() DNSRecords {
	return coordinatorDNSRecords{c}
}

func (c *coordinatorClient) Zones() Zones {
	return coordinatorZones{c}
}

func (c *coordinatorClient) AccessApplications() AccessApplications {
	return coordinatorAccessApplications{c}
}

func (c *coordinatorClient) AccessTags() AccessTags {
	return coordinatorAccessTags{c}
}

func (c *coordinatorClient) AccessPolicies() AccessPolicies {
	return coordinatorAccessPolicies{c}
}

func (c *coordinatorClient) IdentityProviders() IdentityProviders {
	return coordinatorIdentityProviders{c}
}

func (c *coordinatorClient) Failover() Failover {
	return coordinatorFailover{c}
}

func (c *coordinatorClient) cleanupPending(ctx context.Context, op string) error {
	return c.execute(ctx, coordinatorRequest{Op: op}, nil)
}

type coordinatorTunnels struct{ client *coordinatorClient }

func (t coordinatorTunnels) Create(ctx context.Context, in CreateTunnelInput) (*Tunnel, error) {
	return coordinatorValue[Tunnel](ctx, t.client, coordinatorRequest{Op: "Tunnels.Create", Input: in})
}

func (t coordinatorTunnels) Rename(ctx context.Context, id string, in RenameTunnelInput) (*Tunnel, error) {
	return coordinatorValue[Tunnel](ctx, t.client, coordinatorRequest{Op: "Tunnels.Rename", ID: id, Input: in})
}

func (t coordinatorTunnels) List(ctx context.Context, name string) ([]Tunnel, error) {
	return coordinatorList[Tunnel](ctx, t.client, coordinatorRequest{Op: "Tunnels.List", Name: name})
}

func (t coordinatorTunnels) Get(ctx context.Context, id string) (*Tunnel, error) {
	return coordinatorValue[Tunnel](ctx, t.client, coordinatorRequest{Op: "Tunnels.Get", ID: id})
}

func (t coordinatorTunnels) Delete(ctx context.Context, id string) error {
	return t.client.execute(ctx, coordinatorRequest{Op: "Tunnels.Delete", ID: id}, nil)
}

func (t coordinatorTunnels) Token(ctx context.Context, id string) (string, error) {
	result, err := coordinatorValue[string](ctx, t.client, coordinatorRequest{Op: "Tunnels.Token", ID: id})
	if err != nil {
		return "", err
	}
	if *result == "" {
		return "", fmt.Errorf("cloudflare: empty coordinator Tunnels.Token result: %w", ErrUnavailable)
	}
	return *result, nil
}

type coordinatorConfigurations struct{ client *coordinatorClient }

func (c coordinatorConfigurations) Update(ctx context.Context, tunnelID string, config TunnelConfiguration) error {
	if err := config.validate(); err != nil {
		return err
	}
	op := updateConfigurationOp
	for _, rule := range config.Ingress {
		if rule.Path != "" {
			op = updateConfigurationV3Op
			break
		}
		if rule.OriginRequest != nil {
			op = updateConfigurationV2Op
		}
	}
	return c.client.execute(ctx, coordinatorRequest{Op: op, ID: tunnelID, Input: config}, nil)
}

type coordinatorTunnelRoutes struct{ client *coordinatorClient }

func (r coordinatorTunnelRoutes) List(ctx context.Context, filter ListTunnelRoutesFilter) ([]TunnelRoute, error) {
	return coordinatorList[TunnelRoute](ctx, r.client, coordinatorRequest{Op: "TunnelRoutes.List", Input: filter})
}

func (r coordinatorTunnelRoutes) Create(ctx context.Context, in TunnelRouteInput) (*TunnelRoute, error) {
	return coordinatorValue[TunnelRoute](ctx, r.client, coordinatorRequest{Op: "TunnelRoutes.Create", Input: in})
}

func (r coordinatorTunnelRoutes) Get(ctx context.Context, id string) (*TunnelRoute, error) {
	return coordinatorValue[TunnelRoute](ctx, r.client, coordinatorRequest{Op: "TunnelRoutes.Get", ID: id})
}

func (r coordinatorTunnelRoutes) Edit(ctx context.Context, id string, in TunnelRouteInput) (*TunnelRoute, error) {
	return coordinatorValue[TunnelRoute](ctx, r.client, coordinatorRequest{Op: "TunnelRoutes.Edit", ID: id, Input: in})
}

func (r coordinatorTunnelRoutes) Delete(ctx context.Context, id string) error {
	return r.client.execute(ctx, coordinatorRequest{Op: "TunnelRoutes.Delete", ID: id}, nil)
}

type coordinatorDNSRecords struct{ client *coordinatorClient }

func (d coordinatorDNSRecords) List(ctx context.Context, zoneID, name, recordType string) ([]DNSRecord, error) {
	if recordType != dnsTypeCNAME {
		return nil, ErrInvalid
	}
	return coordinatorList[DNSRecord](ctx, d.client, coordinatorRequest{Op: "DNSRecords.List", ZoneID: zoneID, Name: name, Type: recordType})
}

func (d coordinatorDNSRecords) Create(ctx context.Context, in DNSRecordInput) (*DNSRecord, error) {
	return d.write(ctx, "DNSRecords.Create", "", in)
}

func (d coordinatorDNSRecords) Update(ctx context.Context, id string, in DNSRecordInput) (*DNSRecord, error) {
	return d.write(ctx, "DNSRecords.Update", id, in)
}

func (d coordinatorDNSRecords) write(ctx context.Context, op, id string, in DNSRecordInput) (*DNSRecord, error) {
	if in.Type != dnsTypeCNAME || !in.Proxied || !validDNSAccessAppAuthentication(in) {
		return nil, ErrInvalid
	}
	protected := len(in.AccessAppIDs) > 0
	if len(in.AccessAppAuthentication) > 0 {
		op += "Authenticated"
	} else if protected {
		op += "Protected"
	}
	record, err := coordinatorValue[DNSRecord](ctx, d.client, coordinatorRequest{Op: op, ID: id, Input: in})
	if err != nil {
		return nil, err
	}
	if protected && (record.ID == "" || (id != "" && record.ID != id) || record.ZoneID != in.ZoneID || record.Name != in.Name ||
		record.Type != in.Type || record.Content != in.Content || !record.Proxied || record.Comment != in.Comment) {
		return nil, fmt.Errorf("cloudflare: unexpected coordinator %s record: %w", op, ErrUnavailable)
	}
	return record, nil
}

func (d coordinatorDNSRecords) Delete(ctx context.Context, zoneID, id string) error {
	return d.client.execute(ctx, coordinatorRequest{Op: "DNSRecords.Delete", ZoneID: zoneID, ID: id}, nil)
}

type coordinatorZones struct{ client *coordinatorClient }

func (z coordinatorZones) List(ctx context.Context) ([]Zone, error) {
	return coordinatorList[Zone](ctx, z.client, coordinatorRequest{Op: "Zones.List"})
}

func (z coordinatorZones) Resolve(ctx context.Context, hostname string) (*Zone, error) {
	return coordinatorValue[Zone](ctx, z.client, coordinatorRequest{Op: "Zones.Resolve", Hostname: hostname})
}

type coordinatorAccessApplications struct{ client *coordinatorClient }

func (coordinatorAccessApplications) TracksAuthenticationOwnership() bool { return true }

func (a coordinatorAccessApplications) List(ctx context.Context, hostname string) ([]AccessApplication, error) {
	return coordinatorList[AccessApplication](ctx, a.client, coordinatorRequest{Op: "AccessApplications.List", Hostname: hostname})
}

func (a coordinatorAccessApplications) Create(ctx context.Context, in AccessApplicationInput) (*AccessApplication, error) {
	return a.write(ctx, "AccessApplications.Create", "", in)
}

func (a coordinatorAccessApplications) Update(ctx context.Context, id string, in AccessApplicationInput) (*AccessApplication, error) {
	return a.write(ctx, "AccessApplications.Update", id, in)
}

func (a coordinatorAccessApplications) write(ctx context.Context, op, id string, in AccessApplicationInput) (*AccessApplication, error) {
	wanted := in.Authentication
	if wanted != nil && (in.Public || !validAccessAuthentication(wanted, false)) {
		return nil, ErrInvalid
	}
	if in.UpdateAuthentication && wanted == nil {
		wanted = defaultAccessAuthentication()
	}
	if wanted != nil {
		op += "Authenticated"
	}
	app, err := coordinatorValue[AccessApplication](ctx, a.client, coordinatorRequest{Op: op, ID: id, Input: in})
	if err != nil {
		return nil, err
	}
	if !matchesAccessAuthentication(app.Authentication, wanted) {
		return nil, ErrAccessPending
	}
	return app, nil
}

func (a coordinatorAccessApplications) Delete(ctx context.Context, id string) error {
	return a.client.execute(ctx, coordinatorRequest{Op: "AccessApplications.Delete", ID: id}, nil)
}

func (a coordinatorAccessApplications) Verify(ctx context.Context, in AccessApplicationVerification) error {
	op := "AccessApplications.Verify"
	for _, app := range in.Applications {
		if app.Authentication == nil {
			continue
		}
		if !validAccessAuthentication(app.Authentication, true) {
			return ErrInvalid
		}
		op = "AccessApplications.VerifyAuthentication"
	}
	return a.client.execute(ctx, coordinatorRequest{Op: op, Input: in}, nil)
}

type coordinatorAccessTags struct{ client *coordinatorClient }

func (t coordinatorAccessTags) Ensure(ctx context.Context, name string) error {
	return t.client.execute(ctx, coordinatorRequest{Op: "AccessTags.Ensure", Name: name}, nil)
}

func (t coordinatorAccessTags) Delete(ctx context.Context, name string) error {
	return t.client.execute(ctx, coordinatorRequest{Op: "AccessTags.Delete", Name: name}, nil)
}

type coordinatorAccessPolicies struct{ client *coordinatorClient }

func (p coordinatorAccessPolicies) List(ctx context.Context) ([]AccessPolicy, error) {
	return coordinatorList[AccessPolicy](ctx, p.client, coordinatorRequest{Op: "AccessPolicies.List"})
}

func (p coordinatorAccessPolicies) GetMetadata(ctx context.Context, id string) (*AccessPolicy, error) {
	return coordinatorValue[AccessPolicy](ctx, p.client, coordinatorRequest{Op: "AccessPolicies.GetMetadata", ID: id})
}

func (p coordinatorAccessPolicies) Get(ctx context.Context, id string) (*AccessPolicy, error) {
	return coordinatorValue[AccessPolicy](ctx, p.client, coordinatorRequest{Op: "AccessPolicies.Get", ID: id})
}

func (p coordinatorAccessPolicies) Create(ctx context.Context, in AccessPolicyInput) (*AccessPolicy, error) {
	return p.write(ctx, "AccessPolicies.Create", "", in)
}

func (p coordinatorAccessPolicies) Update(ctx context.Context, id string, in AccessPolicyInput) (*AccessPolicy, error) {
	return p.write(ctx, "AccessPolicies.Update", id, in)
}

func (p coordinatorAccessPolicies) write(ctx context.Context, op, id string, in AccessPolicyInput) (*AccessPolicy, error) {
	if !validIdentitySelectors(in) {
		return nil, ErrInvalid
	}
	if in.UpdateIdentity || HasIdentitySelectors(in.Include, in.Exclude, in.Require) {
		op += "WithIdentity"
	}
	return coordinatorValue[AccessPolicy](ctx, p.client, coordinatorRequest{Op: op, ID: id, Input: in})
}

func (p coordinatorAccessPolicies) Delete(ctx context.Context, id string) error {
	return p.client.execute(ctx, coordinatorRequest{Op: "AccessPolicies.Delete", ID: id}, nil)
}

type coordinatorFailover struct{ client *coordinatorClient }

const (
	decideFailoverV2Op = "Failover.DecideV2"
	decideFailoverV3Op = "Failover.DecideV3"
	confirmFailoverOp  = "Failover.Confirm"
	switchoverOp       = "Failover.Switchover"
)

func (f coordinatorFailover) Decide(ctx context.Context, in FailoverInput) (*FailoverState, error) {
	decision := failoverDecisionInput{in.Policy, in.LeaseSeconds, in.ForceToken}
	if in.Policy == failoverPolicyHealthAware && !in.validHealthAwareInput() {
		return nil, ErrInvalid
	}
	if !in.Evidence {
		return coordinatorValue[FailoverState](ctx, f.client, coordinatorRequest{Op: "Failover.Decide", Input: decision})
	}
	input := failoverEvidenceInput{decision, in.ConfigurationFingerprint, in.RequireMatch, in.BlockAcquisition, in.EvidenceExpiresAtMillis}
	if in.Policy == failoverPolicyHealthAware {
		health := struct {
			failoverEvidenceInput
			HealthState           string `json:",omitempty"`
			HealthExpiresAtMillis int64  `json:",omitempty"`
			Priority              int32
			CooldownSeconds       int64
			Maintenance           bool
		}{input, in.HealthState, in.HealthExpiresAtMillis, in.Priority, in.CooldownSeconds, in.Maintenance}
		state, err := f.evidence(ctx, decideFailoverV3Op, health)
		if err != nil {
			return nil, err
		}
		if !validHealthDecision(state) {
			return nil, ErrUnavailable
		}
		return state, nil
	}
	return f.evidence(ctx, decideFailoverV2Op, input)
}

type failoverDecisionInput struct {
	Policy       string
	LeaseSeconds int32
	ForceToken   string
}

type failoverEvidenceInput struct {
	failoverDecisionInput
	ConfigurationFingerprint string
	RequireMatch             bool
	BlockAcquisition         bool
	EvidenceExpiresAtMillis  int64 `json:",omitempty"`
}

func validHealthDecision(state *FailoverState) bool {
	if state.CooldownUntil < 0 || state.CooldownUntil > maxWireInteger {
		return false
	}
	switch state.HealthDecision {
	case HealthDecisionServing:
		return state.MatchRequired && (state.Action == FailoverAcquire && state.CutoverPending ||
			state.Action == FailoverHold || state.Action == FailoverRenew)
	case HealthDecisionDraining:
		return state.Action == FailoverDrain
	case HealthDecisionUnknown:
		return state.Action == FailoverHold || state.Action == FailoverRenew
	case HealthDecisionWaiting:
		return state.Action == FailoverWait
	case HealthDecisionIneligible:
		return state.Action == FailoverBlocked || state.CutoverPending && (state.Action == FailoverHold || state.Action == FailoverRenew)
	case HealthDecisionCooldown, HealthDecisionElecting:
		return state.Action == FailoverBlocked
	case HealthDecisionConfigurationBlocked:
		return state.Action == FailoverBlocked || state.Action == FailoverHold || state.Action == FailoverRenew
	default:
		return false
	}
}

func (f coordinatorFailover) Confirm(ctx context.Context, in FailoverInput) (*FailoverState, error) {
	input := struct{ ConfigurationFingerprint string }{in.ConfigurationFingerprint}
	state, err := f.evidence(ctx, confirmFailoverOp, input)
	if err != nil {
		return nil, err
	}
	if state.Action != FailoverHold || state.ConfigurationResult != ConfigurationMatch {
		return nil, ErrUnavailable
	}
	return state, nil
}

func (f coordinatorFailover) evidence(ctx context.Context, op string, input any) (*FailoverState, error) {
	type evidenceState struct {
		FailoverState
		MatchRequired *bool
	}
	state, err := coordinatorValue[evidenceState](ctx, f.client, coordinatorRequest{Op: op, Input: input})
	if err != nil {
		return nil, err
	}
	if state.MatchRequired == nil {
		return nil, ErrUnavailable
	}
	switch state.ConfigurationResult {
	case ConfigurationMatch, ConfigurationMismatch, ConfigurationUnknown, ConfigurationPending, ConfigurationBootstrapRequired:
		state.FailoverState.MatchRequired = *state.MatchRequired
		return &state.FailoverState, nil
	default:
		return nil, ErrUnavailable
	}
}

func (f coordinatorFailover) Renew(ctx context.Context, in FailoverRenewalInput) (*FailoverState, error) {
	if !in.valid(scopeFromContext(ctx)) {
		return nil, ErrInvalid
	}
	return coordinatorValue[FailoverState](ctx, f.client, coordinatorRequest{Op: "Failover.Renew", Input: in})
}

func (f coordinatorFailover) Inspect(ctx context.Context, _ FailoverInput) (*FailoverState, error) {
	return coordinatorValue[FailoverState](ctx, f.client, coordinatorRequest{Op: "Failover.Inspect"})
}

func (f coordinatorFailover) Release(ctx context.Context, in FailoverInput) (*FailoverState, error) {
	req := coordinatorRequest{Op: "Failover.Release"}
	if in.CheckDNS || in.CheckAccess {
		req.Input = struct {
			CheckDNS    bool
			CheckAccess bool
		}{in.CheckDNS, in.CheckAccess}
	}
	return coordinatorValue[FailoverState](ctx, f.client, req)
}

func (f coordinatorFailover) Switchover(ctx context.Context, in SwitchoverInput) (*SwitchoverState, error) {
	scope := scopeFromContext(ctx)
	if !in.valid(scope, f.client.siteID) {
		return nil, ErrInvalid
	}
	state, err := coordinatorValue[SwitchoverState](ctx, f.client, coordinatorRequest{Op: switchoverOp, Input: in})
	if err != nil {
		return nil, err
	}
	if !state.valid(scope) {
		return nil, ErrUnavailable
	}
	return state, nil
}
