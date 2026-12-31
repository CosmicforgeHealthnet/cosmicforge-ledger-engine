package identity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
)

var ErrUnauthenticated = errors.New("unauthenticated")
var ErrUnavailable = errors.New("identity service unavailable")

type Principal struct {
	Issuer, Subject, Role, TenantID string
	// Verified means that the person did a second step within the last five minutes.
	Verified bool
	// ApplicationID is the application of an API key: what it asks for is recorded under it.
	ApplicationID string
	// Scopes are what a CosmicForge app may do here, separated by spaces. Empty for everybody else.
	Scopes string
}

// AppIssuer marks a CosmicForge app, such as HealthNet, that uses its own short-lived pass. Its subject is the app's ID, which
// stays the same when its secret changes. It has the role of a shop's server: the same requests, checked by the same rules.
const AppIssuer = "connected-app"

// appScopes is what each scope of an app opens. An app also needs its role to allow the action, except for what only apps do.
var appScopes = map[string]string{"read": "read", "create": "payments", "ask": "payments", "add_customer": "payments", "consent": "payments", "people": "people", "send_events": "events", "signal": "signals"}

// KeyRole is the role of a shop's server using a secret API key. It reads, and asks for payments and refunds;
// a refund still waits for a person to approve it. It never decides, manages keys or changes the team.
const KeyRole = "api_key"

// Allows says what each role may do. An owner may do everything.
func (p Principal) Allows(action string) bool {
	if p.Issuer == AppIssuer {
		scope := appScopes[action]
		return scope != "" && slices.Contains(strings.Fields(p.Scopes), scope)
	}
	switch action {
	case "read":
		return p.Role == "owner" || p.Role == "maker" || p.Role == "checker" || p.Role == "developer" || p.Role == "auditor" || p.Role == "sandbox_operator" || p.Role == KeyRole
	case "create":
		return p.Role == "owner" || p.Role == "maker" || p.Role == KeyRole
	// Whoever works in a shop can be lent the permission to ask for something or to approve it. Then the store checks it.
	case "borrow":
		return p.Role != KeyRole && p.Allows("read")
	case "ask":
		return p.Allows("create") || p.Allows("borrow")
	case "decide":
		return p.Allows("approve") || p.Allows("borrow")
	case "approve":
		return p.Role == "owner" || p.Role == "checker"
	case "simulate":
		return p.Role == "owner" || p.Role == "sandbox_operator"
	case "team":
		return p.Role == "owner"
	case "manage":
		return p.Role == "owner" || p.Role == "developer"
	case "add_customer": // a shop's server adds its customers itself, to save their cards
		return p.Role == "owner" || p.Role == "developer" || p.Role == KeyRole
	case "consent": // write down what a customer agreed to, and that they withdrew it
		return p.Role == "owner" || p.Role == "maker" || p.Role == "developer" || p.Role == KeyRole
	case "privacy": // give out, correct or erase a customer's details
		return p.Role == "owner"
	case "see_privacy":
		return p.Role == "owner" || p.Role == "auditor"
	case "scenario": // run a fixed sandbox test, which makes its own test records
		return p.Role == "owner" || p.Role == "developer" || p.Role == "sandbox_operator"
	}
	return false
}

// Merchant is one merchant a signed-in person belongs to, with their role there.
type Merchant struct {
	ID   string `json:"merchant_id"`
	Name string `json:"name"`
	Role string `json:"role"`
}
type Verifier interface {
	Verify(context.Context, string, string) (Principal, error)
	// Merchants identifies the person and lists their merchants. The principal has no role or tenant.
	Merchants(context.Context, string) (Principal, []Merchant, error)
}
type Directory interface {
	LocalToken(context.Context, string, string) (Principal, error)
	LocalMerchants(context.Context, string) (Principal, []Merchant, error)
}

// Local accepts the seeded tokens of a developer's computer. It is refused everywhere else.
type Local struct{ Directory Directory }

func localHash(token string) (string, bool) {
	if !strings.HasPrefix(token, "cf_local_") || len(token) < 45 || len(token) > 256 {
		return "", false
	}
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:]), true
}
func (l Local) Verify(ctx context.Context, token, tenant string) (Principal, error) {
	hash, ok := localHash(token)
	if !ok {
		return Principal{}, ErrUnauthenticated
	}
	return l.Directory.LocalToken(ctx, hash, tenant)
}
func (l Local) Merchants(ctx context.Context, token string) (Principal, []Merchant, error) {
	hash, ok := localHash(token)
	if !ok {
		return Principal{}, nil, ErrUnauthenticated
	}
	return l.Directory.LocalMerchants(ctx, hash)
}
