package app

// Zoho integration (Zoho Directory and Zoho Mail).
//
// An organization connects its Zoho account once (Admin > Integrations): an
// admin registers a server-based OAuth client in the Zoho API console, saves
// its ID and secret here and approves the scopes. TaskFlow keeps the refresh
// token sealed, keeps a copy of the Zoho groups, departments, designations,
// people and locations for request forms (synced on a timer and on demand),
// and acts on approved joiner and leaver requests (zoho_people.go).
//
// Every Zoho call is recorded (method, path, status; never a body or token) so
// it can be written to the ticket it was made for.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ZohoConnection is an organization's link to its Zoho account.
type ZohoConnection struct {
	OrgID              string     `gorm:"primaryKey;type:uuid" json:"-"`
	DataCenter         string     `gorm:"not null;default:'in'" json:"data_center"`
	ClientID           string     `json:"client_id"`
	ClientSecretSealed string     `gorm:"type:text" json:"-"`
	RefreshTokenSealed string     `gorm:"type:text" json:"-"`
	Scopes             string     `gorm:"type:text" json:"scopes"`
	APIDomain          string     `json:"api_domain"`
	ZohoOrgID          string     `json:"zoho_org_id"`
	ZohoOrgName        string     `json:"zoho_org_name"`
	MailZOID           string     `json:"mail_zoid"`
	MailDomain         string     `json:"mail_domain"`
	MailError          string     `gorm:"type:text" json:"mail_error"` // why Zoho Mail could not be reached
	ConnectedByID      *string    `gorm:"type:uuid" json:"connected_by_id"`
	ConnectedAt        *time.Time `json:"connected_at"`
	LastSyncAt         *time.Time `json:"last_sync_at"`
	LastSyncError      string     `gorm:"type:text" json:"last_sync_error"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

// ZohoObject is TaskFlow's copy of one Zoho record, for request forms.
type ZohoObject struct {
	ID        string         `gorm:"primaryKey;type:uuid" json:"id"`
	OrgID     string         `gorm:"type:uuid;not null;uniqueIndex:idx_zoho_object,priority:1" json:"-"`
	Kind      string         `gorm:"not null;uniqueIndex:idx_zoho_object,priority:2" json:"kind"` // user | group | department | designation | location
	ZohoID    string         `gorm:"not null;uniqueIndex:idx_zoho_object,priority:3" json:"zoho_id"`
	Name      string         `json:"name"`
	Email     string         `json:"email"`
	Extra     datatypes.JSON `json:"extra"`
	SyncedAt  time.Time      `gorm:"index" json:"synced_at"`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// BeforeCreate assigns a UUID when none was set.
func (o *ZohoObject) BeforeCreate(*gorm.DB) error {
	if o.ID == "" {
		o.ID = uuid.NewString()
	}
	return nil
}

// ZohoModels are migrated with the security models.
func ZohoModels() []interface{} {
	return []interface{}{&ZohoConnection{}, &ZohoObject{}, &PeopleJob{}, &OnboardingEmail{}}
}

// zohoScopes are asked for when connecting. DELETE is only used to switch off
// leavers and take them out of groups.
var zohoScopes = []string{
	"ZohoDirectory.Orgs.READ",
	"ZohoDirectory.Users.READ", "ZohoDirectory.Users.CREATE", "ZohoDirectory.Users.UPDATE", "ZohoDirectory.Users.DELETE",
	"ZohoDirectory.Groups.READ", "ZohoDirectory.Groups.CREATE", "ZohoDirectory.Groups.UPDATE", "ZohoDirectory.Groups.DELETE",
	"ZohoMail.organization.READ", "ZohoMail.organization.accounts.READ",
	"ZohoMail.organization.accounts.CREATE", "ZohoMail.organization.accounts.UPDATE",
}

var zohoDataCenters = map[string]bool{"in": true, "com": true, "eu": true, "com.au": true, "jp": true, "ca": true, "sa": true, "com.cn": true}

// zohoEndpoints gives the accounts, API and mail base URLs of a data centre; tests replace it.
var zohoEndpoints = func(dc string) (accounts, apis, mail string) {
	return "https://accounts.zoho." + dc, "https://www.zohoapis." + dc, "https://mail.zoho." + dc
}

// zohoHTTP is the client for Zoho calls; tests replace it.
var zohoHTTP = &http.Client{Timeout: 20 * time.Second}

const zohoSyncEvery = 15 * time.Minute

func (a *App) zohoRedirectURI() string {
	return strings.TrimRight(a.Cfg.PublicURL, "/") + "/admin/integrations"
}

func zohoConnectionFor(db *gorm.DB, orgID string) (*ZohoConnection, bool) {
	var conn ZohoConnection
	if db.Where("org_id = ?", orgID).Take(&conn).Error != nil {
		return nil, false
	}
	return &conn, true
}

func (z *ZohoConnection) connected() bool { return z != nil && z.RefreshTokenSealed != "" }

// ---------------------------------------------------------------- client

// ZohoError is a failed Zoho call; Scope marks a missing OAuth scope or permission.
type ZohoError struct {
	Method, Path string
	Status       int
	Message      string
	Scope        bool
}

func (e *ZohoError) Error() string {
	if e.Scope {
		return fmt.Sprintf("Zoho refused %s %s (%d): missing permission or scope. %s", e.Method, e.Path, e.Status, e.Message)
	}
	return fmt.Sprintf("Zoho %s %s failed (%d): %s", e.Method, e.Path, e.Status, e.Message)
}

// zohoCall is one logged call: method, path and status, never a body.
type zohoCall struct {
	Method, Path string
	Status       int
}

func (c zohoCall) String() string { return fmt.Sprintf("%s %s %d", c.Method, c.Path, c.Status) }

type zohoClient struct {
	a     *App
	conn  *ZohoConnection
	Calls []zohoCall
}

var (
	zohoTokenMu sync.Mutex
	zohoTokens  = map[string]struct {
		token string
		until time.Time
	}{}
)

func (a *App) zohoClient(db *gorm.DB, orgID string) (*zohoClient, error) {
	conn, ok := zohoConnectionFor(db, orgID)
	if !ok || !conn.connected() {
		return nil, errors.New("Zoho is not connected (Admin > Integrations)")
	}
	return &zohoClient{a: a, conn: conn}, nil
}

func (z *zohoClient) accessToken(ctx context.Context) (string, error) {
	zohoTokenMu.Lock()
	defer zohoTokenMu.Unlock()
	if t, ok := zohoTokens[z.conn.OrgID]; ok && time.Now().Before(t.until) {
		return t.token, nil
	}
	refresh, err := z.a.openSecret(z.conn.RefreshTokenSealed)
	if err != nil {
		return "", errors.New("the saved Zoho key cannot be read; connect Zoho again")
	}
	secret, err := z.a.openSecret(z.conn.ClientSecretSealed)
	if err != nil {
		return "", errors.New("the saved Zoho client secret cannot be read; save it again")
	}
	accounts, _, _ := zohoEndpoints(z.conn.DataCenter)
	out, err := zohoTokenRequest(ctx, accounts, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {refresh},
		"client_id": {z.conn.ClientID}, "client_secret": {secret},
	})
	if err != nil {
		return "", err
	}
	zohoTokens[z.conn.OrgID] = struct {
		token string
		until time.Time
	}{out.AccessToken, time.Now().Add(50 * time.Minute)}
	return out.AccessToken, nil
}

type zohoTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	APIDomain    string `json:"api_domain"`
	Error        string `json:"error"`
}

func zohoTokenRequest(ctx context.Context, accounts string, form url.Values) (*zohoTokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, accounts+"/oauth/v2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := zohoHTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Zoho sign-in service not reachable: %w", err)
	}
	defer resp.Body.Close()
	var out zohoTokenResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("Zoho token answer unreadable (%d)", resp.StatusCode)
	}
	if out.AccessToken == "" {
		msg := out.Error
		if msg == "" {
			msg = "no access token"
		}
		return nil, fmt.Errorf("Zoho token request refused: %s", msg)
	}
	return &out, nil
}

func (z *zohoClient) apiBase() string {
	_, apis, _ := zohoEndpoints(z.conn.DataCenter)
	if d := strings.TrimRight(z.conn.APIDomain, "/"); strings.HasPrefix(d, "https://") && strings.Contains(d, "zohoapis.") {
		apis = d
	}
	return apis
}

// call sends one request and decodes the JSON answer.
func (z *zohoClient) call(ctx context.Context, method, base, path string, body interface{}, out interface{}, ok ...int) error {
	if len(ok) == 0 {
		ok = []int{200, 201}
	}
	var rdr io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(buf)
	}
	token, err := z.accessToken(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Zoho-oauthtoken "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := zohoHTTP.Do(req)
	logPath := strings.SplitN(path, "?", 2)[0]
	if err != nil {
		z.Calls = append(z.Calls, zohoCall{method, logPath, 0})
		return &ZohoError{Method: method, Path: logPath, Message: err.Error()}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	z.Calls = append(z.Calls, zohoCall{method, logPath, resp.StatusCode})
	good := false
	for _, s := range ok {
		if resp.StatusCode == s {
			good = true
		}
	}
	if !good {
		text := string(raw)
		scope := resp.StatusCode == 401 || resp.StatusCode == 403 || strings.Contains(text, "INVALID_OAUTHSCOPE")
		return &ZohoError{Method: method, Path: logPath, Status: resp.StatusCode, Message: zohoMessage(raw), Scope: scope}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return &ZohoError{Method: method, Path: logPath, Status: resp.StatusCode, Message: "answer is not JSON"}
		}
	}
	return nil
}

// zohoMessage pulls a short readable message out of a Zoho error body.
func zohoMessage(raw []byte) string {
	var m map[string]interface{}
	if json.Unmarshal(raw, &m) == nil {
		for _, k := range []string{"message", "error_message", "errors", "error", "data", "status"} {
			if v, ok := m[k]; ok {
				b, _ := json.Marshal(v)
				return truncate(string(b), 300)
			}
		}
	}
	return truncate(strings.TrimSpace(string(raw)), 300)
}

// dir calls the Zoho Directory API for the connected organization.
func (z *zohoClient) dir(ctx context.Context, method, path string, body, out interface{}, ok ...int) error {
	return z.call(ctx, method, z.apiBase()+"/directory/api/v2", "/orgs/"+z.conn.ZohoOrgID+path, body, out, ok...)
}

// mail calls the Zoho Mail API.
func (z *zohoClient) mail(ctx context.Context, method, path string, body, out interface{}, ok ...int) error {
	_, _, mailBase := zohoEndpoints(z.conn.DataCenter)
	return z.call(ctx, method, mailBase+"/api", path, body, out, ok...)
}

// ---------------------------------------------------------------- Zoho records

type zohoUser struct {
	UserID       json.Number `json:"user_id"`
	ZUID         json.Number `json:"zuid"`
	FirstName    string      `json:"first_name"`
	LastName     string      `json:"last_name"`
	DisplayName  string      `json:"display_name"`
	FullName     string      `json:"full_name"`
	PrimaryEmail string      `json:"primary_email"`
	UserStatus   interface{} `json:"user_status"`
	IsJoined     bool        `json:"is_joined"`
	Emails       []struct {
		EmailID   string `json:"email_id"`
		IsPrimary bool   `json:"is_primary"`
	} `json:"emails"`
}

func (u zohoUser) email() string {
	if u.PrimaryEmail != "" {
		return strings.ToLower(u.PrimaryEmail)
	}
	for _, e := range u.Emails {
		if e.IsPrimary || len(u.Emails) == 1 {
			return strings.ToLower(e.EmailID)
		}
	}
	return ""
}

func (u zohoUser) name() string {
	for _, n := range []string{u.DisplayName, u.FullName, strings.TrimSpace(u.FirstName + " " + u.LastName)} {
		if strings.TrimSpace(n) != "" {
			return strings.TrimSpace(n)
		}
	}
	return u.email()
}

type zohoGroup struct {
	GroupID          json.Number `json:"group_id"`
	GroupName        string      `json:"group_name"`
	GroupType        interface{} `json:"group_type"`
	GroupDescription string      `json:"group_description"`
}

func (g zohoGroup) isDepartment() bool { return fmt.Sprint(g.GroupType) == "1" }

// listAll reads every page of a Directory list.
func listAll[T any](ctx context.Context, z *zohoClient, path, key string) ([]T, error) {
	var all []T
	seen := map[string]bool{}
	for page := 1; page <= 50; page++ {
		p := path
		if page > 1 {
			sep := "?"
			if strings.Contains(p, "?") {
				sep = "&"
			}
			p += sep + "page=" + strconv.Itoa(page)
		}
		var out map[string]json.RawMessage
		if err := z.dir(ctx, http.MethodGet, p, nil, &out); err != nil {
			return nil, err
		}
		var items []T
		if raw := out[key]; len(raw) > 0 {
			if err := json.Unmarshal(raw, &items); err != nil {
				// Never treat an unreadable answer as an empty list: the sync would delete the copy.
				return nil, &ZohoError{Method: http.MethodGet, Path: strings.SplitN(path, "?", 2)[0], Status: 200, Message: "unexpected answer: " + err.Error()}
			}
		}
		fresh := 0
		for _, it := range items {
			b, _ := json.Marshal(it)
			if !seen[string(b)] {
				seen[string(b)] = true
				all = append(all, it)
				fresh++
			}
		}
		var more bool
		_ = json.Unmarshal(out["has_more"], &more)
		if !more || fresh == 0 {
			break
		}
	}
	return all, nil
}

// ---------------------------------------------------------------- sync

// syncZoho refreshes the organization's copy of its Zoho records.
func (a *App) syncZoho(ctx context.Context, db *gorm.DB, orgID string) error {
	z, err := a.zohoClient(db, orgID)
	if err != nil {
		return err
	}
	err = z.syncInto(ctx, db, orgID)
	t := now()
	msg := ""
	if err != nil {
		msg = truncate(err.Error(), 500)
	}
	db.Model(&ZohoConnection{}).Where("org_id = ?", orgID).Updates(map[string]interface{}{"last_sync_at": &t, "last_sync_error": msg})
	return err
}

func (z *zohoClient) syncInto(ctx context.Context, db *gorm.DB, orgID string) error {
	users, err := listAll[zohoUser](ctx, z, "/users", "users")
	if err != nil {
		return err
	}
	groups, err := listAll[zohoGroup](ctx, z, "/groups?include=departments", "groups")
	if err != nil {
		return err
	}
	type desig struct {
		ID   json.Number `json:"designation_id"`
		Name string      `json:"designation_name"`
	}
	designations, err := listAll[desig](ctx, z, "/designations", "designations")
	if err != nil {
		return err
	}
	type loc struct {
		ID        json.Number `json:"location_id"`
		Name      string      `json:"location_name"`
		TimeZone  string      `json:"timezone"`
		IsPrimary bool        `json:"is_primary"`
	}
	locations, err := listAll[loc](ctx, z, "/locations", "locations")
	if err != nil {
		return err
	}
	ts := now()
	rows := []ZohoObject{}
	add := func(kind, id, name, email string, extra map[string]interface{}) {
		if id == "" {
			return
		}
		rows = append(rows, ZohoObject{OrgID: orgID, Kind: kind, ZohoID: id, Name: name, Email: email, Extra: jsonOf(extra), SyncedAt: ts})
	}
	for _, u := range users {
		add("user", u.UserID.String(), u.name(), u.email(), map[string]interface{}{
			"first_name": u.FirstName, "last_name": u.LastName, "zuid": u.ZUID.String(), "status": fmt.Sprint(u.UserStatus), "joined": u.IsJoined})
	}
	for _, g := range groups {
		kind := "group"
		if g.isDepartment() {
			kind = "department"
		}
		add(kind, g.GroupID.String(), g.GroupName, "", map[string]interface{}{"description": g.GroupDescription})
	}
	for _, d := range designations {
		add("designation", d.ID.String(), d.Name, "", map[string]interface{}{})
	}
	for _, l := range locations {
		add("location", l.ID.String(), l.Name, "", map[string]interface{}{"time_zone": l.TimeZone, "primary": l.IsPrimary})
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for i := range rows {
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "org_id"}, {Name: "kind"}, {Name: "zoho_id"}},
				DoUpdates: clause.AssignmentColumns([]string{"name", "email", "extra", "synced_at", "updated_at"}),
			}).Create(&rows[i]).Error; err != nil {
				return err
			}
		}
		// Records gone from Zoho leave the copy too.
		return tx.Where("org_id = ? AND synced_at < ?", orgID, ts).Delete(&ZohoObject{}).Error
	})
}

// syncZohoAll runs from the worker: each connected organization at most every 15 minutes.
func (a *App) syncZohoAll(ctx context.Context, db *gorm.DB) {
	var conns []ZohoConnection
	db.Where("refresh_token_sealed <> '' AND (last_sync_at IS NULL OR last_sync_at < ?)", now().Add(-zohoSyncEvery)).Find(&conns)
	for _, c := range conns {
		_ = a.syncZoho(ctx, db, c.OrgID)
	}
}

// zohoObjects lists the copy of one kind, sorted by name.
func zohoObjects(db *gorm.DB, orgID, kind string) []ZohoObject {
	var out []ZohoObject
	db.Where("org_id = ? AND kind = ?", orgID, kind).Order("LOWER(name)").Find(&out)
	return out
}

// ---------------------------------------------------------------- handlers

type zohoStatusDTO struct {
	Connected     bool           `json:"connected"`
	DataCenter    string         `json:"data_center"`
	ClientID      string         `json:"client_id"`
	HasSecret     bool           `json:"has_secret"`
	MailDomain    string         `json:"mail_domain"`
	ZohoOrgID     string         `json:"zoho_org_id"`
	ZohoOrgName   string         `json:"zoho_org_name"`
	MailReady     bool           `json:"mail_ready"`
	MailError     string         `json:"mail_error"`
	Scopes        []string       `json:"scopes"`
	MissingScopes []string       `json:"missing_scopes"`
	ConnectedAt   *time.Time     `json:"connected_at"`
	LastSyncAt    *time.Time     `json:"last_sync_at"`
	LastSyncError string         `json:"last_sync_error"`
	Counts        map[string]int `json:"counts"`
	RedirectURI   string         `json:"redirect_uri"`
	WantedScopes  []string       `json:"wanted_scopes"`
}

// GET /integrations/zoho
func (a *App) getZoho(c *Ctx) error {
	out := zohoStatusDTO{DataCenter: "in", RedirectURI: a.zohoRedirectURI(), WantedScopes: zohoScopes, Counts: map[string]int{}, Scopes: []string{}, MissingScopes: []string{}}
	if conn, ok := zohoConnectionFor(c.DB(), c.P.OrgID); ok {
		out.Connected = conn.connected()
		out.DataCenter, out.ClientID, out.HasSecret, out.MailDomain = conn.DataCenter, conn.ClientID, conn.ClientSecretSealed != "", conn.MailDomain
		out.ZohoOrgID, out.ZohoOrgName, out.MailReady, out.MailError = conn.ZohoOrgID, conn.ZohoOrgName, conn.MailZOID != "", conn.MailError
		out.ConnectedAt, out.LastSyncAt, out.LastSyncError = conn.ConnectedAt, conn.LastSyncAt, conn.LastSyncError
		if conn.Scopes != "" {
			out.Scopes = strings.Fields(strings.ReplaceAll(conn.Scopes, ",", " "))
		}
		if out.Connected && len(out.Scopes) > 0 {
			// Only when Zoho reported what it granted; an empty list means unknown, not nothing.
			out.MissingScopes = missingScopes(out.Scopes)
		}
	}
	var counts []struct {
		Kind string
		N    int
	}
	c.DB().Model(&ZohoObject{}).Select("kind, COUNT(*) AS n").Where("org_id = ?", c.P.OrgID).Group("kind").Scan(&counts)
	for _, k := range counts {
		out.Counts[k.Kind] = k.N
	}
	return c.JSON(http.StatusOK, out)
}

func missingScopes(have []string) []string {
	got := map[string]bool{}
	for _, s := range have {
		got[strings.ToLower(s)] = true
	}
	out := []string{}
	for _, s := range zohoScopes {
		if !got[strings.ToLower(s)] {
			out = append(out, s)
		}
	}
	return out
}

// PUT /integrations/zoho {data_center, client_id, client_secret?, mail_domain}
func (a *App) updateZoho(c *Ctx) error {
	var in struct {
		DataCenter   *string `json:"data_center"`
		ClientID     *string `json:"client_id"`
		ClientSecret *string `json:"client_secret"`
		MailDomain   *string `json:"mail_domain"`
	}
	if err := c.Bind(&in); err != nil {
		return err
	}
	conn, ok := zohoConnectionFor(c.DB(), c.P.OrgID)
	if !ok {
		conn = &ZohoConnection{OrgID: c.P.OrgID, DataCenter: "in"}
	}
	errs := map[string]string{}
	reconnect := false
	if in.DataCenter != nil {
		dc := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(*in.DataCenter)), ".")
		if !zohoDataCenters[dc] {
			errs["data_center"] = "is not a Zoho data centre"
		} else if dc != conn.DataCenter {
			conn.DataCenter, reconnect = dc, true
		}
	}
	if in.ClientID != nil {
		id := strings.TrimSpace(*in.ClientID)
		if id != conn.ClientID {
			conn.ClientID, reconnect = id, true
		}
	}
	if in.ClientSecret != nil && strings.TrimSpace(*in.ClientSecret) != "" {
		sealed, err := a.sealSecret(strings.TrimSpace(*in.ClientSecret))
		if err != nil {
			return err
		}
		conn.ClientSecretSealed = sealed
	}
	if in.MailDomain != nil {
		d := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(*in.MailDomain), "@"))
		if d != "" && !validEmail("a@"+d) {
			errs["mail_domain"] = "is not a domain"
		}
		conn.MailDomain = d
	}
	if conn.ClientID == "" {
		errs["client_id"] = "is required"
	}
	if conn.ClientSecretSealed == "" {
		errs["client_secret"] = "is required"
	}
	if len(errs) > 0 {
		return errValidation(errs)
	}
	if reconnect && conn.RefreshTokenSealed != "" {
		// A different client or data centre needs a fresh approval.
		conn.RefreshTokenSealed, conn.Scopes, conn.ConnectedAt = "", "", nil
		zohoTokenMu.Lock()
		delete(zohoTokens, conn.OrgID)
		zohoTokenMu.Unlock()
	}
	conn.UpdatedAt = now()
	if err := c.DB().Save(conn).Error; err != nil {
		return err
	}
	c.audit("zoho.updated", "zoho", c.P.OrgID, "Updated the Zoho connection settings", map[string]interface{}{"data_center": conn.DataCenter, "mail_domain": conn.MailDomain})
	return a.getZoho(c)
}

// POST /integrations/zoho/connect — the Zoho approval page to send the admin to.
func (a *App) connectZoho(c *Ctx) error {
	conn, ok := zohoConnectionFor(c.DB(), c.P.OrgID)
	if !ok || conn.ClientID == "" || conn.ClientSecretSealed == "" {
		return errValidation(map[string]string{"client_id": "save the Zoho client ID and secret first"})
	}
	state := randomURLToken(32)
	uid := c.P.UserID
	c.DB().Where("expires_at < ?", now()).Delete(&SSOState{})
	if err := c.DB().Create(&SSOState{ID: hashToken(state), OrgID: c.P.OrgID, UserID: &uid, Purpose: "zoho_connect",
		Nonce: "-", Verifier: "-", ExpiresAt: now().Add(ssoStateTTL)}).Error; err != nil {
		return err
	}
	accounts, _, _ := zohoEndpoints(conn.DataCenter)
	q := url.Values{
		"response_type": {"code"}, "client_id": {conn.ClientID}, "scope": {strings.Join(zohoScopes, ",")},
		"redirect_uri": {a.zohoRedirectURI()}, "access_type": {"offline"}, "prompt": {"consent"}, "state": {state},
	}
	return c.JSON(http.StatusOK, map[string]string{"authorize_url": accounts + "/oauth/v2/auth?" + q.Encode()})
}

// POST /integrations/zoho/callback {code, state, error}
func (a *App) zohoCallback(c *Ctx) error {
	var in struct {
		Code  string `json:"code"`
		State string `json:"state"`
		Error string `json:"error"`
	}
	if err := c.Bind(&in); err != nil {
		return err
	}
	var st SSOState
	if in.State == "" || c.DB().Where("id = ? AND purpose = 'zoho_connect' AND org_id = ?", hashToken(in.State), c.P.OrgID).Take(&st).Error != nil ||
		st.UsedAt != nil || now().After(st.ExpiresAt) {
		return errBadRequest("This Zoho approval link has expired. Click Connect again.")
	}
	used := now()
	c.DB().Model(&SSOState{}).Where("id = ?", st.ID).Update("used_at", &used)
	if in.Error != "" || in.Code == "" {
		return errBadRequest("Zoho did not approve the connection (" + truncate(in.Error, 100) + ").")
	}
	conn, ok := zohoConnectionFor(c.DB(), c.P.OrgID)
	if !ok {
		return errBadRequest("Save the Zoho client ID and secret first.")
	}
	secret, err := a.openSecret(conn.ClientSecretSealed)
	if err != nil {
		return errBadRequest("The saved client secret cannot be read; save it again.")
	}
	accounts, _, _ := zohoEndpoints(conn.DataCenter)
	tok, err := zohoTokenRequest(c.R.Context(), accounts, url.Values{
		"grant_type": {"authorization_code"}, "code": {in.Code}, "redirect_uri": {a.zohoRedirectURI()},
		"client_id": {conn.ClientID}, "client_secret": {secret},
	})
	if err != nil {
		return errBadRequest(err.Error())
	}
	if tok.RefreshToken == "" {
		return errBadRequest("Zoho returned no refresh token. Remove TaskFlow under Connected Apps in your Zoho account and connect again.")
	}
	sealed, err := a.sealSecret(tok.RefreshToken)
	if err != nil {
		return err
	}
	conn.RefreshTokenSealed, conn.Scopes, conn.APIDomain = sealed, tok.Scope, tok.APIDomain
	t := now()
	conn.ConnectedAt, conn.ConnectedByID, conn.UpdatedAt = &t, &c.P.UserID, t
	zohoTokenMu.Lock()
	zohoTokens[conn.OrgID] = struct {
		token string
		until time.Time
	}{tok.AccessToken, time.Now().Add(50 * time.Minute)}
	zohoTokenMu.Unlock()
	z := &zohoClient{a: a, conn: conn}
	if err := z.discover(c.R.Context()); err != nil {
		conn.LastSyncError = truncate(err.Error(), 500)
	}
	if err := c.DB().Save(conn).Error; err != nil {
		return err
	}
	c.audit("zoho.connected", "zoho", c.P.OrgID, "Connected Zoho ("+conn.ZohoOrgName+")", map[string]interface{}{"scopes": conn.Scopes})
	if conn.ZohoOrgID != "" {
		_ = a.syncZoho(c.R.Context(), c.DB(), c.P.OrgID)
	}
	return a.getZoho(c)
}

// discover finds the Zoho Directory organization and the Zoho Mail organization id.
func (z *zohoClient) discover(ctx context.Context) error {
	var orgs struct {
		Orgs []struct {
			OrgID       json.Number `json:"org_id"`
			DisplayName string      `json:"display_name"`
		} `json:"orgs"`
	}
	if err := z.call(ctx, http.MethodGet, z.apiBase()+"/directory/api/v2", "/orgs", nil, &orgs); err != nil {
		return err
	}
	if len(orgs.Orgs) == 0 {
		return errors.New("this Zoho account belongs to no Zoho Directory organization")
	}
	z.conn.ZohoOrgID, z.conn.ZohoOrgName = orgs.Orgs[0].OrgID.String(), orgs.Orgs[0].DisplayName
	z.discoverMail(ctx)
	return nil
}

// discoverMail finds the Zoho Mail organization id (zoid). Zoho documents
// GET /api/organization/{zoid}; the zoid is normally the Directory org id, so
// that is tried after the bare path. The reason for a failure is kept in
// MailError so the Integrations page can show it.
func (z *zohoClient) discoverMail(ctx context.Context) {
	z.conn.MailError = ""
	var last error
	for _, path := range []string{"/organization/" + z.conn.ZohoOrgID, "/organization"} {
		if strings.HasSuffix(path, "/") {
			continue
		}
		var out struct {
			Data json.RawMessage `json:"data"`
		}
		if err := z.mail(ctx, http.MethodGet, path, nil, &out); err != nil {
			if last == nil {
				last = err // the documented path's answer is the useful one
			}
			continue
		}
		if zoid := mailZOID(out.Data); zoid != "" {
			z.conn.MailZOID = zoid
			return
		}
		if path != "/organization" {
			// The org answered without repeating its id: the id we asked with is the zoid.
			z.conn.MailZOID = z.conn.ZohoOrgID
			return
		}
		if last == nil {
			last = errors.New("Zoho Mail answered without an organization id")
		}
	}
	if last != nil {
		z.conn.MailError = truncate(last.Error(), 500)
	}
}

// mailZOID reads the zoid from Zoho Mail's answer, a single record or a list.
func mailZOID(raw json.RawMessage) string {
	type org struct {
		ZOID json.Number `json:"zoid"`
	}
	var one org
	if json.Unmarshal(raw, &one) == nil && one.ZOID.String() != "" {
		return one.ZOID.String()
	}
	var many []org
	if json.Unmarshal(raw, &many) == nil && len(many) > 0 {
		return many[0].ZOID.String()
	}
	return ""
}

// POST /integrations/zoho/sync — also retries finding Zoho Mail when it is not ready.
func (a *App) syncZohoNow(c *Ctx) error {
	if conn, ok := zohoConnectionFor(c.DB(), c.P.OrgID); ok && conn.connected() && conn.MailZOID == "" && conn.ZohoOrgID != "" {
		z := &zohoClient{a: a, conn: conn}
		z.discoverMail(c.R.Context())
		c.DB().Model(&ZohoConnection{}).Where("org_id = ?", c.P.OrgID).Updates(map[string]interface{}{
			"mail_zoid": conn.MailZOID, "mail_error": conn.MailError})
	}
	if err := a.syncZoho(c.R.Context(), c.DB(), c.P.OrgID); err != nil {
		return errBadRequest(err.Error())
	}
	return a.getZoho(c)
}

// DELETE /integrations/zoho — forget the Zoho key (the client settings stay).
func (a *App) disconnectZoho(c *Ctx) error {
	c.DB().Model(&ZohoConnection{}).Where("org_id = ?", c.P.OrgID).Updates(map[string]interface{}{
		"refresh_token_sealed": "", "scopes": "", "connected_at": nil, "updated_at": now()})
	zohoTokenMu.Lock()
	delete(zohoTokens, c.P.OrgID)
	zohoTokenMu.Unlock()
	c.audit("zoho.disconnected", "zoho", c.P.OrgID, "Disconnected Zoho", nil)
	return a.getZoho(c)
}

// GET /integrations/zoho/objects?kind=
func (a *App) listZohoObjects(c *Ctx) error {
	kind := c.Query("kind")
	if !oneOf(kind, "user", "group", "department", "designation", "location") {
		return errValidation(map[string]string{"kind": "is invalid"})
	}
	items := zohoObjects(c.DB(), c.P.OrgID, kind)
	sort.SliceStable(items, func(i, j int) bool { return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name) })
	return c.JSON(http.StatusOK, map[string]interface{}{"items": items})
}
