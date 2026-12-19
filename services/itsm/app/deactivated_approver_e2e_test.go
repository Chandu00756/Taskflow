package app

// End-to-end check that a deactivated person stops being an approver: asking a
// group for approval skips them, deactivating someone takes them out of their
// groups and cancels their pending approvals. Skipped unless
// ITSM_E2E_DATABASE_URL points at a throwaway database (it drops and recreates
// the public schema):
//
//	ITSM_E2E_DATABASE_URL='postgres://postgres:pw@127.0.0.1:55439/itsm?sslmode=disable' go test ./app -run TestDeactivatedApproverE2E -v

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/chanduchitikam/task-management-system/pkg/auth"
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

func TestDeactivatedApproverE2E(t *testing.T) {
	logLevel := logger.Silent
	if os.Getenv("E2E_SQL_LOG") != "" {
		logLevel = logger.Error
	}
	dsn := os.Getenv("ITSM_E2E_DATABASE_URL")
	if dsn == "" {
		t.Skip("ITSM_E2E_DATABASE_URL not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "itsm_"}, Logger: logger.Default.LogMode(logLevel)})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		`DROP SCHEMA public CASCADE`, `CREATE SCHEMA public`,
		`CREATE TABLE IF NOT EXISTS organizations (id uuid PRIMARY KEY, name text NOT NULL, domain text, description text, created_at timestamptz DEFAULT now(), updated_at timestamptz DEFAULT now())`,
		`CREATE TABLE IF NOT EXISTS users (id uuid PRIMARY KEY, email text UNIQUE NOT NULL, username text UNIQUE NOT NULL, password text, full_name text,
			role text NOT NULL DEFAULT 'member', org_id uuid, must_change_password boolean DEFAULT false, has_logged_in boolean DEFAULT false,
			failed_login_attempts int DEFAULT 0, security_questions text, last_login timestamptz, created_at timestamptz DEFAULT now(), updated_at timestamptz DEFAULT now())`,
		// Owned by the notification service; the desk writes in-app notices to it.
		`CREATE TABLE IF NOT EXISTS notifications (id uuid PRIMARY KEY, user_id uuid NOT NULL, type text, title text, message text,
			read boolean DEFAULT false, metadata jsonb, created_at timestamptz DEFAULT now())`,
	} {
		must(t, db.Exec(s).Error)
	}
	must(t, EnsureSchema(db))

	jwt := auth.NewJWTManager("e2e-secret", time.Hour, time.Hour)
	a := New(db, jwt, Config{PublicURL: "https://desk.example", SecretKey: "e2e-secret"})
	a.mailMu.Lock() // keep the mail kicker out
	defer a.mailMu.Unlock()
	h := a.Handler()

	org := uuid.NewString()
	must(t, db.Exec(`INSERT INTO organizations (id, name) VALUES (?, ?)`, org, "Approvals E2E "+org[:8]).Error)
	must(t, db.Create(&Settings{OrgID: org, HelpdeskName: "Desk", TimeZone: "Asia/Kolkata", PrefixServiceRequest: "SR", PrefixIncident: "INC", PrefixChange: "CHN"}).Error)
	person := func(name, role string) string {
		id := uuid.NewString()
		must(t, db.Exec(`INSERT INTO users (id, email, username, password, full_name, role, org_id) VALUES (?, ?, ?, 'x', ?, ?, ?)`,
			id, name+"-"+org[:8]+"@example.com", name+org[:8], name, role, org).Error)
		must(t, db.Create(&Person{UserID: id, OrgID: org, IsAgent: true, RoleIDs: jsonOf([]string{}), TicketScope: "global"}).Error)
		return id
	}
	admin := person("admin", "org_admin")
	keeper := person("keeper", "member")
	leaver := person("leaver", "member")

	token, err := jwt.GenerateAccessToken(admin, "admin-"+org[:8]+"@example.com", "org_admin", org)
	must(t, err)
	call := func(method, path string, body interface{}) (int, map[string]interface{}) {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, "/api/v2"+path, &buf)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		out := map[string]interface{}{}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	cab := AgentGroup{Base: Base{OrgID: org}, Name: "Change Advisory Board", LeaderID: &leaver}
	must(t, db.Create(&cab).Error)
	for _, id := range []string{keeper, leaver} {
		must(t, db.Create(&GroupMember{GroupID: cab.ID, UserID: id, OrgID: org, Role: "member"}).Error)
	}
	newChange := func(n int64) Change {
		ch := Change{Base: Base{OrgID: org}, Number: n, Subject: "Change " + string(rune('A'+n)), Status: "planning", ApprovalStatus: "not_requested",
			RequesterID: &admin, AgentID: &admin, CreatedByID: admin}
		must(t, db.Create(&ch).Error)
		return ch
	}
	approvers := func(changeID, status string) map[string]bool {
		var ids []string
		db.Model(&Approval{}).Where("entity_type = 'change' AND entity_id = ? AND status = ?", changeID, status).Pluck("approver_id", &ids)
		out := map[string]bool{}
		for _, id := range ids {
			out[id] = true
		}
		return out
	}

	// 1. A person deactivated while still listed in the group is not asked to approve.
	must(t, db.Exec(`UPDATE users SET is_active = false WHERE id = ?`, leaver).Error)
	ch1 := newChange(1)
	if code, body := call("POST", "/changes/"+ch1.ID+"/approvals", map[string]interface{}{"group_id": cab.ID}); code != http.StatusOK {
		t.Fatalf("request approval from the group: %d %v", code, body)
	}
	got := approvers(ch1.ID, "requested")
	if !got[keeper] || got[leaver] || len(got) != 1 {
		t.Fatalf("group approval should ask only the active member, got %v", got)
	}

	// 2. Naming only deactivated people is refused instead of silently doing nothing.
	ch2 := newChange(2)
	if code, _ := call("POST", "/changes/"+ch2.ID+"/approvals", map[string]interface{}{"approver_ids": []string{leaver}}); code != http.StatusUnprocessableEntity && code != http.StatusBadRequest {
		t.Fatalf("approval from a deactivated person only: want a validation error, got %d", code)
	}

	// 3. Deactivating someone through the API takes them out of every group,
	//    clears group leadership and cancels their pending approvals.
	must(t, db.Exec(`UPDATE users SET is_active = true WHERE id = ?`, leaver).Error)
	a.Invalidate(leaver)
	ch3 := newChange(3)
	if code, body := call("POST", "/changes/"+ch3.ID+"/approvals", map[string]interface{}{"approver_ids": []string{keeper, leaver}}); code != http.StatusOK {
		t.Fatalf("request approval from two people: %d %v", code, body)
	}
	if got := approvers(ch3.ID, "requested"); !got[keeper] || !got[leaver] {
		t.Fatalf("both should be asked while active, got %v", got)
	}
	if code, body := call("POST", "/people/"+leaver+"/deactivate", nil); code != http.StatusOK {
		t.Fatalf("deactivate: %d %v", code, body)
	}
	var memberships int64
	db.Model(&GroupMember{}).Where("user_id = ?", leaver).Count(&memberships)
	if memberships != 0 {
		t.Fatalf("deactivated person still in %d group(s)", memberships)
	}
	var g AgentGroup
	must(t, db.Where("id = ?", cab.ID).Take(&g).Error)
	if g.LeaderID != nil {
		t.Fatalf("deactivated person still leads the group")
	}
	if got := approvers(ch3.ID, "requested"); got[leaver] || !got[keeper] {
		t.Fatalf("pending approval of the deactivated person should be cancelled, requested now %v", got)
	}
	if got := approvers(ch3.ID, "cancelled"); !got[leaver] {
		t.Fatalf("approval should be kept as cancelled, got %v", got)
	}
	var after Change
	must(t, db.Where("id = ?", ch3.ID).Take(&after).Error)
	if after.Status != "awaiting_approval" {
		t.Fatalf("change should still wait on the remaining approver, status %q", after.Status)
	}

	// 4. The remaining approver decides the change as usual.
	var ap Approval
	must(t, db.Where("entity_id = ? AND approver_id = ? AND status = 'requested'", ch3.ID, keeper).Take(&ap).Error)
	keeperToken, err := jwt.GenerateAccessToken(keeper, "keeper-"+org[:8]+"@example.com", "member", org)
	must(t, err)
	token = keeperToken
	if code, body := call("PUT", "/approvals/"+ap.ID, map[string]interface{}{"status": "approved", "remark": "ok"}); code != http.StatusOK {
		t.Fatalf("respond: %d %v", code, body)
	}
	must(t, db.Where("id = ?", ch3.ID).Take(&after).Error)
	if after.ApprovalStatus != "approved" {
		t.Fatalf("change approval status %q, want approved", after.ApprovalStatus)
	}
}
