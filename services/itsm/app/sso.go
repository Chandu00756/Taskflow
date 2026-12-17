package app

// Single sign-on with an OpenID Connect provider (built for Zoho Directory).
//
// Each organization may configure one provider. People link their provider
// account once from their profile, after a normal sign-in; from then on
// "Sign in with <provider>" signs them in. Nobody is created on first sign-in,
// and an account deactivated in TaskFlow cannot sign in this way either.
// Accounts that must use a passkey still need it after the provider step,
// exactly as after a password.

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// SSOConfig is an organization's OpenID Connect provider.
type SSOConfig struct {
	OrgID              string    `gorm:"primaryKey;type:uuid" json:"-"`
	Enabled            bool      `json:"enabled"`
	ProviderName       string    `json:"provider_name"`
	Issuer             string    `json:"issuer"`
	ClientID           string    `json:"client_id"`
	ClientSecretSealed string    `gorm:"type:text" json:"-"`
	AllowedDomain      string    `json:"allowed_domain"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// SSOIdentity links a provider account (issuer + subject) to a TaskFlow user.
type SSOIdentity struct {
	Base
	UserID     string     `gorm:"type:uuid;index;not null" json:"user_id"`
	Issuer     string     `gorm:"uniqueIndex:idx_sso_identity;not null" json:"issuer"`
	Subject    string     `gorm:"uniqueIndex:idx_sso_identity;not null" json:"-"`
	Email      string     `json:"email"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

// SSOState is one sign-in or link attempt, from the redirect to the callback.
type SSOState struct {
	ID        string     `gorm:"primaryKey" json:"-"` // sha256 of the state value
	OrgID     string     `gorm:"type:uuid;not null"`
	UserID    *string    `gorm:"type:uuid"` // set when linking
	Purpose   string     `gorm:"not null"`  // login | link
	Nonce     string     `gorm:"not null"`
	Verifier  string     `gorm:"not null"`
	ExpiresAt time.Time  `gorm:"index"`
	UsedAt    *time.Time `json:"-"`
}

const ssoStateTTL = 10 * time.Minute

// SSOModels are migrated with the security models.
func SSOModels() []interface{} { return []interface{}{&SSOConfig{}, &SSOIdentity{}, &SSOState{}} }

// ssoHTTP is the client for provider calls; tests replace it.
var ssoHTTP = &http.Client{Timeout: 10 * time.Second}

// ---------------------------------------------------------------- provider

type oidcMeta struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

type cachedProvider struct {
	meta    oidcMeta
	keys    map[string]*rsa.PublicKey
	fetched time.Time
}

var (
	providerMu    sync.Mutex
	providerCache = map[string]*cachedProvider{}
)

func getJSON(ctx context.Context, u string, out interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := ssoHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %d", u, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

// provider returns the issuer's metadata and signing keys, cached for an hour.
// refresh forces a new fetch (a token signed with an unknown key).
func provider(ctx context.Context, issuer string, refresh bool) (*cachedProvider, error) {
	providerMu.Lock()
	p := providerCache[issuer]
	providerMu.Unlock()
	if p != nil && !refresh && time.Since(p.fetched) < time.Hour {
		return p, nil
	}
	var meta oidcMeta
	if err := getJSON(ctx, strings.TrimRight(issuer, "/")+"/.well-known/openid-configuration", &meta); err != nil {
		return nil, err
	}
	if strings.TrimRight(meta.Issuer, "/") != strings.TrimRight(issuer, "/") {
		return nil, fmt.Errorf("provider reports issuer %q, expected %q", meta.Issuer, issuer)
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := getJSON(ctx, meta.JWKSURI, &set); err != nil {
		return nil, err
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	if len(keys) == 0 {
		return nil, errors.New("provider publishes no RSA signing keys")
	}
	p = &cachedProvider{meta: meta, keys: keys, fetched: time.Now()}
	providerMu.Lock()
	providerCache[issuer] = p
	providerMu.Unlock()
	return p, nil
}

type idClaims struct {
	Subject       string
	Email         string
	EmailVerified *bool
	Nonce         string
}

// verifyIDToken checks signature (RS256), issuer, audience, expiry and nonce.
func verifyIDToken(ctx context.Context, cfg *SSOConfig, raw, nonce string) (*idClaims, error) {
	parse := func(p *cachedProvider) (jwt.MapClaims, error) {
		claims := jwt.MapClaims{}
		_, err := jwt.ParseWithClaims(raw, claims, func(t *jwt.Token) (interface{}, error) {
			kid, _ := t.Header["kid"].(string)
			if k, ok := p.keys[kid]; ok {
				return k, nil
			}
			if kid == "" && len(p.keys) == 1 {
				for _, k := range p.keys {
					return k, nil
				}
			}
			return nil, errUnknownKey
		}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(p.meta.Issuer), jwt.WithAudience(cfg.ClientID),
			jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithLeeway(time.Minute))
		return claims, err
	}
	p, err := provider(ctx, cfg.Issuer, false)
	if err != nil {
		return nil, err
	}
	claims, err := parse(p)
	if errors.Is(err, errUnknownKey) {
		if p, err = provider(ctx, cfg.Issuer, true); err != nil {
			return nil, err
		}
		claims, err = parse(p)
	}
	if err != nil {
		return nil, err
	}
	out := &idClaims{}
	out.Subject, _ = claims["sub"].(string)
	out.Email, _ = claims["email"].(string)
	out.Nonce, _ = claims["nonce"].(string)
	if v, ok := claims["email_verified"]; ok {
		b := v == true || v == "true"
		out.EmailVerified = &b
	}
	if out.Subject == "" {
		return nil, errors.New("token has no subject")
	}
	if out.Nonce != nonce {
		return nil, errors.New("token nonce does not match")
	}
	return out, nil
}

var errUnknownKey = errors.New("token signed with an unknown key")

// ---------------------------------------------------------------- helpers

func (a *App) ssoKey() []byte {
	sum := sha256.Sum256([]byte("taskflow-sso-secret:" + a.Cfg.SecretKey))
	return sum[:]
}

func (a *App) sealSecret(plain string) (string, error) {
	block, err := aes.NewCipher(a.ssoKey())
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plain), nil)), nil
}

func (a *App) openSecret(sealed string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(a.ssoKey())
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("sealed secret too short")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	return string(plain), err
}

func randomURLToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (a *App) ssoRedirectURI() string { return strings.TrimRight(a.Cfg.PublicURL, "/") + "/login" }

func emailDomain(email string) string {
	_, d, ok := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	if !ok {
		return ""
	}
	return d
}

func ssoConfigFor(db *gorm.DB, orgID string) (*SSOConfig, bool) {
	var cfg SSOConfig
	if db.Where("org_id = ?", orgID).Take(&cfg).Error != nil {
		return nil, false
	}
	return &cfg, true
}

func ssoConfigByDomain(db *gorm.DB, domain string) (*SSOConfig, bool) {
	if domain == "" {
		return nil, false
	}
	var cfg SSOConfig
	if db.Where("enabled AND LOWER(allowed_domain) = ?", domain).Take(&cfg).Error != nil {
		return nil, false
	}
	return &cfg, true
}

var errSSOUnavailable = &APIError{Status: http.StatusServiceUnavailable, Message: "single sign-on is not available right now. Sign in with your password."}

// beginSSO stores a state and returns the provider URL to send the browser to.
func (a *App) beginSSO(c *Ctx, cfg *SSOConfig, purpose string, userID *string, loginHint string) (string, error) {
	p, err := provider(c.R.Context(), cfg.Issuer, false)
	if err != nil {
		return "", errSSOUnavailable
	}
	state, nonce, verifier := randomURLToken(32), randomURLToken(16), randomURLToken(32)
	c.DB().Where("expires_at < ?", now()).Delete(&SSOState{})
	if err := c.DB().Create(&SSOState{ID: hashToken(state), OrgID: cfg.OrgID, UserID: userID, Purpose: purpose,
		Nonce: nonce, Verifier: verifier, ExpiresAt: now().Add(ssoStateTTL)}).Error; err != nil {
		return "", err
	}
	challenge := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {cfg.ClientID},
		"redirect_uri":          {a.ssoRedirectURI()},
		"scope":                 {"openid email profile"},
		"state":                 {state},
		"nonce":                 {nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
		// No "prompt": Zoho answers prompt=select_account with HTTP 400.
	}
	if loginHint != "" {
		q.Set("login_hint", loginHint)
	}
	sep := "?"
	if strings.Contains(p.meta.AuthorizationEndpoint, "?") {
		sep = "&"
	}
	return p.meta.AuthorizationEndpoint + sep + q.Encode(), nil
}

// exchangeCode trades the authorization code for an ID token.
func (a *App) exchangeCode(ctx context.Context, cfg *SSOConfig, code, verifier string) (string, error) {
	p, err := provider(ctx, cfg.Issuer, false)
	if err != nil {
		return "", err
	}
	secret, err := a.openSecret(cfg.ClientSecretSealed)
	if err != nil {
		return "", errors.New("client secret cannot be read; save it again in settings")
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {a.ssoRedirectURI()},
		"client_id":     {cfg.ClientID},
		"client_secret": {secret},
		"code_verifier": {verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.meta.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := ssoHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		IDToken string `json:"id_token"`
		Error   string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK || out.IDToken == "" {
		return "", fmt.Errorf("token endpoint: %d %s", resp.StatusCode, out.Error)
	}
	return out.IDToken, nil
}

// ---------------------------------------------------------------- handlers

// GET /auth/sso/discover?email= — is single sign-on offered for this email's domain?
func (a *App) ssoDiscover(c *Ctx) error {
	cfg, ok := ssoConfigByDomain(c.DB(), emailDomain(c.Query("email")))
	if !ok {
		return c.JSON(http.StatusOK, map[string]interface{}{"enabled": false})
	}
	return c.JSON(http.StatusOK, map[string]interface{}{"enabled": true, "provider_name": cfg.ProviderName})
}

// POST /auth/sso/start {email} — begin a sign-in.
func (a *App) ssoStart(c *Ctx) error {
	var in struct {
		Email string `json:"email"`
	}
	if err := c.Bind(&in); err != nil {
		return err
	}
	cfg, ok := ssoConfigByDomain(c.DB(), emailDomain(in.Email))
	if !ok {
		return errValidation(map[string]string{"email": "single sign-on is not set up for this email address"})
	}
	u, err := a.beginSSO(c, cfg, "login", nil, strings.TrimSpace(in.Email))
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]string{"authorize_url": u})
}

var errSSOFailed = &APIError{Status: http.StatusUnauthorized, Message: "single sign-on did not complete. Try again, or sign in with your password."}

// POST /auth/sso/callback {state, code} — finish a sign-in or a link.
func (a *App) ssoCallback(c *Ctx) error {
	var in struct {
		State string `json:"state"`
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	if err := c.Bind(&in); err != nil {
		return err
	}
	if in.State == "" {
		return errSSOFailed
	}
	var st SSOState
	if c.DB().Where("id = ?", hashToken(in.State)).Take(&st).Error != nil || st.UsedAt != nil || st.ExpiresAt.Before(now()) {
		return &APIError{Status: http.StatusUnauthorized, Message: "this sign-in link has expired. Start again."}
	}
	used := now()
	if res := c.DB().Model(&SSOState{}).Where("id = ? AND used_at IS NULL", st.ID).Update("used_at", used); res.RowsAffected != 1 {
		return errSSOFailed
	}
	if in.Error != "" || in.Code == "" {
		return errSSOFailed
	}
	cfg, ok := ssoConfigFor(c.DB(), st.OrgID)
	if !ok || !cfg.Enabled {
		return errSSOFailed
	}
	raw, err := a.exchangeCode(c.R.Context(), cfg, in.Code, st.Verifier)
	if err != nil {
		return errSSOFailed
	}
	claims, err := verifyIDToken(c.R.Context(), cfg, raw, st.Nonce)
	if err != nil {
		return errSSOFailed
	}
	if claims.EmailVerified != nil && !*claims.EmailVerified {
		return errForbidden("your " + cfg.ProviderName + " email address is not verified")
	}
	if cfg.AllowedDomain != "" && emailDomain(claims.Email) != strings.ToLower(cfg.AllowedDomain) {
		return errForbidden("use your " + cfg.AllowedDomain + " account to sign in")
	}
	if st.Purpose == "link" && st.UserID != nil {
		return a.ssoFinishLink(c, cfg, *st.UserID, claims)
	}
	return a.ssoFinishLogin(c, cfg, claims)
}

func (a *App) ssoFinishLink(c *Ctx, cfg *SSOConfig, userID string, claims *idClaims) error {
	var other SSOIdentity
	if c.DB().Where("issuer = ? AND subject = ?", cfg.Issuer, claims.Subject).Take(&other).Error == nil && other.UserID != userID {
		return errForbidden("that " + cfg.ProviderName + " account is already linked to another TaskFlow account")
	}
	err := c.DB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("user_id = ? AND issuer = ?", userID, cfg.Issuer).Delete(&SSOIdentity{}).Error; err != nil {
			return err
		}
		return tx.Create(&SSOIdentity{Base: Base{ID: uuid.NewString(), OrgID: cfg.OrgID}, UserID: userID,
			Issuer: cfg.Issuer, Subject: claims.Subject, Email: strings.ToLower(claims.Email)}).Error
	})
	if err != nil {
		return err
	}
	if r, ok := findAccount(c.DB(), "id = ?", userID); ok {
		a.securityAudit(c, r, "sso_linked", "linked the "+cfg.ProviderName+" account "+claims.Email)
		a.securityMail(c, r, cfg.ProviderName+" sign-in linked to your TaskFlow account", "Single sign-on linked",
			"You can now sign in to TaskFlow with your "+cfg.ProviderName+" account "+claims.Email+". If this was not you, unlink it from your profile and change your password.")
	}
	return c.JSON(http.StatusOK, map[string]interface{}{"linked": true, "email": claims.Email, "provider_name": cfg.ProviderName})
}

func (a *App) ssoFinishLogin(c *Ctx, cfg *SSOConfig, claims *idClaims) error {
	var ident SSOIdentity
	if c.DB().Where("issuer = ? AND subject = ?", cfg.Issuer, claims.Subject).Take(&ident).Error != nil {
		linked, ok := a.ssoAutoLink(c, cfg, claims)
		if !ok {
			return errForbidden("This " + cfg.ProviderName + " account is not linked to TaskFlow yet. Sign in with your password once, then link it from your profile.")
		}
		ident = *linked
	}
	r, ok := findAccount(c.DB(), "id = ?", ident.UserID)
	if !ok || r.OrgID == nil || *r.OrgID != cfg.OrgID {
		return errSSOFailed
	}
	if !r.IsActive {
		return errForbidden("This account has been deactivated. Contact your administrator.")
	}
	if orgSuspended(c.DB(), cfg.OrgID) {
		return errForbidden("Your organization has been suspended. Contact support.")
	}
	if r.Pending {
		return errForbidden("Please verify your email address before signing in.")
	}
	used := now()
	c.DB().Model(&SSOIdentity{}).Where("id = ?", ident.ID).Updates(map[string]interface{}{"last_used_at": &used, "email": strings.ToLower(claims.Email)})
	c.DB().Table("users").Where("id = ?", r.ID).Updates(map[string]interface{}{"failed_login_attempts": 0, "locked_until": nil})
	a.securityAudit(c, r, "sso_login", "signed in with "+cfg.ProviderName+" ("+claims.Email+")")
	return a.afterFirstFactor(c, r.ID, r.Role)
}

// ssoAutoLink links a provider account on its first sign-in when its verified
// email is on the organization's own domain and is exactly the email of an
// active TaskFlow account there (joiners are created with their work email).
func (a *App) ssoAutoLink(c *Ctx, cfg *SSOConfig, claims *idClaims) (*SSOIdentity, bool) {
	email := strings.ToLower(strings.TrimSpace(claims.Email))
	if claims.EmailVerified == nil || !*claims.EmailVerified || cfg.AllowedDomain == "" || emailDomain(email) != strings.ToLower(cfg.AllowedDomain) {
		return nil, false
	}
	var userID string
	c.DB().Table("users").Select("id").Where("LOWER(email) = ? AND org_id = ? AND is_active", email, cfg.OrgID).Scan(&userID)
	if userID == "" {
		return nil, false
	}
	var n int64
	c.DB().Model(&SSOIdentity{}).Where("user_id = ? AND issuer = ?", userID, cfg.Issuer).Count(&n)
	if n > 0 {
		return nil, false // linked to a different provider account
	}
	ident := SSOIdentity{Base: Base{OrgID: cfg.OrgID}, UserID: userID, Issuer: cfg.Issuer, Subject: claims.Subject, Email: email}
	if c.DB().Create(&ident).Error != nil {
		return nil, false
	}
	if r, ok := findAccount(c.DB(), "id = ?", userID); ok {
		a.securityAudit(c, r, "sso_linked", "linked "+cfg.ProviderName+" account "+email+" on first sign-in")
	}
	return &ident, true
}

// GET /sso/link — the caller's link status.
func (a *App) ssoLinkStatus(c *Ctx) error {
	cfg, ok := ssoConfigFor(c.DB(), c.P.OrgID)
	out := map[string]interface{}{"available": ok && cfg.Enabled, "linked": false}
	if !ok {
		return c.JSON(http.StatusOK, out)
	}
	out["provider_name"] = cfg.ProviderName
	var ident SSOIdentity
	if c.DB().Where("user_id = ? AND issuer = ?", c.P.UserID, cfg.Issuer).Take(&ident).Error == nil {
		out["linked"], out["email"], out["last_used_at"] = true, ident.Email, ident.LastUsedAt
	}
	return c.JSON(http.StatusOK, out)
}

// POST /sso/link/start — begin linking the caller's provider account.
func (a *App) ssoLinkStart(c *Ctx) error {
	cfg, ok := ssoConfigFor(c.DB(), c.P.OrgID)
	if !ok || !cfg.Enabled {
		return errValidation(map[string]string{"sso": "single sign-on is not set up for your organization"})
	}
	uid := c.P.UserID
	u, err := a.beginSSO(c, cfg, "link", &uid, "")
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]string{"authorize_url": u})
}

// DELETE /sso/link — unlink the caller's provider account.
func (a *App) ssoUnlink(c *Ctx) error {
	c.DB().Where("user_id = ?", c.P.UserID).Delete(&SSOIdentity{})
	if r, ok := findAccount(c.DB(), "id = ?", c.P.UserID); ok {
		a.securityAudit(c, r, "sso_unlinked", "unlinked single sign-on")
	}
	return c.JSON(http.StatusOK, map[string]bool{"linked": false})
}

type ssoConfigDTO struct {
	SSOConfig
	HasSecret   bool   `json:"has_secret"`
	RedirectURI string `json:"redirect_uri"`
}

// GET /sso/config — the organization's provider (no secret).
func (a *App) getSSOConfig(c *Ctx) error {
	cfg, ok := ssoConfigFor(c.DB(), c.P.OrgID)
	if !ok {
		cfg = &SSOConfig{ProviderName: "Zoho", Issuer: "https://accounts.zoho.in"}
	}
	return c.JSON(http.StatusOK, ssoConfigDTO{SSOConfig: *cfg, HasSecret: cfg.ClientSecretSealed != "", RedirectURI: a.ssoRedirectURI()})
}

// PUT /sso/config {enabled, provider_name, issuer, client_id, client_secret?, allowed_domain}
func (a *App) updateSSOConfig(c *Ctx) error {
	var in struct {
		Enabled       bool    `json:"enabled"`
		ProviderName  string  `json:"provider_name"`
		Issuer        string  `json:"issuer"`
		ClientID      string  `json:"client_id"`
		ClientSecret  *string `json:"client_secret"`
		AllowedDomain string  `json:"allowed_domain"`
	}
	if err := c.Bind(&in); err != nil {
		return err
	}
	cfg, ok := ssoConfigFor(c.DB(), c.P.OrgID)
	if !ok {
		cfg = &SSOConfig{OrgID: c.P.OrgID}
	}
	cfg.Enabled = in.Enabled
	cfg.ProviderName = strings.TrimSpace(in.ProviderName)
	cfg.Issuer = strings.TrimRight(strings.TrimSpace(in.Issuer), "/")
	cfg.ClientID = strings.TrimSpace(in.ClientID)
	cfg.AllowedDomain = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(in.AllowedDomain), "@"))
	if in.ClientSecret != nil && strings.TrimSpace(*in.ClientSecret) != "" {
		sealed, err := a.sealSecret(strings.TrimSpace(*in.ClientSecret))
		if err != nil {
			return err
		}
		cfg.ClientSecretSealed = sealed
	}
	errs := map[string]string{}
	if cfg.ProviderName == "" {
		cfg.ProviderName = "Zoho"
	}
	if iu, err := url.Parse(cfg.Issuer); err != nil || iu.Scheme != "https" || iu.Host == "" {
		errs["issuer"] = "must be an https address, for example https://accounts.zoho.in"
	}
	if cfg.Enabled {
		if cfg.ClientID == "" {
			errs["client_id"] = "is required"
		}
		if cfg.ClientSecretSealed == "" {
			errs["client_secret"] = "is required"
		}
		if cfg.AllowedDomain == "" || !strings.Contains(cfg.AllowedDomain, ".") {
			errs["allowed_domain"] = "is required, for example kairvo.in"
		}
	}
	if cfg.AllowedDomain != "" {
		var taken int64
		c.DB().Model(&SSOConfig{}).Where("enabled AND LOWER(allowed_domain) = ? AND org_id <> ?", cfg.AllowedDomain, c.P.OrgID).Count(&taken)
		if taken > 0 && cfg.Enabled {
			errs["allowed_domain"] = "is already used by another organization"
		}
	}
	if len(errs) > 0 {
		return errValidation(errs)
	}
	if cfg.Enabled {
		if _, err := provider(c.R.Context(), cfg.Issuer, true); err != nil {
			return errValidation(map[string]string{"issuer": "cannot read the provider's OpenID configuration: " + err.Error()})
		}
	}
	cfg.UpdatedAt = now()
	if err := c.DB().Save(cfg).Error; err != nil {
		return err
	}
	c.audit("sso.updated", "settings", c.P.OrgID, fmt.Sprintf("Single sign-on %s (%s, %s)",
		map[bool]string{true: "on", false: "off"}[cfg.Enabled], cfg.ProviderName, cfg.AllowedDomain), nil)
	return c.JSON(http.StatusOK, ssoConfigDTO{SSOConfig: *cfg, HasSecret: cfg.ClientSecretSealed != "", RedirectURI: a.ssoRedirectURI()})
}
