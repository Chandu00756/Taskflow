package app

// End-to-end run of the Zoho joiner and leaver automation against a real
// Postgres database and a fake Zoho. Skipped unless ITSM_E2E_DATABASE_URL
// points at a throwaway database (it creates and changes tables there):
//
//	ITSM_E2E_DATABASE_URL='postgres://postgres:pw@127.0.0.1:55439/itsm?sslmode=disable' go test ./app -run TestZohoPeopleE2E -v

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chanduchitikam/task-management-system/pkg/auth"
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

type fakeZohoState struct {
	mu        sync.Mutex
	users     []map[string]interface{}
	members   map[string][]string // group id -> user ids
	calls     []string
	bodies    map[string][]map[string]interface{}
	mailUsers []map[string]interface{}
}

func (f *fakeZohoState) record(r *http.Request) map[string]interface{} {
	var body map[string]interface{}
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	f.bodies[r.Method+" "+r.URL.Path] = append(f.bodies[r.Method+" "+r.URL.Path], body)
	return body
}

func newFakeZohoE2E() (*httptest.Server, *fakeZohoState) {
	st := &fakeZohoState{members: map[string][]string{"7001": {}, "7002": {}}, bodies: map[string][]map[string]interface{}{}}
	st.users = []map[string]interface{}{{"user_id": 1001, "zuid": 5001, "primary_email": "chandu.chitikam@kairvo.in", "display_name": "Chandu Chitikam", "first_name": "Chandu"}}
	nextID := 2000
	h := func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()
		p := r.URL.Path
		body := st.record(r)
		write := func(v interface{}) { _ = json.NewEncoder(w).Encode(v) }
		switch {
		case p == "/oauth/v2/token":
			write(map[string]string{"access_token": "at-e2e"})
		case r.Header.Get("Authorization") != "Zoho-oauthtoken at-e2e":
			w.WriteHeader(401)
		case p == "/directory/api/v2/orgs/600/users" && r.Method == http.MethodGet:
			write(map[string]interface{}{"users": st.users, "has_more": false})
		case p == "/directory/api/v2/orgs/600/users" && r.Method == http.MethodPost:
			u := body["users"].(map[string]interface{})
			email := u["emails"].([]interface{})[0].(map[string]interface{})["email_id"].(string)
			nextID++
			nu := map[string]interface{}{"user_id": nextID, "zuid": nextID + 3000, "primary_email": email, "first_name": u["first_name"], "last_name": u["last_name"]}
			st.users = append(st.users, nu)
			write(map[string]interface{}{"users": nu})
		case strings.HasPrefix(p, "/directory/api/v2/orgs/600/users/") && r.Method == http.MethodPut:
			write(map[string]interface{}{"status_code": 200})
		case p == "/directory/api/v2/orgs/600/groups":
			write(map[string]interface{}{"groups": []map[string]interface{}{
				{"group_id": "7001", "group_name": "app-github", "group_type": 0},
				{"group_id": "7002", "group_name": "Application Development", "group_type": 1}}, "has_more": false})
		case p == "/directory/api/v2/orgs/600/designations":
			write(map[string]interface{}{"designations": []map[string]interface{}{{"designation_id": "8001", "designation_name": "Engineer"}}})
		case p == "/directory/api/v2/orgs/600/locations":
			write(map[string]interface{}{"locations": []map[string]interface{}{{"location_id": "9001", "location_name": "Hyderabad Headquarters", "timezone": "Asia/Kolkata"}}})
		case strings.HasSuffix(p, "/members"):
			gid := strings.Split(strings.TrimPrefix(p, "/directory/api/v2/orgs/600/groups/"), "/")[0]
			switch r.Method {
			case http.MethodGet:
				out := []map[string]interface{}{}
				for _, id := range st.members[gid] {
					out = append(out, map[string]interface{}{"user_id": id})
				}
				write(map[string]interface{}{"members": out})
			case http.MethodPost:
				id := body["members"].([]interface{})[0].(map[string]interface{})["user_id"].(string)
				st.members[gid] = append(st.members[gid], id)
				write(map[string]interface{}{"status_code": 200})
			case http.MethodDelete:
				id := body["members"].([]interface{})[0].(map[string]interface{})["user_id"].(string)
				keep := []string{}
				for _, m := range st.members[gid] {
					if m != id {
						keep = append(keep, m)
					}
				}
				st.members[gid] = keep
				write(map[string]interface{}{"status_code": 200})
			}
		case p == "/api/organization":
			write(map[string]interface{}{"data": map[string]interface{}{"zoid": 900}})
		case p == "/api/organization/900/accounts" && r.Method == http.MethodPost:
			nextID++
			email := body["primaryEmailAddress"].(string)
			// Zoho Directory lists the person once the mailbox exists.
			st.users = append(st.users, map[string]interface{}{"user_id": nextID, "zuid": nextID + 3000, "primary_email": email, "first_name": body["firstName"]})
			st.mailUsers = append(st.mailUsers, map[string]interface{}{"accountId": nextID + 7000, "zuid": nextID + 3000, "primaryEmailAddress": email})
			write(map[string]interface{}{"data": map[string]interface{}{"accountId": nextID + 7000, "zuid": nextID + 3000}})
		case p == "/api/organization/900/accounts" && r.Method == http.MethodGet:
			write(map[string]interface{}{"data": st.mailUsers})
		case strings.HasPrefix(p, "/api/organization/900/accounts/") && r.Method == http.MethodPut:
			write(map[string]interface{}{"status": map[string]interface{}{"code": 200}})
		default:
			w.WriteHeader(404)
		}
	}
	return httptest.NewServer(http.HandlerFunc(h)), st
}

func TestZohoPeopleE2E(t *testing.T) {
	dsn := os.Getenv("ITSM_E2E_DATABASE_URL")
	if dsn == "" {
		t.Skip("ITSM_E2E_DATABASE_URL not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "itsm_"}, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		`DROP SCHEMA public CASCADE`, `CREATE SCHEMA public`, // a throwaway database: start empty
		`CREATE TABLE IF NOT EXISTS organizations (id uuid PRIMARY KEY, name text NOT NULL, domain text, description text, created_at timestamptz DEFAULT now(), updated_at timestamptz DEFAULT now())`,
		`CREATE TABLE IF NOT EXISTS users (id uuid PRIMARY KEY, email text UNIQUE NOT NULL, username text UNIQUE NOT NULL, password text, full_name text,
			role text NOT NULL DEFAULT 'member', org_id uuid, must_change_password boolean DEFAULT false, has_logged_in boolean DEFAULT false,
			failed_login_attempts int DEFAULT 0, security_questions text, last_login timestamptz, created_at timestamptz DEFAULT now(), updated_at timestamptz DEFAULT now())`,
	} {
		if err := db.Exec(s).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := EnsureSchema(db); err != nil {
		t.Fatal(err)
	}
	srv, fz := newFakeZohoE2E()
	defer srv.Close()
	oldEndpoints, oldHTTP := zohoEndpoints, zohoHTTP
	zohoEndpoints = func(string) (string, string, string) { return srv.URL, srv.URL, srv.URL }
	zohoHTTP = srv.Client()
	defer func() { zohoEndpoints, zohoHTTP = oldEndpoints, oldHTTP }()

	a := New(db, auth.NewJWTManager("e2e-secret", time.Hour, time.Hour), Config{PublicURL: "https://desk.example", SecretKey: "e2e-secret"})
	a.mailMu.Lock() // keep the mail kicker out; this test delivers by hand
	defer a.mailMu.Unlock()
	ctx := context.Background()

	org := uuid.NewString()
	admin := uuid.NewString()
	must(t, db.Exec(`INSERT INTO organizations (id, name) VALUES (?, ?)`, org, "Kairvo E2E "+org[:8]).Error)
	must(t, db.Exec(`INSERT INTO users (id, email, username, password, full_name, role, org_id) VALUES (?, ?, ?, 'x', 'Admin', 'org_admin', ?)`,
		admin, "admin-"+org[:8]+"@example.com", "admin"+org[:8], org).Error)
	must(t, db.Create(&Settings{OrgID: org, HelpdeskName: "Kairvo", TimeZone: "Asia/Kolkata", PrefixServiceRequest: "SR", PrefixIncident: "INC"}).Error)
	secret, _ := a.sealSecret("cs")
	refresh, _ := a.sealSecret("rt")
	must(t, db.Create(&ZohoConnection{OrgID: org, DataCenter: "in", ClientID: "cid", ClientSecretSealed: secret, RefreshTokenSealed: refresh,
		ZohoOrgID: "600", MailZOID: "900", MailDomain: "kairvo.in", UpdatedAt: now()}).Error)
	zohoTokenMu.Lock()
	delete(zohoTokens, org)
	zohoTokenMu.Unlock()

	// Sync fills the copy the forms read.
	must(t, a.syncZoho(ctx, db, org))
	defs := fillZohoChoices(db, org, append([]CatalogField{}, joinerFields...))
	if got := strings.Join(defs[6].Choices, "|"); got != "Chandu Chitikam <chandu.chitikam@kairvo.in>" {
		t.Fatalf("manager choices from Zoho: %q", got)
	}
	if got := strings.Join(defs[8].Choices, "|"); got != "app-github" {
		t.Fatalf("group checkboxes from Zoho: %q", got)
	}

	newRequest := func(automation string, fields map[string]interface{}) (string, string) {
		item := CatalogItem{Base: Base{OrgID: org}, Name: automation, Status: "published", Fields: jsonOf(joinerFields),
			ApprovalRequired: true, ApproverType: "specific", ApproverIDs: jsonOf([]string{admin}), DepartmentIDs: jsonOf([]string{}), Automation: automation}
		must(t, db.Create(&item).Error)
		var n int64
		db.Model(&Ticket{}).Where("org_id = ?", org).Count(&n)
		tk := Ticket{Base: Base{OrgID: org}, Number: n + 1, Type: "service_request", Subject: "Request for " + automation, Status: "open",
			Priority: 2, Urgency: 1, Impact: 1, Source: "portal", RequesterID: admin, CreatedByID: admin, ResponderID: &admin,
			Tags: jsonOf([]string{}), CCEmails: jsonOf([]string{}), CustomFields: jsonOf(map[string]interface{}{})}
		must(t, db.Create(&tk).Error)
		ri := RequestedItem{Base: Base{OrgID: org}, TicketID: tk.ID, ItemID: item.ID, Quantity: 1, Stage: "in_progress", FieldValues: jsonOf(fields), RequestedForID: admin}
		must(t, db.Create(&ri).Error)
		return tk.ID, ri.ID
	}
	jobFor := func(ticketID string) PeopleJob {
		var j PeopleJob
		must(t, db.Where("ticket_id = ?", ticketID).Take(&j).Error)
		return j
	}
	start := time.Now().In(mustLoc(t, "Asia/Kolkata")).AddDate(0, 0, 10).Format("2006-01-02")

	// ---- Joiner with a mailbox: fully automatic.
	t1, _ := newRequest("zoho_joiner", map[string]interface{}{
		"first_name": "Asha", "last_name": "Rao", "personal_email": "asha.personal@example.org", "start_date": start,
		"department": "Application Development", "designation": "Engineer", "manager": "Chandu Chitikam <chandu.chitikam@kairvo.in>",
		"work_location": "Hyderabad Headquarters", "groups": []interface{}{"app-github"}, "mailbox": true, "taskflow_role": "Requester"})
	a.runPeopleJobs(ctx, db)
	a.runPeopleJobs(ctx, db) // a second tick must change nothing
	j1 := jobFor(t1)
	if j1.State != "done" || j1.WorkEmail != "asha.rao@kairvo.in" || j1.ZohoPasswordSealed != "" || j1.TaskflowUserID == nil {
		t.Fatalf("mailbox joiner: %+v (last error %q)", j1, j1.LastError)
	}
	mailCreate := fz.bodies["POST /api/organization/900/accounts"]
	if len(mailCreate) != 1 || mailCreate[0]["oneTimePassword"] != true || mailCreate[0]["timeZone"] != "Asia/Kolkata" || mailCreate[0]["country"] != "in" {
		t.Fatalf("mailbox create call: %v", mailCreate)
	}
	zohoPW := mailCreate[0]["password"].(string)
	var profile map[string]interface{}
	for k, v := range fz.bodies {
		if strings.HasPrefix(k, "PUT /directory/api/v2/orgs/600/users/") {
			profile = v[0]["users"].(map[string]interface{})
		}
	}
	if profile["designation_id"] != "8001" || profile["reporting_to"] != "1001" || profile["department_id"] != "7002" || profile["work_location"] != "Hyderabad Headquarters" {
		t.Fatalf("profile update: %v", profile)
	}
	if len(fz.members["7001"]) != 1 {
		t.Fatalf("group membership: %v", fz.members)
	}
	var tf struct {
		Email              string
		MustChangePassword bool
		Role               string
	}
	db.Table("users").Select("email, must_change_password, role").Where("id = ?", *j1.TaskflowUserID).Scan(&tf)
	if tf.Email != "asha.rao@kairvo.in" || !tf.MustChangePassword || tf.Role != "member" {
		t.Fatalf("TaskFlow account: %+v", tf)
	}
	var outbox []EmailOutbox
	db.Where("people_job_id = ?", j1.ID).Find(&outbox)
	var creds *EmailOutbox
	labels := map[string]EmailOutbox{}
	for i := range outbox {
		labels[outbox[i].Label] = outbox[i]
		if outbox[i].Sensitive {
			creds = &outbox[i]
		}
	}
	if creds == nil || creds.ToAddr != "asha.personal@example.org" || creds.EntityType != "user" || !strings.Contains(creds.HTMLBody, zohoPW) {
		t.Fatalf("sign-in details email missing or wrong: %+v", creds)
	}
	if before := labels["Before day 1"]; before.ToAddr != "asha.personal@example.org" || before.SendAfter == nil ||
		before.SendAfter.In(mustLoc(t, "Asia/Kolkata")).Format("2006-01-02 15:04") != mustDate(t, start).AddDate(0, 0, -3).Format("2006-01-02")+" 09:00" {
		t.Fatalf("before day 1 email: %+v", labels["Before day 1"])
	}
	if first := labels["First day"]; first.ToAddr != "asha.rao@kairvo.in" {
		t.Fatalf("first day email should go to the new mailbox: %+v", first)
	}
	if len(outbox) != 8 {
		t.Fatalf("want 8 joiner emails, got %d", len(outbox))
	}
	assertNotesClean(t, db, t1, zohoPW)

	// Delivery without SMTP skips due mail and wipes the sign-in details.
	a.deliverEmail(db)
	var wiped EmailOutbox
	db.Where("id = ?", creds.ID).Take(&wiped)
	if strings.Contains(wiped.HTMLBody, zohoPW) || strings.Contains(wiped.Body, zohoPW) {
		t.Fatal("sign-in details kept after the email was handled")
	}
	var future EmailOutbox
	db.Where("id = ?", labels["First day"].ID).Take(&future)
	if future.Status != "queued" {
		t.Fatalf("a scheduled email must wait for its time, got %s", future.Status)
	}

	// ---- Joiner without a mailbox: waits for the pasted Zoho password.
	t2, _ := newRequest("zoho_joiner", map[string]interface{}{
		"first_name": "Ravi", "last_name": "Teja", "personal_email": "ravi@example.org", "start_date": start,
		"department": "Application Development", "designation": "Engineer", "manager": "Chandu Chitikam <chandu.chitikam@kairvo.in>",
		"groups": []interface{}{}, "mailbox": false, "taskflow_role": "None"})
	a.runPeopleJobs(ctx, db)
	j2 := jobFor(t2)
	if j2.State != "waiting_password" || j2.ZohoUserID == "" {
		t.Fatalf("directory joiner should wait for the password: %+v %q", j2, j2.LastError)
	}
	var task WorkTask
	if db.Where("entity_id = ? AND title LIKE ?", t2, "Zoho: reset %").Take(&task).Error != nil {
		t.Fatal("no task to paste the Zoho password")
	}
	sealed, _ := a.sealSecret("Pasted-OTP-123")
	db.Model(&PeopleJob{}).Where("id = ?", j2.ID).Updates(map[string]interface{}{"zoho_password_sealed": sealed, "state": "queued"})
	a.runPeopleJobs(ctx, db)
	j2 = jobFor(t2)
	if j2.State != "done" || j2.TaskflowUserID != nil {
		t.Fatalf("directory joiner after the password: %+v %q", j2, j2.LastError)
	}
	var c2 EmailOutbox
	if db.Where("people_job_id = ? AND sensitive", j2.ID).Take(&c2).Error != nil || !strings.Contains(c2.HTMLBody, "Pasted-OTP-123") || strings.Contains(c2.HTMLBody, "TaskFlow (IT and service requests)") {
		t.Fatalf("directory joiner sign-in email: %+v", c2)
	}
	if work := fz.bodies["POST /directory/api/v2/orgs/600/users"]; len(work) != 1 || work[0]["users"].(map[string]interface{})["notify_mail"] != false {
		t.Fatalf("directory account create call: %v", work)
	}

	// ---- Leaver: the first joiner leaves today.
	yesterday := time.Now().In(mustLoc(t, "Asia/Kolkata")).AddDate(0, 0, -1).Format("2006-01-02")
	t3, _ := newRequest("zoho_leaver", map[string]interface{}{
		"person": "Asha Rao <asha.rao@kairvo.in>", "personal_email": "asha.personal@example.org", "last_day": yesterday,
		"handover_to": "Chandu Chitikam <chandu.chitikam@kairvo.in>", "device": "MacBook Air"})
	a.runPeopleJobs(ctx, db)
	j3 := jobFor(t3)
	if j3.State != "done" {
		t.Fatalf("leaver: %+v %q", j3, j3.LastError)
	}
	var disable map[string]interface{}
	for k, v := range fz.bodies {
		if strings.HasPrefix(k, "PUT /api/organization/900/accounts/") {
			disable = v[0]
		}
	}
	if disable["mode"] != "disableUser" || disable["zuid"] == nil {
		t.Fatalf("Zoho switch-off call: %v", disable)
	}
	if len(fz.members["7001"]) != 0 {
		t.Fatalf("leaver still in groups: %v", fz.members)
	}
	var active bool
	db.Table("users").Select("is_active").Where("id = ?", *j1.TaskflowUserID).Scan(&active)
	if active {
		t.Fatal("leaver's TaskFlow account still active")
	}
	var titles []string
	db.Model(&WorkTask{}).Where("entity_id = ?", t3).Pluck("title", &titles)
	if !containsPrefix(titles, "Hand asha.rao@kairvo.in's mail and files") || !containsPrefix(titles, "Collect the device: MacBook Air") {
		t.Fatalf("leaver tasks: %v", titles)
	}
	var leaverMail []EmailOutbox
	db.Where("people_job_id = ?", j3.ID).Find(&leaverMail)
	for _, m := range leaverMail {
		if m.Label != "Handover" && m.ToAddr != "asha.personal@example.org" {
			t.Fatalf("leaver email not sent to the personal email: %s -> %s", m.Label, m.ToAddr)
		}
	}
	if len(leaverMail) != 3 {
		t.Fatalf("want 3 leaver emails, got %d", len(leaverMail))
	}
}

func assertNotesClean(t *testing.T, db *gorm.DB, ticketID, secret string) {
	t.Helper()
	var notes []Conversation
	db.Where("entity_id = ? AND kind = 'note'", ticketID).Find(&notes)
	if len(notes) == 0 {
		t.Fatal("no progress note on the ticket")
	}
	found := false
	for _, n := range notes {
		if strings.Contains(n.Body, secret) || strings.Contains(n.Body, "at-e2e") {
			t.Fatal("a password or token reached a ticket note")
		}
		if strings.Contains(n.Body, "Zoho calls:") {
			found = true
		}
	}
	if !found {
		t.Fatal("no note lists the Zoho calls")
	}
}

func containsPrefix(list []string, prefix string) bool {
	for _, s := range list {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func mustDate(t *testing.T, d string) time.Time {
	t.Helper()
	v, err := time.Parse("2006-01-02", d)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
