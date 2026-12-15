package main

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/palermostest25/DriveRelay/packages/store"
)

const oidcStateCookie = "driverelay_oidc_state"

type oidcAuthState struct {
	ProviderID  string
	Verifier    string
	Nonce       string
	RedirectTo  string // web hash redirect or macOS loopback callback URL
	CallbackURL string
	ExpiresAt   time.Time
}

type oidcDiscovery struct {
	Issuer        string `json:"issuer"`
	AuthEndpoint  string `json:"authorization_endpoint"`
	TokenEndpoint string `json:"token_endpoint"`
	JWKSURI       string `json:"jwks_uri"`
}

// ---- admin CRUD ----

func (a *App) listOIDCProvidersAdmin(w http.ResponseWriter, r *http.Request) {
	ps, err := a.db.ListOIDCProviders(r.Context(), false)
	if err != nil {
		a.fail(w, err)
		return
	}
	if ps == nil {
		ps = []*store.OIDCProvider{}
	}
	writeJSON(w, 200, ps)
}

func (a *App) createOIDCProvider(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name          string `json:"name"`
		IssuerURL     string `json:"issuer_url"`
		ClientID      string `json:"client_id"`
		ClientSecret  string `json:"client_secret"`
		Scopes        string `json:"scopes"`
		AutoProvision *bool  `json:"auto_provision"`
		DefaultRole   string `json:"default_role"`
		Enabled       *bool  `json:"enabled"`
	}
	if err := decode(r, &req); err != nil {
		a.fail(w, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.IssuerURL = strings.TrimRight(strings.TrimSpace(req.IssuerURL), "/")
	req.ClientID = strings.TrimSpace(req.ClientID)
	if req.Name == "" || req.IssuerURL == "" || req.ClientID == "" {
		writeErr(w, 400, "name, issuer_url and client_id are required")
		return
	}
	enc := ""
	if req.ClientSecret != "" {
		var err error
		enc, err = a.secrets.Seal([]byte(req.ClientSecret))
		if err != nil {
			a.fail(w, err)
			return
		}
	}
	ap := true
	if req.AutoProvision != nil {
		ap = *req.AutoProvision
	}
	en := true
	if req.Enabled != nil {
		en = *req.Enabled
	}
	if req.DefaultRole == "" {
		req.DefaultRole = "user"
	}
	if req.DefaultRole != "user" && req.DefaultRole != "admin" {
		writeErr(w, 400, "default_role must be user or admin")
		return
	}
	p := &store.OIDCProvider{
		Name: req.Name, IssuerURL: req.IssuerURL, ClientID: req.ClientID, ClientSecretEnc: enc,
		Scopes: strings.TrimSpace(req.Scopes), AutoProvision: ap, DefaultRole: req.DefaultRole, Enabled: en,
	}
	if err := a.db.CreateOIDCProvider(r.Context(), p); err != nil {
		a.fail(w, err)
		return
	}
	writeJSON(w, 201, p)
}

func (a *App) deleteOIDCProvider(w http.ResponseWriter, r *http.Request) {
	if err := a.db.DeleteOIDCProvider(r.Context(), r.PathValue("id")); err != nil {
		a.fail(w, err)
		return
	}
	w.WriteHeader(204)
}

// ---- public sign-in flow ----

func (a *App) listOIDCProvidersPublic(w http.ResponseWriter, r *http.Request) {
	ps, err := a.db.ListOIDCProviders(r.Context(), true)
	if err != nil {
		a.fail(w, err)
		return
	}
	type pub struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	out := make([]pub, 0, len(ps))
	for _, p := range ps {
		out = append(out, pub{ID: p.ID, Name: p.Name})
	}
	writeJSON(w, 200, out)
}

func (a *App) oidcStart(w http.ResponseWriter, r *http.Request) {
	p, err := a.db.OIDCProvider(r.Context(), r.PathValue("id"))
	if err != nil || !p.Enabled {
		writeErr(w, 404, "OIDC provider not found")
		return
	}
	disc, err := fetchOIDCDiscovery(r.Context(), p.IssuerURL)
	if err != nil {
		writeErr(w, 502, "OIDC discovery failed: "+err.Error())
		return
	}
	stateTok := randURLToken(24)
	verifier := randURLToken(32)
	nonce := randURLToken(16)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	callbackURL := fmt.Sprintf("%s://%s/api/v1/auth/oidc/%s/callback", scheme, r.Host, p.ID)

	redirectTo := r.URL.Query().Get("redirect_to")
	// Only allow relative web path or native loopback callback (127.0.0.1 / driverelay://).
	if redirectTo != "" && !strings.HasPrefix(redirectTo, "/") && !strings.HasPrefix(redirectTo, "http://127.0.0.1:") && !strings.HasPrefix(redirectTo, "driverelay://") {
		writeErr(w, 400, "invalid redirect_to")
		return
	}

	a.oidcMu.Lock()
	now := time.Now()
	for k, v := range a.oidcStates {
		if now.After(v.ExpiresAt) {
			delete(a.oidcStates, k)
		}
	}
	a.oidcStates[stateTok] = oidcAuthState{
		ProviderID: p.ID, Verifier: verifier, Nonce: nonce, RedirectTo: redirectTo, CallbackURL: callbackURL,
		ExpiresAt: now.Add(10 * time.Minute),
	}
	a.oidcMu.Unlock()

	// Bind the state to this browser so a callback URL captured from someone
	// else's sign-in cannot log a victim into the attacker's account (login CSRF).
	http.SetCookie(w, &http.Cookie{
		Name: oidcStateCookie, Value: stateTok, Path: "/api/v1/auth/oidc/",
		MaxAge: 600, HttpOnly: true, Secure: scheme == "https", SameSite: http.SameSiteLaxMode,
	})

	authU, err := url.Parse(disc.AuthEndpoint)
	if err != nil {
		writeErr(w, 502, "invalid authorization_endpoint")
		return
	}
	q := authU.Query()
	q.Set("response_type", "code")
	q.Set("client_id", p.ClientID)
	q.Set("redirect_uri", callbackURL)
	q.Set("scope", p.Scopes)
	q.Set("state", stateTok)
	q.Set("nonce", nonce)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	authU.RawQuery = q.Encode()
	http.Redirect(w, r, authU.String(), http.StatusFound)
}

func (a *App) oidcCallback(w http.ResponseWriter, r *http.Request) {
	stateTok := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")
	if errParam := r.URL.Query().Get("error"); errParam != "" {
		writeErr(w, 400, "OIDC sign-in cancelled or failed: "+errParam)
		return
	}
	c, cerr := r.Cookie(oidcStateCookie)
	if cerr != nil || stateTok == "" || subtle.ConstantTimeCompare([]byte(c.Value), []byte(stateTok)) != 1 {
		writeErr(w, 400, "OIDC sign-in must finish in the browser that started it")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: oidcStateCookie, Value: "", Path: "/api/v1/auth/oidc/", MaxAge: -1, HttpOnly: true})
	a.oidcMu.Lock()
	st, ok := a.oidcStates[stateTok]
	delete(a.oidcStates, stateTok)
	a.oidcMu.Unlock()
	if !ok || time.Now().After(st.ExpiresAt) || st.ProviderID != r.PathValue("id") || code == "" {
		writeErr(w, 400, "invalid or expired OIDC state")
		return
	}
	p, err := a.db.OIDCProvider(r.Context(), pID(st))
	if err != nil || !p.Enabled {
		writeErr(w, 404, "OIDC provider not found")
		return
	}
	disc, err := fetchOIDCDiscovery(r.Context(), p.IssuerURL)
	if err != nil {
		writeErr(w, 502, "OIDC discovery failed: "+err.Error())
		return
	}
	secret := ""
	if p.ClientSecretEnc != "" {
		if b, err := a.secrets.Open(p.ClientSecretEnc); err == nil {
			secret = string(b)
		}
	}

	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {st.CallbackURL},
		"client_id":     {p.ClientID},
		"code_verifier": {st.Verifier},
	}
	if secret != "" {
		form.Set("client_secret", secret)
	}
	req, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, disc.TokenEndpoint, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeErr(w, 502, "OIDC token exchange failed: "+err.Error())
		return
	}
	defer resp.Body.Close()
	var tokResp struct {
		IDToken string `json:"id_token"`
		Error   string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokResp); err != nil || tokResp.IDToken == "" {
		writeErr(w, 401, "OIDC token exchange did not return an id_token")
		return
	}

	claims, err := verifyIDToken(r.Context(), tokResp.IDToken, disc, p.ClientID, st.Nonce)
	if err != nil {
		writeErr(w, 401, "OIDC token verification failed: "+err.Error())
		return
	}

	u, err := a.db.UserByOIDCIdentity(r.Context(), p.ID, claims.Sub)
	if err != nil {
		if !p.AutoProvision {
			writeErr(w, 403, "no DriveRelay account is linked to this identity and auto-provisioning is disabled")
			return
		}
		uname := claims.PreferredUsername
		if uname == "" {
			uname = claims.Email
		}
		if uname == "" {
			uname = "oidc-" + claims.Sub
		}
		if len(uname) > 48 {
			uname = uname[:48]
		}
		// Random unusable local password hash for OIDC-provisioned accounts.
		randPass := randURLToken(32)
		hash, _ := bcrypt.GenerateFromPassword([]byte(randPass), bcrypt.DefaultCost)
		u, err = a.db.CreateUser(r.Context(), uname, string(hash), p.DefaultRole)
		if err != nil {
			// If username collided, disambiguate with short suffix.
			u, err = a.db.CreateUser(r.Context(), uname+"-"+store.NewID()[:6], string(hash), p.DefaultRole)
			if err != nil {
				a.fail(w, err)
				return
			}
		}
		_ = a.db.LinkOIDCIdentity(r.Context(), p.ID, claims.Sub, u.ID, claims.Email)
	}
	if u.Disabled {
		writeErr(w, 403, "account disabled")
		return
	}
	_, bearer, err := a.db.CreateToken(r.Context(), u.ID, "oidc:"+p.Name, "login", 30*24*time.Hour)
	if err != nil {
		a.fail(w, err)
		return
	}
	a.emit("auth.oidc_login", "", u.ID, map[string]any{"provider": p.Name, "email": claims.Email})

	if st.RedirectTo != "" && (strings.HasPrefix(st.RedirectTo, "http://127.0.0.1:") || strings.HasPrefix(st.RedirectTo, "driverelay://")) {
		sep := "?"
		if strings.Contains(st.RedirectTo, "?") {
			sep = "&"
		}
		http.Redirect(w, r, st.RedirectTo+sep+"token="+url.QueryEscape(bearer)+"&username="+url.QueryEscape(u.Username), http.StatusFound)
		return
	}
	// Fragment keeps token out of HTTP server/proxy logs.
	http.Redirect(w, r, "/#oidc_token="+url.QueryEscape(bearer), http.StatusFound)
}

func pID(st oidcAuthState) string { return st.ProviderID }

func randURLToken(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func fetchOIDCDiscovery(ctx context.Context, issuer string) (*oidcDiscovery, error) {
	u := strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, u)
	}
	var d oidcDiscovery
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		return nil, err
	}
	if d.AuthEndpoint == "" || d.TokenEndpoint == "" || d.JWKSURI == "" {
		return nil, fmt.Errorf("incomplete OIDC discovery document")
	}
	return &d, nil
}

type idTokenClaims struct {
	Iss               string `json:"iss"`
	Sub               string `json:"sub"`
	Aud               any    `json:"aud"`
	Exp               int64  `json:"exp"`
	Nonce             string `json:"nonce"`
	Email             string `json:"email"`
	PreferredUsername string `json:"preferred_username"`
}

func verifyIDToken(ctx context.Context, rawJWT string, disc *oidcDiscovery, clientID, expectedNonce string) (*idTokenClaims, error) {
	parts := strings.Split(rawJWT, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("malformed JWT")
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, err
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, err
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return nil, err
	}
	var claims idTokenClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, err
	}

	// Verify JWKS cryptographic signature (RS256 / ES256).
	if err := verifyJWTSignature(ctx, disc.JWKSURI, hdr.Alg, hdr.Kid, []byte(parts[0]+"."+parts[1]), sigBytes); err != nil {
		return nil, err
	}
	if strings.TrimRight(claims.Iss, "/") != strings.TrimRight(disc.Issuer, "/") {
		return nil, fmt.Errorf("issuer mismatch")
	}
	if !audContains(claims.Aud, clientID) {
		return nil, fmt.Errorf("audience mismatch")
	}
	if time.Now().Unix() > claims.Exp+30 {
		return nil, fmt.Errorf("id_token expired")
	}
	if expectedNonce != "" && claims.Nonce != expectedNonce {
		return nil, fmt.Errorf("nonce mismatch")
	}
	if claims.Sub == "" {
		return nil, fmt.Errorf("missing subject claim")
	}
	return &claims, nil
}

func audContains(aud any, want string) bool {
	switch v := aud.(type) {
	case string:
		return v == want
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

func verifyJWTSignature(ctx context.Context, jwksURI, alg, kid string, signingInput, sig []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURI, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var jwks struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Crv string `json:"crv"`
			N   string `json:"n"`
			E   string `json:"e"`
			X   string `json:"x"`
			Y   string `json:"y"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil {
		return err
	}
	digest := sha256.Sum256(signingInput)
	for _, k := range jwks.Keys {
		if kid != "" && k.Kid != "" && k.Kid != kid {
			continue
		}
		switch {
		case alg == "RS256" && k.Kty == "RSA":
			nb, err1 := base64.RawURLEncoding.DecodeString(k.N)
			eb, err2 := base64.RawURLEncoding.DecodeString(k.E)
			if err1 != nil || err2 != nil {
				continue
			}
			pub := &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: int(new(big.Int).SetBytes(eb).Int64())}
			if rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig) == nil {
				return nil
			}
		case alg == "ES256" && k.Kty == "EC" && k.Crv == "P-256":
			xb, err1 := base64.RawURLEncoding.DecodeString(k.X)
			yb, err2 := base64.RawURLEncoding.DecodeString(k.Y)
			if err1 != nil || err2 != nil || len(sig) != 64 {
				continue
			}
			pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(xb), Y: new(big.Int).SetBytes(yb)}
			rVal := new(big.Int).SetBytes(sig[:32])
			sVal := new(big.Int).SetBytes(sig[32:])
			if ecdsa.Verify(pub, digest[:], rVal, sVal) {
				return nil
			}
		}
	}
	return fmt.Errorf("no matching JWKS key verified %s signature", alg)
}
