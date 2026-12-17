package app

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// fakeIdP serves OpenID discovery, a JWKS and a token endpoint.
type fakeIdP struct {
	srv       *httptest.Server
	key       *rsa.PrivateKey
	kid       string
	jwksHits  atomic.Int32
	gotForm   map[string]string
	tokenResp string
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIdP{key: k, kid: "k1"}
	mux := http.NewServeMux()
	f.srv = httptest.NewServer(mux)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": f.srv.URL, "authorization_endpoint": f.srv.URL + "/auth",
			"token_endpoint": f.srv.URL + "/token", "jwks_uri": f.srv.URL + "/jwks"})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		f.jwksHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"keys": []map[string]string{{
			"kty": "RSA", "kid": f.kid,
			"n": base64.RawURLEncoding.EncodeToString(f.key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(f.key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.gotForm = map[string]string{}
		for k := range r.PostForm {
			f.gotForm[k] = r.PostForm.Get(k)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"id_token": f.tokenResp})
	})
	t.Cleanup(func() {
		f.srv.Close()
		providerMu.Lock()
		delete(providerCache, f.srv.URL)
		providerMu.Unlock()
	})
	return f
}

func (f *fakeIdP) sign(t *testing.T, claims jwt.MapClaims, mutate func(*jwt.Token)) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = f.kid
	if mutate != nil {
		mutate(tok)
	}
	s, err := tok.SignedString(f.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func goodClaims(iss string) jwt.MapClaims {
	return jwt.MapClaims{"iss": iss, "aud": "client-1", "sub": "zoho-123", "email": "asha.rao@kairvo.in",
		"email_verified": true, "nonce": "n-1", "iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix()}
}

func TestVerifyIDToken(t *testing.T) {
	f := newFakeIdP(t)
	cfg := &SSOConfig{Issuer: f.srv.URL, ClientID: "client-1"}
	ctx := context.Background()

	got, err := verifyIDToken(ctx, cfg, f.sign(t, goodClaims(f.srv.URL), nil), "n-1")
	if err != nil {
		t.Fatalf("valid token refused: %v", err)
	}
	if got.Subject != "zoho-123" || got.Email != "asha.rao@kairvo.in" || got.EmailVerified == nil || !*got.EmailVerified {
		t.Fatalf("claims = %+v", got)
	}

	bad := map[string]func(jwt.MapClaims){
		"wrong audience": func(c jwt.MapClaims) { c["aud"] = "someone-else" },
		"wrong issuer":   func(c jwt.MapClaims) { c["iss"] = "https://evil.example" },
		"expired":        func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-10 * time.Minute).Unix() },
		"no expiry":      func(c jwt.MapClaims) { delete(c, "exp") },
		"wrong nonce":    func(c jwt.MapClaims) { c["nonce"] = "other" },
		"no subject":     func(c jwt.MapClaims) { delete(c, "sub") },
	}
	for name, change := range bad {
		c := goodClaims(f.srv.URL)
		change(c)
		if _, err := verifyIDToken(ctx, cfg, f.sign(t, c, nil), "n-1"); err == nil {
			t.Errorf("%s: token accepted", name)
		}
	}

	// A token signed by another key is refused.
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	forged := jwt.NewWithClaims(jwt.SigningMethodRS256, goodClaims(f.srv.URL))
	forged.Header["kid"] = f.kid
	s, _ := forged.SignedString(other)
	if _, err := verifyIDToken(ctx, cfg, s, "n-1"); err == nil {
		t.Error("forged signature accepted")
	}

	// HS256 signed with the public modulus (algorithm confusion) is refused.
	hs := jwt.NewWithClaims(jwt.SigningMethodHS256, goodClaims(f.srv.URL))
	hs.Header["kid"] = f.kid
	hss, _ := hs.SignedString(f.key.N.Bytes())
	if _, err := verifyIDToken(ctx, cfg, hss, "n-1"); err == nil {
		t.Error("HS256 token accepted")
	}
}

func TestVerifyIDTokenRefetchesKeysOnRotation(t *testing.T) {
	f := newFakeIdP(t)
	cfg := &SSOConfig{Issuer: f.srv.URL, ClientID: "client-1"}
	ctx := context.Background()
	if _, err := verifyIDToken(ctx, cfg, f.sign(t, goodClaims(f.srv.URL), nil), "n-1"); err != nil {
		t.Fatal(err)
	}
	k2, _ := rsa.GenerateKey(rand.Reader, 2048)
	f.key, f.kid = k2, "k2"
	if _, err := verifyIDToken(ctx, cfg, f.sign(t, goodClaims(f.srv.URL), nil), "n-1"); err != nil {
		t.Fatalf("rotated key refused: %v", err)
	}
	if f.jwksHits.Load() != 2 {
		t.Fatalf("JWKS fetched %d times, want 2", f.jwksHits.Load())
	}
}

func TestExchangeCodeSendsVerifierAndSecret(t *testing.T) {
	f := newFakeIdP(t)
	a := &App{Cfg: Config{PublicURL: "https://desk.example/", SecretKey: "test-secret"}}
	sealed, err := a.sealSecret("s3cret")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &SSOConfig{Issuer: f.srv.URL, ClientID: "client-1", ClientSecretSealed: sealed}
	f.tokenResp = "the-id-token"
	got, err := a.exchangeCode(context.Background(), cfg, "code-1", "verifier-1")
	if err != nil || got != "the-id-token" {
		t.Fatalf("exchange = %q, %v", got, err)
	}
	want := map[string]string{"grant_type": "authorization_code", "code": "code-1", "code_verifier": "verifier-1",
		"client_id": "client-1", "client_secret": "s3cret", "redirect_uri": "https://desk.example/login"}
	for k, v := range want {
		if f.gotForm[k] != v {
			t.Errorf("token request %s = %q, want %q", k, f.gotForm[k], v)
		}
	}
}

func TestSealedSecret(t *testing.T) {
	a := &App{Cfg: Config{SecretKey: "one"}}
	sealed, err := a.sealSecret("client-secret")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, "client-secret") {
		t.Fatal("secret stored in clear")
	}
	if got, err := a.openSecret(sealed); err != nil || got != "client-secret" {
		t.Fatalf("open = %q, %v", got, err)
	}
	other := &App{Cfg: Config{SecretKey: "two"}}
	if _, err := other.openSecret(sealed); err == nil {
		t.Fatal("opened with the wrong key")
	}
	raw, _ := base64.StdEncoding.DecodeString(sealed)
	raw[len(raw)-1] ^= 1
	if _, err := a.openSecret(base64.StdEncoding.EncodeToString(raw)); err == nil {
		t.Fatal("tampered secret opened")
	}
}

func TestEmailDomain(t *testing.T) {
	for in, want := range map[string]string{" Asha.Rao@Kairvo.IN ": "kairvo.in", "no-at-sign": "", "": ""} {
		if got := emailDomain(in); got != want {
			t.Errorf("emailDomain(%q) = %q, want %q", in, got, want)
		}
	}
}
