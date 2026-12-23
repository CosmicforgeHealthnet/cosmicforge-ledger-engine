package api

import (
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/identity"
	"github.com/cosmicforge-fintech/cufs/internal/store"
)

// apiKey gives the key of a request that names one: a bearer token with a key prefix.
func apiKey(r *http.Request) (string, bool) {
	header := r.Header.Values("Authorization")
	if len(header) != 1 {
		return "", false
	}
	token, ok := strings.CutPrefix(header[0], "Bearer ")
	if !ok || !(strings.HasPrefix(token, store.SecretPrefix) || strings.HasPrefix(token, store.PublishablePrefix)) {
		return "", false
	}
	return token, true
}

// keyHolder signs a shop's server in with its secret key. A publishable key is public and opens nothing here.
func (s Service) keyHolder(w http.ResponseWriter, r *http.Request, token, tenant string) (identity.Principal, bool) {
	if strings.HasPrefix(token, store.PublishablePrefix) {
		fail(w, r, 403, "publishable_key")
		return identity.Principal{}, false
	}
	k, e := store.Directory{Pool: s.Finance.Pool}.SecretKey(r.Context(), token, tenant)
	if e != nil {
		s.identityErr(w, r, e)
		return identity.Principal{}, false
	}
	if len(k.AllowedIPs) > 0 && !inRanges(clientAddr(r), k.AllowedIPs) {
		fail(w, r, 403, "address_not_allowed")
		return identity.Principal{}, false
	}
	return identity.Principal{Issuer: identity.KeyRole, Subject: k.ID, Role: identity.KeyRole, TenantID: tenant, ApplicationID: k.ApplicationID}, true
}

// clientAddr is the caller's exact address, found the same way as client.
func clientAddr(r *http.Request) netip.Addr {
	if v := r.Header.Values("X-Forwarded-For"); len(v) > 0 {
		all := strings.Split(v[len(v)-1], ",")
		if a, e := netip.ParseAddr(strings.TrimSpace(all[len(all)-1])); e == nil {
			return a.Unmap()
		}
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	a, _ := netip.ParseAddr(host)
	return a.Unmap()
}
func inRanges(a netip.Addr, ranges []netip.Prefix) bool {
	for _, p := range ranges {
		if a.IsValid() && p.Contains(a) {
			return true
		}
	}
	return false
}
func appID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("app")
	if !financial.ValidID(id) {
		fail(w, r, 404, "not_found")
		return "", false
	}
	return id, true
}

// created answers with a new key and, this once, its value.
func created(w http.ResponseWriter, k store.APIKey, token string) {
	write(w, 201, map[string]any{"key": k, "value": token})
}
func (s Service) listKeys(w http.ResponseWriter, r *http.Request) {
	app, ok := appID(w, r)
	if !ok {
		return
	}
	out, e := s.Finance.Keys(r.Context(), principal(r), app)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, map[string]any{"items": out, "max_secret_keys": store.MaxSecretKeys})
}

// createKey makes a key. A secret key can take money in, so it needs a recent second step.
func (s Service) createKey(w http.ResponseWriter, r *http.Request) {
	app, ok := appID(w, r)
	var in store.NewKey
	if !ok || !decode(w, r, &in) {
		return
	}
	if !in.Valid() {
		fail(w, r, 422, "invalid_request")
		return
	}
	if in.Kind == "secret" && !verified(w, r) {
		return
	}
	k, token, e := s.Finance.CreateKey(r.Context(), principal(r), app, in)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	created(w, k, token)
}

// secretNeedsStep asks for a recent second step before a secret key is revoked or rotated.
func (s Service) secretNeedsStep(w http.ResponseWriter, r *http.Request, app, id string) bool {
	kind, e := s.Finance.KeyKind(r.Context(), principal(r), app, id)
	if e != nil {
		s.respondErr(w, r, e)
		return false
	}
	return kind != "secret" || verified(w, r)
}
func (s Service) revokeKey(w http.ResponseWriter, r *http.Request) {
	app, ok := appID(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok || !decode(w, r, &struct{}{}) || !s.secretNeedsStep(w, r, app, id) {
		return
	}
	k, e := s.Finance.RevokeKey(r.Context(), principal(r), app, id)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	write(w, 200, k)
}
func (s Service) rotateKey(w http.ResponseWriter, r *http.Request) {
	app, ok := appID(w, r)
	if !ok {
		return
	}
	id, ok := pathID(w, r)
	if !ok || !decode(w, r, &struct{}{}) || !s.secretNeedsStep(w, r, app, id) {
		return
	}
	k, token, e := s.Finance.RotateKey(r.Context(), principal(r), app, id)
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	created(w, k, token)
}

// keysApp records a payment that a key asks for under the key's application. A key cannot name another one.
func keysApp(p identity.Principal, app *string) bool {
	if *app == "" {
		*app = p.ApplicationID
	}
	return *app == p.ApplicationID
}
