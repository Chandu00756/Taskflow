package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorkEmailFor(t *testing.T) {
	cases := []struct{ first, last, want string }{
		{"Asha", "Rao", "asha.rao@kairvo.in"},
		{"  Ravi Teja ", "Medoju", "raviteja.medoju@kairvo.in"},
		{"José", "Núñez-García", "jose.nunezgarcia@kairvo.in"},
		{"Shekar", "", "shekar@kairvo.in"},
		{"!!", "Rao", ""},
	}
	for _, c := range cases {
		if got := workEmailFor(c.first, c.last, "kairvo.in"); got != c.want {
			t.Errorf("workEmailFor(%q, %q) = %q, want %q", c.first, c.last, got, c.want)
		}
	}
}

func TestUserChoiceRoundTrip(t *testing.T) {
	v := userChoice("Chandu Chitikam", "chandu.chitikam@kairvo.in")
	if name, email := parseUserChoice(v); name != "Chandu Chitikam" || email != "chandu.chitikam@kairvo.in" {
		t.Fatalf("parseUserChoice(%q) = %q, %q", v, name, email)
	}
	if _, email := parseUserChoice("Priya@Kairvo.in"); email != "priya@kairvo.in" {
		t.Fatalf("bare email not read: %q", email)
	}
	if name, email := parseUserChoice("Just a name"); name != "Just a name" || email != "" {
		t.Fatalf("plain text misread: %q %q", name, email)
	}
}

func TestZohoOneTimePasswordRules(t *testing.T) {
	for i := 0; i < 200; i++ {
		pw := zohoOneTimePassword()
		if len(pw) < 12 || !strings.ContainsAny(pw, "ABCDEFGHJKLMNPQRSTUVWXYZ") || !strings.ContainsAny(pw, "abcdefghijkmnopqrstuvwxyz") ||
			!strings.ContainsAny(pw, "23456789") || !strings.ContainsAny(pw, "!@#$%*") {
			t.Fatalf("weak one-time password %q", pw)
		}
	}
}

func TestOnboardingSendAt(t *testing.T) {
	ist, _ := time.LoadLocation("Asia/Kolkata")
	nowT := time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC)
	e := OnboardingEmail{Anchor: "start_date", OffsetDays: -3, SendHour: 9}
	at, ok := onboardingSendAt(e, nil, "2027-01-04", ist, nowT)
	want := time.Date(2027, 1, 1, 9, 0, 0, 0, ist).UTC()
	if !ok || !at.Equal(want) {
		t.Fatalf("3 days before start at 09:00 IST: got %v ok=%v, want %v", at, ok, want)
	}
	// A time already past goes out now.
	at, _ = onboardingSendAt(e, nil, "2026-12-21", ist, nowT)
	if !at.Equal(nowT) {
		t.Fatalf("past send time should be now, got %v", at)
	}
	ev := nowT.Add(-time.Hour)
	at, ok = onboardingSendAt(OnboardingEmail{Anchor: "account_ready"}, &ev, "", ist, nowT)
	if !ok || !at.Equal(nowT) {
		t.Fatalf("account_ready with offset 0 should be now, got %v", at)
	}
	if _, ok := onboardingSendAt(OnboardingEmail{Anchor: "account_ready"}, nil, "", ist, nowT); ok {
		t.Fatal("account_ready without the event must not schedule")
	}
	if _, ok := onboardingSendAt(e, nil, "not a date", ist, nowT); ok {
		t.Fatal("bad date must not schedule")
	}
}

func TestCheckAutomationForm(t *testing.T) {
	if errs := checkAutomationForm("zoho_joiner", true, joinerFields); len(errs) != 0 {
		t.Fatalf("standard joiner form refused: %v", errs)
	}
	if errs := checkAutomationForm("zoho_leaver", true, leaverFields); len(errs) != 0 {
		t.Fatalf("standard leaver form refused: %v", errs)
	}
	errs := checkAutomationForm("zoho_joiner", false, joinerFields[:3])
	if errs["approval_required"] == "" || !strings.Contains(errs["fields"], "manager") {
		t.Fatalf("missing approval and fields not reported: %v", errs)
	}
	bad := append([]CatalogField{}, joinerFields...)
	bad[6].Source = "" // manager typed by hand instead of picked from Zoho
	if errs := checkAutomationForm("zoho_joiner", true, bad); !strings.Contains(errs["fields"], "manager") {
		t.Fatalf("manager without Zoho source not reported: %v", errs)
	}
	if errs := checkAutomationForm("", false, nil); len(errs) != 0 {
		t.Fatalf("plain items need nothing: %v", errs)
	}
}

func TestDefaultOnboardingEmails(t *testing.T) {
	known := map[string]bool{}
	for _, p := range onboardingPlaceholders {
		known[p] = true
	}
	creds := 0
	for _, e := range defaultOnboardingEmails() {
		if e.Credentials {
			creds++
			if e.Flow != "joiner" || e.Anchor != "account_ready" || e.Recipient != "personal" {
				t.Errorf("sign-in details email misplaced: %+v", e)
			}
		}
		if !oneOf(e.Anchor, onboardingAnchors...) || !oneOf(e.Recipient, onboardingRecipients...) || !oneOf(e.Flow, "joiner", "leaver") {
			t.Errorf("%s: bad anchor, recipient or flow", e.Name)
		}
		for _, text := range []string{e.Subject, e.Title, e.Body} {
			for _, m := range placeholderRe.FindAllStringSubmatch(text, -1) {
				if !known[m[1]] {
					t.Errorf("%s uses unknown placeholder {{%s}}", e.Name, m[1])
				}
			}
			if strings.Contains(text, "Kairvo") {
				t.Errorf("%s names one customer; defaults must use {{org_name}}", e.Name)
			}
		}
	}
	if creds != 1 {
		t.Fatalf("want exactly one sign-in details email, got %d", creds)
	}
}

func TestJobFieldsList(t *testing.T) {
	f := jobFields{"groups": []interface{}{"app-github", " app-taskflow ", ""}, "csv": "a, b ,", "ok": true}
	if got := f.list("groups"); strings.Join(got, "|") != "app-github|app-taskflow" {
		t.Fatalf("list from array: %v", got)
	}
	if got := f.list("csv"); strings.Join(got, "|") != "a|b" {
		t.Fatalf("list from text: %v", got)
	}
	if !f.bool("ok") || f.bool("missing") || f.str("missing") != "" {
		t.Fatal("bool/str helpers wrong")
	}
}

func TestCreatedUserID(t *testing.T) {
	one := map[string]json.RawMessage{"users": json.RawMessage(`{"user_id": 6010001, "primary_email": "a@b.in"}`)}
	many := map[string]json.RawMessage{"users": json.RawMessage(`[{"user_id": "6010002"}]`)}
	if createdUserID(one) != "6010001" || createdUserID(many) != "6010002" || createdUserID(map[string]json.RawMessage{}) != "" {
		t.Fatal("created user id not read from both answer shapes")
	}
}

// fakeZoho serves the token, Directory and Mail endpoints the client uses.
func fakeZoho(t *testing.T) (*httptest.Server, *int32) {
	var tokenCalls int32
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/v2/token", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&tokenCalls, 1)
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "refresh-1" || r.Form.Get("client_secret") != "secret-1" {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":"invalid_code"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"access-1","expires_in":3600}`))
	})
	mux.HandleFunc("/directory/api/v2/orgs/600/users", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Zoho-oauthtoken access-1" {
			w.WriteHeader(401)
			return
		}
		if r.URL.Query().Get("page") == "2" {
			_, _ = w.Write([]byte(`{"users":[{"user_id":3,"primary_email":"C@kairvo.in","display_name":"C"}],"has_more":false}`))
			return
		}
		_, _ = w.Write([]byte(`{"users":[{"user_id":1,"primary_email":"a@kairvo.in","display_name":"A"},{"user_id":2,"emails":[{"email_id":"b@kairvo.in","is_primary":true}],"first_name":"B"}],"has_more":true}`))
	})
	mux.HandleFunc("/directory/api/v2/orgs/600/groups", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		_, _ = w.Write([]byte(`{"status_code":400,"message":"INVALID_OAUTHSCOPE"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &tokenCalls
}

func TestZohoClientCallsAndErrors(t *testing.T) {
	srv, tokenCalls := fakeZoho(t)
	oldEndpoints, oldHTTP := zohoEndpoints, zohoHTTP
	zohoEndpoints = func(string) (string, string, string) { return srv.URL, srv.URL, srv.URL }
	zohoHTTP = srv.Client()
	t.Cleanup(func() { zohoEndpoints, zohoHTTP = oldEndpoints, oldHTTP })

	a := &App{Cfg: Config{SecretKey: "test-key"}}
	refresh, _ := a.sealSecret("refresh-1")
	secret, _ := a.sealSecret("secret-1")
	conn := &ZohoConnection{OrgID: "org-zoho-test", DataCenter: "in", ClientID: "cid", ClientSecretSealed: secret,
		RefreshTokenSealed: refresh, ZohoOrgID: "600", APIDomain: "https://evil.example.com"}
	zohoTokenMu.Lock()
	delete(zohoTokens, conn.OrgID)
	zohoTokenMu.Unlock()
	z := &zohoClient{a: a, conn: conn}
	if z.apiBase() != srv.URL {
		t.Fatalf("an api_domain outside zohoapis must be ignored, got %s", z.apiBase())
	}

	users, err := listAll[zohoUser](context.Background(), z, "/users", "users")
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 3 || users[1].email() != "b@kairvo.in" || users[2].email() != "c@kairvo.in" || users[1].name() != "B" {
		t.Fatalf("pages or emails misread: %+v", users)
	}
	if atomic.LoadInt32(tokenCalls) != 1 {
		t.Fatalf("access token should be fetched once and reused, got %d", *tokenCalls)
	}
	for _, c := range z.Calls {
		if strings.Contains(c.Path, "?") || strings.Contains(c.String(), "access-1") {
			t.Fatalf("call log must hold only method, path and status: %s", c)
		}
	}

	err = z.dir(context.Background(), http.MethodGet, "/groups", nil, nil)
	var ze *ZohoError
	if err == nil || !errorsAs(err, &ze) || !ze.Scope || ze.Status != 400 {
		t.Fatalf("a missing scope must be reported as such: %v", err)
	}
}

func errorsAs(err error, target **ZohoError) bool {
	ze, ok := err.(*ZohoError)
	if ok {
		*target = ze
	}
	return ok
}

func TestMissingScopes(t *testing.T) {
	if got := missingScopes(zohoScopes); len(got) != 0 {
		t.Fatalf("all scopes granted yet reported missing: %v", got)
	}
	got := missingScopes([]string{"zohodirectory.users.read"})
	if len(got) != len(zohoScopes)-1 {
		t.Fatalf("scope names must compare without case: %v", got)
	}
}

func TestDiscoverMailZOID(t *testing.T) {
	var mode string
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/v2/token", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"access-1"}`))
	})
	mux.HandleFunc("/api/organization/", func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "with-id":
			_, _ = w.Write([]byte(`{"status":{"code":200},"data":{"zoid":60098041702,"companyName":"Kairvo"}}`))
		case "no-id":
			_, _ = w.Write([]byte(`{"status":{"code":200},"data":{"companyName":"Kairvo"}}`))
		default:
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"data":{"errorCode":"INVALID_OAUTHSCOPE"}}`))
		}
	})
	mux.HandleFunc("/api/organization", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404) // the bare path is not an endpoint
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	oldEndpoints, oldHTTP := zohoEndpoints, zohoHTTP
	zohoEndpoints = func(string) (string, string, string) { return srv.URL, srv.URL, srv.URL }
	zohoHTTP = srv.Client()
	defer func() { zohoEndpoints, zohoHTTP = oldEndpoints, oldHTTP }()

	a := &App{Cfg: Config{SecretKey: "test-key"}}
	refresh, _ := a.sealSecret("r")
	secret, _ := a.sealSecret("s")
	for _, c := range []struct{ mode, wantZOID, wantErr string }{
		{"with-id", "60098041702", ""},
		{"no-id", "60098041702", ""},
		{"refused", "", "missing permission"},
	} {
		mode = c.mode
		conn := &ZohoConnection{OrgID: "org-mail-" + c.mode, DataCenter: "in", ClientID: "c", ClientSecretSealed: secret,
			RefreshTokenSealed: refresh, ZohoOrgID: "60098041702", MailError: "old error"}
		z := &zohoClient{a: a, conn: conn}
		z.discoverMail(context.Background())
		if conn.MailZOID != c.wantZOID || (c.wantErr == "") != (conn.MailError == "") || !strings.Contains(conn.MailError, c.wantErr) {
			t.Errorf("%s: zoid %q error %q", c.mode, conn.MailZOID, conn.MailError)
		}
	}
	if mailZOID(json.RawMessage(`[{"zoid":"7"}]`)) != "7" || mailZOID(json.RawMessage(`{}`)) != "" {
		t.Fatal("zoid not read from a list answer")
	}
}
