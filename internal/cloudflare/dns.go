package cloudflare

import (
	"context"
	"slices"
)

const dnsTypeCNAME = "CNAME"

type DNSRecord struct {
	ID      string
	ZoneID  string
	Name    string
	Type    string
	Content string
	Proxied bool
	Comment string
}

type DNSRecordInput struct {
	ZoneID                  string
	Name                    string
	Type                    string
	Content                 string
	Proxied                 bool
	Comment                 string
	AccessAppIDs            []string                                     `json:",omitempty"`
	AccessAppAuthentication []AccessApplicationAuthenticationExpectation `json:",omitempty"`
}

func validDNSAccessAppAuthentication(in DNSRecordInput) bool {
	seen := make(map[string]bool, len(in.AccessAppAuthentication))
	for _, app := range in.AccessAppAuthentication {
		if app.ID == "" || seen[app.ID] || !slices.Contains(in.AccessAppIDs, app.ID) ||
			app.Authentication == nil || !validAccessAuthentication(app.Authentication, true) {
			return false
		}
		seen[app.ID] = true
	}
	return true
}

// DNSRecords discovers and manages public-hostname CNAME records.
type DNSRecords interface {
	List(ctx context.Context, zoneID, name, recordType string) ([]DNSRecord, error)
	Create(ctx context.Context, in DNSRecordInput) (*DNSRecord, error)
	Update(ctx context.Context, id string, in DNSRecordInput) (*DNSRecord, error)
	Delete(ctx context.Context, zoneID, id string) error
}
