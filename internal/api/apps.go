package api

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/cosmicforge-fintech/cufs/internal/financial"
	"github.com/cosmicforge-fintech/cufs/internal/store"
	"github.com/cosmicforge-fintech/cufs/internal/webhook"
)

func (s Service) apps() store.Apps { return store.Apps{Pool: s.Finance.Pool} }

// appToken gives the pass of a request from a CosmicForge app.
func appToken(r *http.Request) (string, bool) {
	header := r.Header.Values("Authorization")
	if len(header) != 1 {
		return "", false
	}
	token, ok := strings.CutPrefix(header[0], "Bearer ")
	return token, ok && strings.HasPrefix(token, store.AppPrefix) && len(token) == len(store.AppPrefix)+store.SecretLength
}

// oauthFail answers an app's server the way OAuth describes. A problem of ours keeps our own form.
func (s Service) oauthFail(w http.ResponseWriter, r *http.Request, e error) {
	var p store.PassProblem
	if !errors.As(e, &p) {
		s.respondErr(w, r, e)
		return
	}
	status := 400
	if p == "invalid_client" {
		status = 401
		w.Header().Set("WWW-Authenticate", `Basic realm="CosmicForge"`)
	}
	write(w, status, map[string]string{"error": string(p)})
}

// appForm reads a form from an app's server and who sends it: in the Basic header, or in the form.
func (s Service) appForm(w http.ResponseWriter, r *http.Request) (form url.Values, app, secret string, ok bool) {
	// No limit on wrong secrets: one has more than 256 random bits. The limit keeps one address from taking all the time there is.
	if !s.allowed(w, r, "app-pass:"+client(r)) {
		return
	}
	mt, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if e != nil || mt != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
		s.oauthFail(w, r, store.PassProblem("invalid_request"))
		return
	}
	form = r.PostForm
	for _, v := range form {
		if len(v) != 1 || len(v[0]) > 2000 || strings.Contains(v[0], "\x00") {
			s.oauthFail(w, r, store.PassProblem("invalid_request"))
			return
		}
	}
	app, secret = form.Get("client_id"), form.Get("client_secret")
	if name, pass, basic := r.BasicAuth(); basic {
		name, e1 := url.QueryUnescape(name)
		pass, e2 := url.QueryUnescape(pass)
		if e1 != nil || e2 != nil || secret != "" || (app != "" && app != name) {
			s.oauthFail(w, r, store.PassProblem("invalid_request"))
			return
		}
		app, secret = name, pass
	}
	if app == "" || strings.Contains(app, "\x00") || !strings.HasPrefix(secret, store.AppSecretPrefix) {
		s.oauthFail(w, r, store.PassProblem("invalid_client"))
		return
	}
	return form, app, secret, true
}

// appPass gives an app its own pass, or swaps the code of a sign-in for a pass and a signed statement of who signed in.
func (s Service) appPass(w http.ResponseWriter, r *http.Request) {
	form, app, secret, ok := s.appForm(w, r)
	if !ok {
		return
	}
	answer := map[string]any{"token_type": "Bearer", "expires_in": store.PassMinutes * 60}
	switch form.Get("grant_type") {
	case "client_credentials":
		token, scopes, tenant, e := s.apps().Pass(r.Context(), app, secret, strings.Fields(form.Get("scope")))
		if e != nil {
			s.oauthFail(w, r, e)
			return
		}
		answer["access_token"], answer["scope"], answer["merchant_id"] = token, strings.Join(scopes, " "), tenant
	case "authorization_code":
		if s.APIOrigin == "" {
			fail(w, r, 503, "sign_in_not_set_up")
			return
		}
		verifier, subject := form.Get("code_verifier"), form.Get("subject_ref")
		if form.Get("code") == "" || len(verifier) < 43 || len(verifier) > 128 || (subject != "" && !financial.ValidOpaque(subject)) {
			s.oauthFail(w, r, store.PassProblem("invalid_request"))
			return
		}
		sum := sha256.Sum256([]byte(verifier))
		token, who, e := s.apps().Exchange(r.Context(), app, secret, form.Get("code"), form.Get("redirect_uri"), base64.RawURLEncoding.EncodeToString(sum[:]), subject)
		if e != nil {
			s.oauthFail(w, r, e)
			return
		}
		answer["access_token"], answer["scope"], answer["id_token"] = token, strings.Join(who.Shares, " "), s.idToken(app, who, time.Now())
	default:
		s.oauthFail(w, r, store.PassProblem("unsupported_grant_type"))
		return
	}
	write(w, 200, answer)
}
func (s Service) endAppPass(w http.ResponseWriter, r *http.Request) {
	form, app, secret, ok := s.appForm(w, r)
	if !ok {
		return
	}
	if e := s.apps().EndPass(r.Context(), app, secret, form.Get("token")); e != nil {
		s.oauthFail(w, r, e)
		return
	}
	write(w, 200, map[string]string{"status": "ended"})
}

// keyName is a digest of a public key, so a new key has a new name.
func keyName(public ed25519.PublicKey) string {
	sum := sha256.Sum256(public)
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}
func (s Service) idToken(app string, who store.SignedIn, now time.Time) string {
	kid := keyName(s.Accounts.Steps.IdentityKeys()[0])
	claims := map[string]any{"iss": s.APIOrigin, "sub": who.Subject, "aud": app, "iat": now.Unix(), "exp": now.Add(store.PassMinutes * time.Minute).Unix(), "auth_time": who.SignedInAt.Unix()}
	if who.Nonce != nil {
		claims["nonce"] = *who.Nonce
	}
	if who.Email != nil {
		claims["email"], claims["email_verified"] = *who.Email, true
	}
	part := func(v any) string {
		b, _ := json.Marshal(v) // plain strings and numbers always work
		return base64.RawURLEncoding.EncodeToString(b)
	}
	text := part(map[string]string{"alg": "EdDSA", "typ": "JWT", "kid": kid}) + "." + part(claims)
	return text + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(s.Accounts.Steps.IdentityKey(), []byte(text)))
}
func (s Service) identityKeys(w http.ResponseWriter, r *http.Request) {
	keys := []map[string]string{}
	for _, public := range s.Accounts.Steps.IdentityKeys() {
		keys = append(keys, map[string]string{"kty": "OKP", "crv": "Ed25519", "use": "sig", "alg": "EdDSA", "kid": keyName(public), "x": base64.RawURLEncoding.EncodeToString(public)})
	}
	write(w, 200, map[string]any{"keys": keys})
}

// signInDescription is where an app's sign-in library finds everything.
func (s Service) signInDescription(w http.ResponseWriter, r *http.Request) {
	if s.APIOrigin == "" || s.Origin == "" {
		fail(w, r, 503, "sign_in_not_set_up")
		return
	}
	write(w, 200, map[string]any{
		"issuer": s.APIOrigin, "authorization_endpoint": s.Origin + "/authorise", "token_endpoint": s.APIOrigin + "/v1/oauth/token",
		"userinfo_endpoint": s.APIOrigin + "/v1/oauth/userinfo", "revocation_endpoint": s.APIOrigin + "/v1/oauth/revoke", "jwks_uri": s.APIOrigin + "/v1/oauth/keys",
		"response_types_supported": []string{"code"}, "response_modes_supported": []string{"query"}, "grant_types_supported": []string{"authorization_code", "client_credentials"},
		"subject_types_supported": []string{"pairwise"}, "id_token_signing_alg_values_supported": []string{"EdDSA"}, "scopes_supported": []string{"openid", "email"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"}, "code_challenge_methods_supported": []string{"S256"},
		"claims_supported": []string{"iss", "sub", "aud", "iat", "exp", "auth_time", "nonce", "email", "email_verified"}, "authorization_response_iss_parameter_supported": true,
	})
}

// signInAsk checks what an app asks for. An unknown scope is left out, as OpenID Connect wants.
func signInAsk(q url.Values) (store.SignInAsk, bool) {
	ask := store.SignInAsk{App: q.Get("client_id"), Redirect: q.Get("redirect_uri"), Challenge: q.Get("code_challenge"), Nonce: q.Get("nonce")}
	for _, v := range []string{"openid", "email"} {
		if slices.Contains(strings.Fields(q.Get("scope")), v) {
			ask.Shares = append(ask.Shares, v)
		}
	}
	challenge, e := base64.RawURLEncoding.DecodeString(ask.Challenge)
	ok := e == nil && len(challenge) == sha256.Size && len(ask.Challenge) == 43 && q.Get("code_challenge_method") == "S256" && q.Get("response_type") == "code" &&
		slices.Contains(ask.Shares, "openid") && len(ask.Nonce) <= 200 && len(q.Get("state")) <= 1000
	for _, v := range q {
		ok = ok && len(v) == 1 && !strings.Contains(v[0], "\x00")
	}
	return ask, ok
}

// signInRequest tells our own sign-in page which app asks for what, so that the person can decide.
func (s Service) signInRequest(w http.ResponseWriter, r *http.Request) {
	_, session, ok := s.mine(w, r)
	if !ok {
		return
	}
	ask, ok := signInAsk(r.URL.Query())
	if !ok {
		fail(w, r, 422, "invalid_sign_in_request")
		return
	}
	name, shared, e := s.apps().SignInApp(r.Context(), session, ask)
	if errors.Is(e, store.ErrAppRequest) {
		fail(w, r, 422, "invalid_sign_in_request")
		return
	}
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	to, _ := url.Parse(ask.Redirect) // the same as one we registered
	write(w, 200, map[string]any{"app": ask.App, "name": name, "returns_to": to.Host, "shares": ask.Shares, "shared_before": shared})
}

// answerSignIn takes the person's answer. The page then opens redirect_to, which is always an address registered for the app.
func (s Service) answerSignIn(w http.ResponseWriter, r *http.Request) {
	_, session, ok := s.mine(w, r)
	var in struct {
		// Request is what the app put after the ? of our page's address.
		Request string `json:"request"`
		Allow   bool   `json:"allow"`
	}
	if !ok || !decode(w, r, &in) {
		return
	}
	if s.APIOrigin == "" {
		fail(w, r, 503, "sign_in_not_set_up")
		return
	}
	q, e := url.ParseQuery(in.Request)
	ask, ok := signInAsk(q)
	if e != nil || !ok {
		fail(w, r, 422, "invalid_sign_in_request")
		return
	}
	answer := url.Values{"iss": {s.APIOrigin}}
	if in.Allow {
		var code string
		code, e = s.apps().Allow(r.Context(), session, ask)
		answer.Set("code", code)
	} else {
		_, _, e = s.apps().SignInApp(r.Context(), session, ask)
		answer.Set("error", "access_denied")
	}
	if errors.Is(e, store.ErrAppRequest) {
		fail(w, r, 422, "invalid_sign_in_request")
		return
	}
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	if v := q.Get("state"); v != "" {
		answer.Set("state", v)
	}
	to, _ := url.Parse(ask.Redirect)
	if to.RawQuery != "" {
		to.RawQuery += "&"
	}
	to.RawQuery += answer.Encode()
	write(w, 200, map[string]string{"redirect_to": to.String()})
}
func (s Service) passHolder(w http.ResponseWriter, r *http.Request) {
	token, ok := appToken(r)
	if !ok {
		fail(w, r, 401, "unauthenticated")
		return
	}
	if !s.allowed(w, r, "pass:"+store.Digest(token)) {
		return
	}
	subject, email, e := s.apps().PassHolder(r.Context(), token)
	if e != nil {
		s.identityErr(w, r, e)
		return
	}
	out := map[string]any{"sub": subject}
	if email != nil {
		out["email"], out["email_verified"] = *email, true
	}
	write(w, 200, out)
}
func (s Service) myApps(w http.ResponseWriter, r *http.Request) {
	_, session, ok := s.mine(w, r)
	if !ok {
		return
	}
	out, e := s.apps().MyApps(r.Context(), session)
	s.books(w, r, 200, map[string]any{"items": out}, e)
}
func (s Service) disconnectApp(w http.ResponseWriter, r *http.Request) {
	_, session, ok := s.mine(w, r)
	if ok && decode(w, r, &struct{}{}) {
		s.books(w, r, 200, map[string]string{"status": "disconnected"}, s.apps().Disconnect(r.Context(), session, r.PathValue("app")))
	}
}

func (s Service) putPerson(w http.ResponseWriter, r *http.Request) {
	var in store.NewPerson
	if !decode(w, r, &in) {
		return
	}
	out, known, e := s.Finance.PutPerson(r.Context(), principal(r), in)
	status := 201
	if known {
		status = 200
	}
	if errors.Is(e, store.ErrInvalid) {
		fail(w, r, 422, "invalid_person")
		return
	}
	s.books(w, r, status, out, e)
}
func (s Service) person(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r); ok {
		out, e := s.Finance.Person(r.Context(), principal(r), &id, nil)
		s.books(w, r, 200, out, e)
	}
}

// findPerson finds a person by the app's own number. There is no list: an app knows its own people.
func (s Service) findPerson(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	subject := q.Get("subject_ref")
	if len(q) != 1 || len(q["subject_ref"]) != 1 || !financial.ValidOpaque(subject) {
		fail(w, r, 400, "invalid_filter")
		return
	}
	out, e := s.Finance.Person(r.Context(), principal(r), nil, &subject)
	s.books(w, r, 200, out, e)
}
func (s Service) appEventTypes(w http.ResponseWriter, r *http.Request) {
	out, e := s.Finance.AppEventTypes(r.Context())
	s.books(w, r, 200, map[string]any{"items": out, "signature_header": appSignature, "tolerance_seconds": int(webhook.Tolerance.Seconds())}, e)
}

const appSignature = "CosmicForge-Signature"

// signedBody reads what an app signed with its own key into in, and gives the exact words, the signature and the app's name.
func (s Service) signedBody(w http.ResponseWriter, r *http.Request, in any) (body []byte, signature, code string, ok bool) {
	body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<10))
	if e != nil {
		fail(w, r, 413, "body_too_large")
		return
	}
	code, key, e := s.Finance.EventKey(r.Context(), principal(r))
	if e != nil {
		s.respondErr(w, r, e)
		return
	}
	given := r.Header.Values(appSignature)
	if len(given) != 1 || len(given[0]) > 300 || !webhook.VerifyApp(body, given[0], key, time.Now()) {
		fail(w, r, 401, "invalid_signature")
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, given[0], code, decode(w, r, in)
}

// receiveAppEvent takes one event. It answers once the event is safely stored; what follows from it happens afterwards.
func (s Service) receiveAppEvent(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	var in financial.AppEvent
	body, signature, code, ok := s.signedBody(w, r, &in)
	if !ok {
		return
	}
	// Who and where come from the pass. The envelope repeats them for whoever reads the event later, so they must agree.
	if in.Producer != code || in.Tenant != p.TenantID {
		fail(w, r, 403, "forbidden")
		return
	}
	out, replay, e := s.Finance.ReceiveAppEvent(r.Context(), p, in, body, signature)
	switch {
	case errors.Is(e, store.ErrInvalid):
		fail(w, r, 422, "invalid_event")
	case errors.Is(e, store.ErrEventType):
		fail(w, r, 422, "unknown_event_type")
	case e != nil:
		s.respondErr(w, r, e)
	default:
		if firstOrAgain(w, replay) == 200 {
			write(w, 200, out)
			return
		}
		write(w, 202, out)
	}
}
func (s Service) appFilter(w http.ResponseWriter, r *http.Request, more ...string) (store.AppFilter, bool) {
	f, ok := filters(w, r, append([]string{"limit", "offset", "payment", "reference"}, more...)...)
	q := r.URL.Query()
	return store.AppFilter{Payment: q.Get("payment"), Reference: f.Reference, State: q.Get("handled"), Limit: f.Limit, Offset: f.Offset}, ok
}
func (s Service) appEvents(w http.ResponseWriter, r *http.Request) {
	if f, ok := s.appFilter(w, r, "handled"); ok {
		out, total, e := s.Finance.AppEvents(r.Context(), principal(r), f)
		s.books(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
	}
}
func (s Service) appOutcomes(w http.ResponseWriter, r *http.Request) {
	if f, ok := s.appFilter(w, r); ok {
		out, total, e := s.Finance.AppOutcomes(r.Context(), principal(r), f)
		s.books(w, r, 200, map[string]any{"items": out, "total": total, "limit": f.Limit, "offset": f.Offset}, e)
	}
}
