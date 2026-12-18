package identity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/cosmicforge-fintech/cufs/internal/telemetry"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var ErrUnauthenticated = errors.New("unauthenticated")
var ErrUnavailable = errors.New("identity service unavailable")

type Principal struct{ Issuer, Subject, Role, TenantID string }

func (p Principal) Allows(action string) bool {
	switch action {
	case "read":
		return p.Role == "owner" || p.Role == "maker" || p.Role == "checker" || p.Role == "developer" || p.Role == "auditor" || p.Role == "sandbox_operator"
	case "create":
		return p.Role == "owner" || p.Role == "maker"
	case "approve":
		return p.Role == "checker"
	case "simulate":
		return p.Role == "sandbox_operator"
	case "manage":
		return p.Role == "owner" || p.Role == "developer"
	}
	return false
}

type Verifier interface {
	Verify(context.Context, string, string) (Principal, error)
}
type Directory interface {
	LocalToken(context.Context, string, string) (Principal, error)
	Membership(context.Context, string, string, string) (Principal, error)
}
type Local struct{ Directory Directory }

func (l Local) Verify(ctx context.Context, token, tenant string) (Principal, error) {
	if !strings.HasPrefix(token, "cf_local_") || len(token) < 45 || len(token) > 256 {
		return Principal{}, ErrUnauthenticated
	}
	h := sha256.Sum256([]byte(token))
	return l.Directory.LocalToken(ctx, hex.EncodeToString(h[:]), tenant)
}

type Introspector struct {
	Directory                                    Directory
	Endpoint, Issuer, Audience, ClientID, Secret string
	HTTP                                         *http.Client
}

func NewHTTPClient() *http.Client {
	return &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type claims struct {
	Active    bool            `json:"active"`
	Subject   string          `json:"sub"`
	Issuer    string          `json:"iss"`
	Audience  json.RawMessage `json:"aud"`
	Expiry    int64           `json:"exp"`
	NotBefore int64           `json:"nbf"`
}

func audienceMatches(raw json.RawMessage, expected string) bool {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one == expected
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil {
		for _, a := range many {
			if a == expected {
				return true
			}
		}
	}
	return false
}
func unavailable(reason string) error {
	return errors.Join(ErrUnavailable, telemetry.SafeError(reason))
}
func (i Introspector) Verify(ctx context.Context, token, tenant string) (Principal, error) {
	if len(token) < 16 || len(token) > 8192 {
		return Principal{}, ErrUnauthenticated
	}
	data := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, i.Endpoint, strings.NewReader(data.Encode()))
	if e != nil {
		return Principal{}, unavailable("introspection request invalid")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(url.QueryEscape(i.ClientID), url.QueryEscape(i.Secret))
	res, e := i.HTTP.Do(req)
	if e != nil {
		return Principal{}, errors.Join(ErrUnavailable, e)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return Principal{}, unavailable("introspection returned status " + strconv.Itoa(res.StatusCode))
	}
	var c claims
	dec := json.NewDecoder(io.LimitReader(res.Body, 32<<10))
	if dec.Decode(&c) != nil {
		return Principal{}, unavailable("introspection response invalid")
	}
	var trailing any
	if dec.Decode(&trailing) != io.EOF {
		return Principal{}, unavailable("introspection response invalid")
	}
	now := time.Now().Unix()
	if !c.Active || c.Subject == "" || len(c.Subject) > 255 || c.Issuer != i.Issuer || !audienceMatches(c.Audience, i.Audience) || c.Expiry <= now || c.NotBefore > now {
		return Principal{}, ErrUnauthenticated
	}
	return i.Directory.Membership(ctx, c.Issuer, c.Subject, tenant)
}
