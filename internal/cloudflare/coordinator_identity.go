package cloudflare

import (
	"crypto/sha256"
	"encoding/hex"
)

// CoordinatorClientIdentity returns a key for in-memory reuse of coordinator
// results. Keep it out of status, logs and metrics. Other clients have no key.
func CoordinatorClientIdentity(client Client) string {
	c, ok := client.(*coordinatorClient)
	if !ok || c == nil {
		return ""
	}
	digest := sha256.Sum256([]byte(c.endpoint + "\x00" + c.accountID + "\x00" + c.siteID + "\x00" + c.token))
	return hex.EncodeToString(digest[:])
}
