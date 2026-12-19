package app

// Joiners and leavers, run by TaskFlow against Zoho.
//
// A catalog item can be marked as the "Zoho joiner" or "Zoho leaver" request.
// Its form reads the organization's Zoho copy (departments, job titles, people,
// locations and groups; zoho.go), it must need approval, and once the request
// is approved the worker runs it as a PeopleJob:
//
// Joiner: create firstname.lastname@<domain> in Zoho (with a Zoho Mail mailbox
// and its one-time password when the form asks for one; otherwise a Directory
// account, whose one-time password an agent copies from the Zoho console and
// pastes on the ticket), set job title, manager, department, time zone, start
// date, location and groups, create the TaskFlow account (same email, its own
// one-time password), email the sign-in details to the personal email, and
// schedule the onboarding emails (onboarding_mail.go).
//
// Leaver: at the end of the last day, switch off the Zoho account (Zoho Mail
// "disable user", which blocks sign-in to every Zoho service), take the person
// out of their Zoho groups, switch off the TaskFlow account, and send the
// leaver emails to the personal email.
//
// Anything Zoho refuses becomes a task on the ticket saying what to do by hand,
// so a request never gets stuck. Every run writes one private note listing what
// was done and every Zoho call (method, path, status). Passwords never appear in
// notes, logs or API answers; the Zoho one-time password is kept sealed only
// until the sign-in details email is queued, and that email's text is wiped
// after it is sent.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/chanduchitikam/task-management-system/pkg/auth"
	"github.com/chanduchitikam/task-management-system/pkg/mailer"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// PeopleJob is one approved joiner or leaver request being carried out.
type PeopleJob struct {
	Base
	TicketID           string         `gorm:"type:uuid;index;not null" json:"ticket_id"`
	RequestedItemID    string         `gorm:"type:uuid;uniqueIndex;not null" json:"requested_item_id"`
	Kind               string         `gorm:"not null" json:"kind"` // joiner | leaver
	State              string         `gorm:"index" json:"state"`   // queued | running | waiting_password | waiting_date | done | failed | cancelled
	Step               string         `json:"step"`                 // last finished step
	WorkEmail          string         `json:"work_email"`
	PersonalEmail      string         `json:"personal_email"`
	Mailbox            bool           `json:"mailbox"`
	ZohoUserID         string         `json:"zoho_user_id"`
	MailAccountID      string         `json:"-"`
	ZUID               string         `json:"-"`
	ZohoPasswordSealed string         `gorm:"type:text" json:"-"`
	TaskflowUserID     *string        `gorm:"type:uuid" json:"taskflow_user_id"`
	AccountReadyAt     *time.Time     `json:"account_ready_at"`
	RunAfter           *time.Time     `gorm:"index" json:"run_after"`
	Attempts           int            `json:"attempts"`
	LastError          string         `gorm:"type:text" json:"last_error"`
	Vars               datatypes.JSON `json:"-"` // placeholder values for its emails
	Log                datatypes.JSON `json:"log"`
}

type jobLogLine struct {
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

// Field names the joiner and leaver forms must have (zoho.go fills the choices).
var joinerFields = []CatalogField{
	{Name: "first_name", Label: "First name", Type: "text", Required: true},
	{Name: "last_name", Label: "Last name", Type: "text", Required: true},
	{Name: "personal_email", Label: "Personal email (for onboarding emails)", Type: "text", Required: true},
	{Name: "start_date", Label: "Start date", Type: "date", Required: true},
	{Name: "department", Label: "Department", Type: "dropdown", Required: true, Source: "zoho_department"},
	{Name: "designation", Label: "Job title", Type: "dropdown", Required: true, Source: "zoho_designation"},
	{Name: "manager", Label: "Manager", Type: "dropdown", Required: true, Source: "zoho_user"},
	{Name: "work_location", Label: "Work location", Type: "dropdown", Source: "zoho_location"},
	{Name: "groups", Label: "Access groups", Type: "checklist", Source: "zoho_group"},
	{Name: "mailbox", Label: "Give a Zoho Mail mailbox (uses a paid licence)", Type: "checkbox"},
	{Name: "taskflow_role", Label: "TaskFlow access", Type: "dropdown", Required: true, Choices: []string{"Requester", "Agent", "None"}},
}

var leaverFields = []CatalogField{
	{Name: "person", Label: "Person leaving", Type: "dropdown", Required: true, Source: "zoho_user"},
	{Name: "personal_email", Label: "Their personal email (for leaver emails)", Type: "text", Required: true},
	{Name: "last_day", Label: "Last working day", Type: "date", Required: true},
	{Name: "handover_to", Label: "Hand mail and files to", Type: "dropdown", Required: true, Source: "zoho_user"},
	{Name: "device", Label: "Company device to collect", Type: "text"},
}

// automationFields lists the fields an automation needs; empty for plain items.
func automationFields(automation string) []CatalogField {
	switch automation {
	case "zoho_joiner":
		return joinerFields
	case "zoho_leaver":
		return leaverFields
	}
	return nil
}

// checkAutomationForm reports what a catalog item's form lacks for its automation.
func checkAutomationForm(automation string, approval bool, defs []CatalogField) map[string]string {
	errs := map[string]string{}
	need := automationFields(automation)
	if need == nil {
		return errs
	}
	if !approval {
		errs["approval_required"] = "must be on: Zoho accounts are only created or switched off after approval"
	}
	have := map[string]CatalogField{}
	for _, f := range defs {
		have[f.Name] = f
	}
	missing := []string{}
	for _, f := range need {
		got, ok := have[f.Name]
		if !ok || (f.Source != "" && got.Source != f.Source) {
			missing = append(missing, f.Name)
		}
	}
	if len(missing) > 0 {
		errs["fields"] = "the form needs these fields (use the standard form): " + strings.Join(missing, ", ")
	}
	return errs
}

// ---------------------------------------------------------------- form choices

// userChoice is how a Zoho person appears in a dropdown.
func userChoice(name, email string) string { return name + " <" + email + ">" }

var choiceEmailRe = regexp.MustCompile(`<([^<>\s]+@[^<>\s]+)>\s*$`)

// parseUserChoice reads "Name <email>" (or a bare email) back.
func parseUserChoice(v string) (name, email string) {
	v = strings.TrimSpace(v)
	if m := choiceEmailRe.FindStringSubmatch(v); m != nil {
		return strings.TrimSpace(strings.TrimSuffix(v, m[0])), strings.ToLower(m[1])
	}
	if validEmail(v) {
		return "", strings.ToLower(v)
	}
	return v, ""
}

// fillZohoChoices sets the choices of fields that read the Zoho copy.
func fillZohoChoices(db *gorm.DB, orgID string, defs []CatalogField) []CatalogField {
	cache := map[string][]string{}
	for i, f := range defs {
		if !strings.HasPrefix(f.Source, "zoho_") {
			continue
		}
		kind := strings.TrimPrefix(f.Source, "zoho_")
		if _, ok := cache[kind]; !ok {
			list := []string{}
			for _, o := range zohoObjects(db, orgID, kind) {
				if kind == "user" {
					if o.Email != "" {
						list = append(list, userChoice(o.Name, o.Email))
					}
					continue
				}
				list = append(list, o.Name)
			}
			cache[kind] = list
		}
		defs[i].Choices = cache[kind]
	}
	return defs
}

// ---------------------------------------------------------------- names

var nonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// accentFold maps common accented Latin letters to plain ones.
var accentFold = strings.NewReplacer(
	"à", "a", "á", "a", "â", "a", "ã", "a", "ä", "a", "å", "a", "ā", "a", "ç", "c", "è", "e", "é", "e", "ê", "e", "ë", "e", "ē", "e",
	"ì", "i", "í", "i", "î", "i", "ï", "i", "ī", "i", "ñ", "n", "ò", "o", "ó", "o", "ô", "o", "õ", "o", "ö", "o", "ø", "o", "ō", "o",
	"ù", "u", "ú", "u", "û", "u", "ü", "u", "ū", "u", "ý", "y", "ÿ", "y", "ß", "ss", "æ", "ae", "œ", "oe")

// emailPart turns a name into the letters of an email address ("Rao-Reddy" -> "raoreddy").
func emailPart(name string) string {
	return nonAlnum.ReplaceAllString(accentFold.Replace(strings.ToLower(strings.TrimSpace(name))), "")
}

// workEmailFor is firstname.lastname@domain.
func workEmailFor(first, last, domain string) string {
	f, l := emailPart(first), emailPart(last)
	if f == "" {
		return ""
	}
	if l == "" {
		return f + "@" + domain
	}
	return f + "." + l + "@" + domain
}

// zohoOneTimePassword meets Zoho's rules (upper, lower, digit, special, 12+).
func zohoOneTimePassword() string {
	return randomFrom("ABCDEFGHJKLMNPQRSTUVWXYZ", 3) + randomFrom("abcdefghijkmnopqrstuvwxyz", 5) +
		randomFrom("23456789", 3) + randomFrom("!@#$%*", 2) + randomFrom(passwordAlphabet, 3)
}

// ---------------------------------------------------------------- job creation

type jobFields map[string]interface{}

func (f jobFields) str(k string) string {
	if v, ok := f[k]; ok && v != nil {
		return strings.TrimSpace(fmt.Sprint(v))
	}
	return ""
}

func (f jobFields) bool(k string) bool {
	v, _ := f[k].(bool)
	return v
}

func (f jobFields) list(k string) []string {
	out := []string{}
	switch v := f[k].(type) {
	case []interface{}:
		for _, x := range v {
			if s := strings.TrimSpace(fmt.Sprint(x)); s != "" {
				out = append(out, s)
			}
		}
	case string:
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func orgLocation(s *Settings) *time.Location {
	if s != nil && s.TimeZone != "" {
		if loc, err := time.LoadLocation(s.TimeZone); err == nil {
			return loc
		}
	}
	return time.UTC
}

func niceDate(date string, loc *time.Location) string {
	d, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(date), loc)
	if err != nil {
		return date
	}
	return d.Format("2 January 2006")
}

// discoverPeopleJobs starts a job for every approved joiner or leaver request without one.
func (a *App) discoverPeopleJobs(db *gorm.DB) {
	// A run that crashed is picked up again.
	db.Model(&PeopleJob{}).Where("state = 'running' AND updated_at < ?", now().Add(-15*time.Minute)).Update("state", "queued")
	var rows []struct {
		ID          string
		OrgID       string
		TicketID    string
		Automation  string
		FieldValues datatypes.JSON
	}
	db.Raw(`SELECT ri.id, ri.org_id, ri.ticket_id, ci.automation, ri.field_values
		FROM itsm_requested_items ri JOIN itsm_catalog_items ci ON ci.id = ri.item_id
		WHERE ri.stage = 'in_progress' AND ci.automation IN ('zoho_joiner', 'zoho_leaver')
			AND NOT EXISTS (SELECT 1 FROM itsm_people_jobs j WHERE j.requested_item_id = ri.id)
		ORDER BY ri.created_at LIMIT 50`).Scan(&rows)
	for _, r := range rows {
		var f jobFields
		_ = json.Unmarshal(r.FieldValues, &f)
		a.startPeopleJob(db, r.OrgID, r.TicketID, r.ID, strings.TrimPrefix(r.Automation, "zoho_"), f)
	}
}

func (a *App) startPeopleJob(db *gorm.DB, orgID, ticketID, riID, kind string, f jobFields) {
	s := a.settingsFor(db, orgID)
	loc := orgLocation(s)
	conn, _ := zohoConnectionFor(db, orgID)
	domain, dc := "", "in"
	if conn != nil {
		domain, dc = conn.MailDomain, conn.DataCenter
	}
	vars := map[string]string{
		"org_name": orgDisplayName(db, orgID, s), "taskflow_url": strings.TrimRight(a.Cfg.PublicURL, "/"),
		"zoho_signin_url": "https://accounts.zoho." + dc, "personal_email": strings.ToLower(f.str("personal_email")),
	}
	job := PeopleJob{Base: Base{OrgID: orgID}, TicketID: ticketID, RequestedItemID: riID, Kind: kind, State: "queued",
		PersonalEmail: vars["personal_email"], Log: jsonOf([]jobLogLine{})}
	t := now()
	job.RunAfter = &t
	if kind == "joiner" {
		first, last := f.str("first_name"), f.str("last_name")
		job.WorkEmail = workEmailFor(first, last, domain)
		job.Mailbox = f.bool("mailbox")
		mName, mEmail := parseUserChoice(f.str("manager"))
		vars["first_name"], vars["last_name"], vars["full_name"] = first, last, strings.TrimSpace(first+" "+last)
		vars["work_email"], vars["job_title"], vars["department"] = job.WorkEmail, f.str("designation"), f.str("department")
		vars["manager_name"], vars["manager_email"] = mName, mEmail
		vars["start_date"] = niceDate(f.str("start_date"), loc)
		vars["has_mailbox"] = map[bool]string{true: "yes", false: "no"}[job.Mailbox]
		vars["has_taskflow"] = map[bool]string{true: "no", false: "yes"}[strings.EqualFold(f.str("taskflow_role"), "none") || f.str("taskflow_role") == ""]
	} else {
		pName, pEmail := parseUserChoice(f.str("person"))
		hName, hEmail := parseUserChoice(f.str("handover_to"))
		job.WorkEmail = pEmail
		first := pName
		var o ZohoObject
		if db.Where("org_id = ? AND kind = 'user' AND LOWER(email) = ?", orgID, pEmail).Take(&o).Error == nil {
			var ex map[string]interface{}
			_ = json.Unmarshal(o.Extra, &ex)
			if fn, _ := ex["first_name"].(string); fn != "" {
				first = fn
			}
		}
		if i := strings.Index(first, " "); i > 0 {
			first = first[:i]
		}
		vars["first_name"], vars["full_name"], vars["work_email"] = first, pName, pEmail
		vars["handover_name"], vars["handover_email"] = hName, hEmail
		vars["last_day"] = niceDate(f.str("last_day"), loc)
		// Switched off at the end of the last day.
		if d, err := time.ParseInLocation("2006-01-02", f.str("last_day"), loc); err == nil {
			end := d.Add(23*time.Hour + 30*time.Minute).UTC()
			if end.After(t) {
				job.RunAfter, job.State = &end, "waiting_date"
			}
		}
	}
	job.Vars = jsonOf(vars)
	job.Log = jsonOf([]jobLogLine{{At: t, Text: "Request approved; " + kind + " automation started."}})
	if err := db.Create(&job).Error; err != nil {
		return // another worker made it first
	}
	// Emails that hang on approval or on a date are scheduled now.
	ensureOnboardingEmails(db, orgID)
	var emails []OnboardingEmail
	db.Where("org_id = ? AND flow = ? AND enabled AND anchor <> 'account_ready'", orgID, kind).Order("position").Find(&emails)
	date := f.str("start_date")
	if kind == "leaver" {
		date = f.str("last_day")
	}
	for _, e := range emails {
		if at, ok := onboardingSendAt(e, &t, date, loc, t); ok {
			a.queueOnboarding(db, &job, e, vars, at, nil)
		}
	}
	a.jobNote(db, &job, "**"+titleCase(kind)+" automation started** after approval.", nil)
}

// orgDisplayName is the organization's own name ("Kairvo"), not its help desk's.
func orgDisplayName(db *gorm.DB, orgID string, s *Settings) string {
	var name string
	db.Table("organizations").Select("name").Where("id = ?", orgID).Scan(&name)
	if strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	return s.HelpdeskName
}

// queueOnboarding fills in one email for a job and queues it for its time.
func (a *App) queueOnboarding(db *gorm.DB, job *PeopleJob, e OnboardingEmail, vars map[string]string, at time.Time, details []mailer.Detail) bool {
	var n int64
	db.Model(&EmailOutbox{}).Where("people_job_id = ? AND template_id = ?", job.ID, e.ID).Count(&n)
	if n > 0 {
		return false
	}
	to := ""
	switch e.Recipient {
	case "personal":
		to = job.PersonalEmail
	case "work":
		to = job.WorkEmail
		if job.Kind == "joiner" && !job.Mailbox {
			to = job.PersonalEmail // no mailbox to read it in
		}
	case "manager":
		to = vars["manager_email"]
	case "handover":
		to = vars["handover_email"]
	}
	if !validEmail(to) {
		return false
	}
	subject, l := a.onboardingLayout(db, job.OrgID, e, vars, details)
	entityType, entityID := "ticket", job.TicketID
	if e.Credentials {
		entityType = "user" // account emails go first when the daily allowance runs low
	}
	tid := e.ID
	jid := job.ID
	at = at.UTC()
	// Body keeps the plain text (with the details) so a scheduled email can be edited on its ticket.
	text := onboardingText(e.Body, vars)
	for _, d := range details {
		text += "\n\n" + d.Label + ": " + d.Value
	}
	db.Create(&EmailOutbox{Base: Base{OrgID: job.OrgID}, ToAddr: to, Subject: truncate(subject, 250), Body: text,
		HTMLBody: mailer.RenderHTML(l), Status: "queued", EntityType: entityType, EntityID: entityID,
		SendAfter: &at, Sensitive: e.Credentials, Label: e.Name, Heading: l.Title, PeopleJobID: &jid, TemplateID: &tid})
	if !at.After(now()) {
		a.kickMail()
	}
	return true
}

// ---------------------------------------------------------------- notes and tasks

func (a *App) jobActor(db *gorm.DB, job *PeopleJob) string {
	var t Ticket
	if db.Select("responder_id, created_by_id").Where("id = ?", job.TicketID).Take(&t).Error == nil {
		if t.ResponderID != nil {
			return *t.ResponderID
		}
		return t.CreatedByID
	}
	return ""
}

// jobNote writes one private note on the ticket.
func (a *App) jobNote(db *gorm.DB, job *PeopleJob, body string, calls []zohoCall) {
	if len(calls) > 0 {
		lines := []string{body, "", "Zoho calls:"}
		for _, c := range calls {
			lines = append(lines, "- "+c.String())
		}
		body = strings.Join(lines, "\n")
	}
	db.Create(&Conversation{Base: Base{OrgID: job.OrgID}, EntityType: "ticket", EntityID: job.TicketID, Body: body,
		Private: true, Kind: "note", UserID: a.jobActor(db, job), ToEmails: jsonOf([]string{}), CCEmails: jsonOf([]string{}), AttachmentIDs: jsonOf([]string{})})
}

// jobTask adds an open task to the ticket unless one with the same title exists.
func (a *App) jobTask(db *gorm.DB, job *PeopleJob, title, description string, due *time.Time) {
	var n int64
	db.Model(&WorkTask{}).Where("org_id = ? AND entity_type = 'ticket' AND entity_id = ? AND title = ?", job.OrgID, job.TicketID, title).Count(&n)
	if n > 0 {
		return
	}
	var t Ticket
	db.Select("responder_id, group_id").Where("id = ?", job.TicketID).Take(&t)
	db.Create(&WorkTask{Base: Base{OrgID: job.OrgID}, EntityType: "ticket", EntityID: job.TicketID, Title: truncate(title, 250),
		Description: description, Status: "open", DueDate: due, AgentID: t.ResponderID, GroupID: t.GroupID, CreatedByID: a.jobActor(db, job)})
}

func (job *PeopleJob) addLog(text string) {
	var lines []jobLogLine
	_ = json.Unmarshal(job.Log, &lines)
	lines = append(lines, jobLogLine{At: now(), Text: text})
	if len(lines) > 100 {
		lines = lines[len(lines)-100:]
	}
	job.Log = jsonOf(lines)
}

// ---------------------------------------------------------------- running

var peopleRunMu sync.Mutex

// runPeopleJobs runs from the worker and after an agent action.
func (a *App) runPeopleJobs(ctx context.Context, db *gorm.DB) {
	peopleRunMu.Lock()
	defer peopleRunMu.Unlock()
	a.discoverPeopleJobs(db)
	// Leavers whose last day has ended join the queue.
	db.Model(&PeopleJob{}).Where("state = 'waiting_date' AND run_after <= ?", now()).Update("state", "queued")
	var jobs []PeopleJob
	db.Where("state = 'queued' AND (run_after IS NULL OR run_after <= ?)", now()).Order("created_at").Limit(10).Find(&jobs)
	for i := range jobs {
		a.runPeopleJob(ctx, db, &jobs[i])
	}
}

// kickPeople runs the queue soon, outside the request.
func (a *App) kickPeople() {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		a.runPeopleJobs(ctx, a.DB.WithContext(ctx))
	}()
}

// errJobWait stops a run that has to wait (for a password or for Zoho to catch up).
var errJobWait = errors.New("waiting")

func (a *App) runPeopleJob(ctx context.Context, db *gorm.DB, job *PeopleJob) {
	res := db.Model(&PeopleJob{}).Where("id = ? AND state = 'queued'", job.ID).Updates(map[string]interface{}{"state": "running", "updated_at": now()})
	if res.RowsAffected == 0 {
		return
	}
	job.State = "running"
	var ri RequestedItem
	if db.Where("id = ?", job.RequestedItemID).Take(&ri).Error != nil || ri.Stage == "cancelled" {
		a.finishJob(db, job, "cancelled", "The request was cancelled; nothing more was done.", nil)
		return
	}
	var f jobFields
	_ = json.Unmarshal(ri.FieldValues, &f)
	var vars map[string]string
	_ = json.Unmarshal(job.Vars, &vars)
	z, err := a.zohoClient(db, job.OrgID)
	if err != nil {
		a.failJob(db, job, err, nil, false)
		return
	}
	var done []string
	if job.Kind == "joiner" {
		done, err = a.runJoiner(ctx, db, z, job, f, vars)
	} else {
		done, err = a.runLeaver(ctx, db, z, job, f, vars)
	}
	switch {
	case errors.Is(err, errJobWait):
		db.Save(job)
		if len(done) > 0 {
			a.jobNote(db, job, strings.Join(done, "\n"), z.Calls)
		}
	case err != nil:
		if len(done) > 0 {
			a.jobNote(db, job, strings.Join(done, "\n"), nil)
		}
		var ze *ZohoError
		retry := !errors.As(err, &ze) || (!ze.Scope && (ze.Status == 0 || ze.Status >= 500 || ze.Status == 429))
		a.failJob(db, job, err, z.Calls, retry)
	default:
		a.finishJob(db, job, "done", strings.Join(done, "\n"), z.Calls)
	}
}

func (a *App) finishJob(db *gorm.DB, job *PeopleJob, state, summary string, calls []zohoCall) {
	job.State, job.LastError = state, ""
	job.addLog(titleCase(job.Kind) + " automation " + state + ".")
	db.Save(job)
	if summary != "" {
		head := map[string]string{"done": "**" + titleCase(job.Kind) + " automation finished.**", "cancelled": "**" + titleCase(job.Kind) + " automation stopped.**"}[state]
		a.jobNote(db, job, head+"\n\n"+summary, calls)
	}
	if state == "cancelled" {
		cancelJobEmails(db, job.ID)
	}
	recordActivity(db, job.OrgID, "ticket", job.TicketID, nil, "automation", job.Kind+" automation "+state, nil)
}

func (a *App) failJob(db *gorm.DB, job *PeopleJob, err error, calls []zohoCall, retry bool) {
	job.Attempts++
	job.LastError = truncate(err.Error(), 1000)
	if retry && job.Attempts < 6 {
		next := now().Add(time.Duration(1<<job.Attempts) * time.Minute)
		job.State, job.RunAfter = "queued", &next
		job.addLog("Will try again: " + job.LastError)
		db.Save(job)
		return
	}
	job.State = "failed"
	job.addLog("Stopped: " + job.LastError)
	db.Save(job)
	a.jobNote(db, job, "**"+titleCase(job.Kind)+" automation stopped.** "+job.LastError+"\n\nFix the cause, then use Retry on the ticket.", calls)
	recordActivity(db, job.OrgID, "ticket", job.TicketID, nil, "automation", job.Kind+" automation failed", nil)
}

func cancelJobEmails(db *gorm.DB, jobID string) {
	db.Model(&EmailOutbox{}).Where("people_job_id = ? AND status = 'queued'", jobID).Updates(map[string]interface{}{
		"status": "cancelled", "updated_at": now()})
	db.Model(&EmailOutbox{}).Where("people_job_id = ? AND sensitive AND status = 'cancelled'", jobID).Updates(map[string]interface{}{
		"body": sensitiveRemoved, "html_body": sensitiveRemoved})
}

// ---------------------------------------------------------------- joiner

func (a *App) runJoiner(ctx context.Context, db *gorm.DB, z *zohoClient, job *PeopleJob, f jobFields, vars map[string]string) ([]string, error) {
	done := []string{}
	if z.conn.MailDomain == "" {
		return done, errors.New("set the mail domain in Admin > Integrations > Zoho first")
	}
	first, last := f.str("first_name"), f.str("last_name")
	if job.WorkEmail == "" {
		job.WorkEmail = workEmailFor(first, last, z.conn.MailDomain)
		vars["work_email"] = job.WorkEmail
		job.Vars = jsonOf(vars)
	}
	if job.WorkEmail == "" {
		return done, errors.New("the first name has no letters to make an email address from")
	}
	loc := orgLocation(a.settingsFor(db, job.OrgID))
	tz := loc.String()
	if l := objectByName(db, job.OrgID, "location", f.str("work_location")); l != nil {
		var ex map[string]interface{}
		_ = json.Unmarshal(l.Extra, &ex)
		if v, _ := ex["time_zone"].(string); v != "" {
			tz = v
		}
	}

	// 1. The Zoho account (and mailbox).
	if job.ZohoUserID == "" {
		users, err := listAll[zohoUser](ctx, z, "/users", "users")
		if err != nil {
			return done, err
		}
		for _, u := range users {
			if u.email() == job.WorkEmail {
				if job.Step != "mailbox_requested" && job.Step != "account_requested" {
					return done, fmt.Errorf("%s already exists in Zoho. Change the name on the request, or finish this joiner by hand", job.WorkEmail)
				}
				job.ZohoUserID, job.ZUID = u.UserID.String(), u.ZUID.String()
			}
		}
	}
	if job.ZohoUserID == "" {
		if job.Mailbox {
			if z.conn.MailZOID == "" {
				_ = z.discover(ctx)
				if z.conn.MailZOID != "" {
					db.Model(&ZohoConnection{}).Where("org_id = ?", job.OrgID).Update("mail_zoid", z.conn.MailZOID)
				}
			}
			if z.conn.MailZOID == "" {
				return done, errors.New("Zoho Mail is not reachable with the current connection. Connect Zoho again and approve the Zoho Mail permissions, or untick the mailbox on the request")
			}
			if job.Step != "mailbox_requested" {
				pw := zohoOneTimePassword()
				country := "us"
				if strings.HasPrefix(tz, "Asia/Kolkata") || strings.HasPrefix(tz, "Asia/Calcutta") {
					country = "in"
				}
				var out struct {
					Data struct {
						AccountID json.Number `json:"accountId"`
						ZUID      json.Number `json:"zuid"`
					} `json:"data"`
				}
				job.Step = "mailbox_requested"
				db.Save(job)
				err := z.mail(ctx, http.MethodPost, "/organization/"+z.conn.MailZOID+"/accounts", map[string]interface{}{
					"primaryEmailAddress": job.WorkEmail, "password": pw, "oneTimePassword": true,
					"firstName": first, "lastName": last, "displayName": strings.TrimSpace(first + " " + last),
					"role": "member", "country": country, "language": "en", "timeZone": tz,
				}, &out)
				if err != nil {
					job.Step = ""
					return done, err
				}
				sealed, serr := a.sealSecret(pw)
				if serr != nil {
					return done, serr
				}
				job.ZohoPasswordSealed, job.MailAccountID, job.ZUID = sealed, out.Data.AccountID.String(), out.Data.ZUID.String()
				done = append(done, "- Created the Zoho account and mailbox "+job.WorkEmail+" (one Zoho Mail licence).")
				job.addLog("Zoho account and mailbox created: " + job.WorkEmail)
				db.Save(job)
			}
			// Zoho Directory lists the new person shortly after.
			users, err := listAll[zohoUser](ctx, z, "/users", "users")
			if err != nil {
				return done, err
			}
			for _, u := range users {
				if u.email() == job.WorkEmail {
					job.ZohoUserID = u.UserID.String()
				}
			}
			if job.ZohoUserID == "" {
				next := now().Add(time.Minute)
				job.State, job.RunAfter = "queued", &next
				return done, errJobWait
			}
		} else {
			job.Step = "account_requested"
			db.Save(job)
			var out map[string]json.RawMessage
			body := map[string]interface{}{"users": map[string]interface{}{
				"first_name": first, "last_name": last, "emails": []map[string]string{{"email_id": job.WorkEmail}},
				"timezone": tz, "date_of_joining": f.str("start_date"), "notify_mail": false,
			}}
			if err := z.dir(ctx, http.MethodPost, "/users", body, &out); err != nil {
				job.Step = ""
				return done, err
			}
			job.ZohoUserID = createdUserID(out)
			if job.ZohoUserID == "" {
				users, err := listAll[zohoUser](ctx, z, "/users", "users")
				if err != nil {
					return done, err
				}
				for _, u := range users {
					if u.email() == job.WorkEmail {
						job.ZohoUserID = u.UserID.String()
					}
				}
			}
			if job.ZohoUserID == "" {
				return done, errors.New("Zoho accepted the new account but did not say its id")
			}
			done = append(done, "- Created the Zoho account "+job.WorkEmail+" (no mailbox, no licence).")
			job.addLog("Zoho account created: " + job.WorkEmail)
		}
	}
	if job.ZohoUserID != "" && oneOf(job.Step, "", "mailbox_requested", "account_requested") {
		job.Step = "zoho_account"
		db.Save(job)
	}

	// 2. Profile: job title, manager, department, time zone, start date, location.
	if job.Step == "zoho_account" {
		profile := map[string]interface{}{"timezone": tz}
		missing := []string{}
		if o := objectByName(db, job.OrgID, "designation", f.str("designation")); o != nil {
			profile["designation_id"] = o.ZohoID
		} else if f.str("designation") != "" {
			missing = append(missing, "job title "+f.str("designation"))
		}
		if _, mEmail := parseUserChoice(f.str("manager")); mEmail != "" {
			if o := objectByEmail(db, job.OrgID, mEmail); o != nil {
				profile["reporting_to"] = o.ZohoID
			} else {
				missing = append(missing, "manager "+mEmail)
			}
		}
		if o := objectByName(db, job.OrgID, "department", f.str("department")); o != nil {
			profile["department_id"] = o.ZohoID
		} else if f.str("department") != "" {
			missing = append(missing, "department "+f.str("department"))
		}
		if f.str("start_date") != "" {
			profile["date_of_joining"] = f.str("start_date")
		}
		if l := f.str("work_location"); l != "" {
			if objectByName(db, job.OrgID, "location", l) != nil {
				profile["work_location"] = l
			} else {
				missing = append(missing, "location "+l)
			}
		}
		if err := z.dir(ctx, http.MethodPut, "/users/"+job.ZohoUserID, map[string]interface{}{"users": profile}, nil); err != nil {
			a.jobTask(db, job, "Zoho: set "+job.WorkEmail+"'s job title, manager, department and location by hand",
				"Zoho refused the update: "+err.Error(), nil)
			done = append(done, "- Zoho refused the profile update; a task was added to do it by hand.")
		} else {
			done = append(done, "- Set the Zoho profile: job title, manager, department, time zone, start date and location.")
		}
		if len(missing) > 0 {
			a.jobTask(db, job, "Zoho: check "+job.WorkEmail+"'s profile ("+strings.Join(missing, ", ")+")",
				"These values from the request are no longer in Zoho, so they were not set.", nil)
		}
		job.Step = "profile"
		db.Save(job)
	}

	// 3. Groups.
	if job.Step == "profile" {
		added, failed := []string{}, []string{}
		for _, g := range f.list("groups") {
			o := objectByName(db, job.OrgID, "group", g)
			if o == nil {
				o = objectByName(db, job.OrgID, "department", g)
			}
			if o == nil {
				failed = append(failed, g+" (not in Zoho)")
				continue
			}
			err := z.dir(ctx, http.MethodPost, "/groups/"+o.ZohoID+"/members", map[string]interface{}{
				"members": []map[string]interface{}{{"user_id": job.ZohoUserID, "member_role": 0}}}, nil)
			if err != nil {
				failed = append(failed, g)
				continue
			}
			added = append(added, g)
		}
		if len(added) > 0 {
			done = append(done, "- Added to Zoho groups: "+strings.Join(added, ", ")+".")
		}
		if len(failed) > 0 {
			a.jobTask(db, job, "Zoho: add "+job.WorkEmail+" to "+strings.Join(failed, ", "), "Zoho refused these groups; add them in the Zoho admin console.", nil)
			done = append(done, "- Could not add to: "+strings.Join(failed, ", ")+" (task added).")
		}
		job.Step = "groups"
		db.Save(job)
	}

	// 4. The Zoho one-time password.
	if job.Step == "groups" {
		if job.ZohoPasswordSealed == "" {
			job.State = "waiting_password"
			a.jobTask(db, job, "Zoho: reset "+job.WorkEmail+"'s password and paste the one-time password on this ticket",
				"In the Zoho admin console open Users, then "+job.WorkEmail+", choose Reset password and copy the one-time password Zoho shows. "+
					"Paste it in the Joiner automation box on this ticket. TaskFlow then sends the sign-in details to "+job.PersonalEmail+".", nil)
			done = append(done, "- Waiting for the Zoho one-time password (task added).")
			job.addLog("Waiting for the Zoho one-time password.")
			return done, errJobWait
		}
		job.Step = "password"
		db.Save(job)
	}

	// 5. TaskFlow account, 6. sign-in details email.
	if job.Step == "password" {
		zohoPW, err := a.openSecret(job.ZohoPasswordSealed)
		if err != nil {
			job.ZohoPasswordSealed, job.Step, job.State = "", "groups", "waiting_password"
			return done, errJobWait
		}
		details := []mailer.Detail{{Label: "Work email", Value: job.WorkEmail}, {Label: "Zoho sign-in", Value: vars["zoho_signin_url"]},
			{Label: "Zoho one-time password", Value: zohoPW}}
		role := strings.ToLower(f.str("taskflow_role"))
		if role != "none" && role != "" {
			tfPW, note, err := a.taskflowAccountFor(db, job, first, last, role == "agent")
			if err != nil {
				return done, err
			}
			done = append(done, note)
			if tfPW != "" {
				details = append(details, mailer.Detail{Label: "TaskFlow", Value: vars["taskflow_url"]},
					mailer.Detail{Label: "TaskFlow one-time password", Value: tfPW})
			}
		}
		t := now()
		job.AccountReadyAt = &t
		ensureOnboardingEmails(db, job.OrgID)
		var emails []OnboardingEmail
		db.Where("org_id = ? AND flow = 'joiner' AND enabled AND anchor = 'account_ready'", job.OrgID).Order("position").Find(&emails)
		sent := false
		for _, e := range emails {
			at, _ := onboardingSendAt(e, &t, "", time.UTC, t)
			var d []mailer.Detail
			if e.Credentials {
				d = details
			}
			if a.queueOnboarding(db, job, e, vars, at, d) && e.Credentials {
				sent = true
			}
		}
		if !sent {
			a.jobTask(db, job, "Send "+job.WorkEmail+"'s sign-in details by hand",
				"No enabled sign-in details email was found (Admin > Onboarding emails), so the passwords were not sent.", nil)
		} else {
			done = append(done, "- Queued the sign-in details email to "+job.PersonalEmail+" (its text is removed after sending).")
		}
		job.ZohoPasswordSealed = "" // no longer kept
		job.Step = "credentials"
		db.Save(job)
	}
	if job.Step == "credentials" {
		job.Step = "done"
		done = append(done, "- Onboarding emails are scheduled; see the Joiner automation box.")
	}
	return done, nil
}

// taskflowAccountFor creates the joiner's TaskFlow account, or gives a fresh
// one-time password to the one this job created earlier.
func (a *App) taskflowAccountFor(db *gorm.DB, job *PeopleJob, first, last string, agent bool) (string, string, error) {
	if job.TaskflowUserID == nil {
		var existing string
		db.Table("users").Select("id").Where("LOWER(email) = ?", job.WorkEmail).Scan(&existing)
		if existing != "" {
			return "", "- TaskFlow already had an account for " + job.WorkEmail + "; it was left as it is.", nil
		}
		role := "member"
		if agent {
			role = "agent"
		}
		var id, pw string
		err := db.Transaction(func(tx *gorm.DB) error {
			var err error
			id, pw, err = a.createUser(tx, job.OrgID, job.WorkEmail, strings.TrimSpace(first+" "+last), role, agent)
			return err
		})
		if err != nil {
			return "", "", fmt.Errorf("TaskFlow account %s: %w", job.WorkEmail, err)
		}
		job.TaskflowUserID = &id
		db.Save(job)
		db.Create(&AuditLog{Base: Base{OrgID: job.OrgID}, Action: map[bool]string{true: "agent.created", false: "requester.created"}[agent],
			EntityType: "user", EntityID: id, Summary: "Created " + job.WorkEmail + " for joiner request", Details: jsonOf(map[string]string{"ticket_id": job.TicketID})})
		return pw, "- Created the TaskFlow account " + job.WorkEmail + " (" + map[bool]string{true: "agent", false: "requester"}[agent] + ").", nil
	}
	// The account exists from an earlier run whose password was never sent.
	pw := tempPassword()
	hash, err := auth.HashPassword(pw)
	if err != nil {
		return "", "", err
	}
	db.Table("users").Where("id = ?", *job.TaskflowUserID).Updates(map[string]interface{}{"password": hash, "must_change_password": true, "updated_at": now()})
	return pw, "- Gave the TaskFlow account " + job.WorkEmail + " a fresh one-time password.", nil
}

func createdUserID(out map[string]json.RawMessage) string {
	var one zohoUser
	if json.Unmarshal(out["users"], &one) == nil && one.UserID.String() != "" {
		return one.UserID.String()
	}
	var many []zohoUser
	if json.Unmarshal(out["users"], &many) == nil && len(many) > 0 {
		return many[0].UserID.String()
	}
	return ""
}

func objectByName(db *gorm.DB, orgID, kind, name string) *ZohoObject {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	var o ZohoObject
	if db.Where("org_id = ? AND kind = ? AND LOWER(name) = ?", orgID, kind, strings.ToLower(strings.TrimSpace(name))).Take(&o).Error != nil {
		return nil
	}
	return &o
}

func objectByEmail(db *gorm.DB, orgID, email string) *ZohoObject {
	var o ZohoObject
	if db.Where("org_id = ? AND kind = 'user' AND LOWER(email) = ?", orgID, strings.ToLower(email)).Take(&o).Error != nil {
		return nil
	}
	return &o
}

// ---------------------------------------------------------------- leaver

func (a *App) runLeaver(ctx context.Context, db *gorm.DB, z *zohoClient, job *PeopleJob, f jobFields, vars map[string]string) ([]string, error) {
	done := []string{}
	email := job.WorkEmail
	handover := vars["handover_email"]
	// 1. Zoho: switch the account off.
	if job.Step == "" {
		users, err := listAll[zohoUser](ctx, z, "/users", "users")
		if err != nil {
			return done, err
		}
		for _, u := range users {
			if u.email() == email {
				job.ZohoUserID, job.ZUID = u.UserID.String(), u.ZUID.String()
			}
		}
		if job.ZohoUserID == "" {
			done = append(done, "- "+email+" is not in Zoho any more; nothing to switch off there.")
		} else {
			off := false
			if z.conn.MailZOID == "" {
				_ = z.discover(ctx)
			}
			if z.conn.MailZOID != "" {
				var accounts struct {
					Data []struct {
						AccountID json.Number `json:"accountId"`
						ZUID      json.Number `json:"zuid"`
						Email     string      `json:"primaryEmailAddress"`
					} `json:"data"`
				}
				if err := z.mail(ctx, http.MethodGet, "/organization/"+z.conn.MailZOID+"/accounts", nil, &accounts); err == nil {
					for _, acc := range accounts.Data {
						if strings.EqualFold(acc.Email, email) {
							job.MailAccountID, job.ZUID = acc.AccountID.String(), acc.ZUID.String()
						}
					}
				}
				if job.MailAccountID != "" {
					zuid, _ := json.Number(job.ZUID).Int64()
					err := z.mail(ctx, http.MethodPut, "/organization/"+z.conn.MailZOID+"/accounts/"+job.MailAccountID, map[string]interface{}{
						"zuid": zuid, "mode": "disableUser", "blockIncoming": false, "removeMailforward": true,
						"removeGroupMembership": false, "removeAlias": false}, nil)
					if err == nil {
						off = true
						done = append(done, "- Switched off "+email+" in Zoho: no more sign-in to any Zoho service. Incoming mail is kept for the handover.")
					}
				}
			}
			if !off {
				a.jobTask(db, job, "Zoho: deactivate "+email, "TaskFlow could not switch this account off through Zoho (no mailbox or permission). "+
					"In the Zoho admin console open Users, then "+email+", and choose Deactivate.", nil)
				done = append(done, "- Could not switch "+email+" off in Zoho; a task was added to do it by hand.")
			}
		}
		job.Step = "zoho_off"
		db.Save(job)
	}
	// 2. Zoho groups.
	if job.Step == "zoho_off" {
		if job.ZohoUserID != "" {
			removed, failed := []string{}, []string{}
			groups := append(zohoObjects(db, job.OrgID, "group"), zohoObjects(db, job.OrgID, "department")...)
			for _, g := range groups {
				var mem struct {
					Members []struct {
						UserID json.Number `json:"user_id"`
					} `json:"members"`
				}
				if err := z.dir(ctx, http.MethodGet, "/groups/"+g.ZohoID+"/members", nil, &mem, 200, 404); err != nil {
					continue
				}
				in := false
				for _, m := range mem.Members {
					if m.UserID.String() == job.ZohoUserID {
						in = true
					}
				}
				if !in {
					continue
				}
				err := z.dir(ctx, http.MethodDelete, "/groups/"+g.ZohoID+"/members", map[string]interface{}{
					"members": []map[string]interface{}{{"user_id": job.ZohoUserID}}}, nil, 200, 204)
				if err != nil {
					failed = append(failed, g.Name)
				} else {
					removed = append(removed, g.Name)
				}
			}
			if len(removed) > 0 {
				done = append(done, "- Removed from Zoho groups: "+strings.Join(removed, ", ")+".")
			}
			if len(failed) > 0 {
				a.jobTask(db, job, "Zoho: remove "+email+" from "+strings.Join(failed, ", "), "Zoho refused to remove the person from these groups; do it in the Zoho admin console.", nil)
				done = append(done, "- Could not remove from: "+strings.Join(failed, ", ")+" (task added).")
			}
		}
		job.Step = "groups_off"
		db.Save(job)
	}
	// 3. TaskFlow account.
	if job.Step == "groups_off" {
		var u struct {
			ID   string
			Role string
		}
		db.Table("users").Select("id, role").Where("LOWER(email) = ? AND org_id = ? AND is_active", email, job.OrgID).Scan(&u)
		switch {
		case u.ID == "":
			done = append(done, "- No active TaskFlow account for "+email+".")
		case auth.IsOrgAdminRole(u.Role) || auth.IsPlatformAdmin(u.Role):
			a.jobTask(db, job, "TaskFlow: deactivate the admin account "+email, "Admin accounts are not switched off automatically.", nil)
			done = append(done, "- "+email+" is a TaskFlow admin; a task was added to deactivate it by hand.")
		default:
			db.Transaction(func(tx *gorm.DB) error {
				tx.Table("users").Where("id = ?", u.ID).Updates(map[string]interface{}{"is_active": false, "updated_at": now()})
				tx.Model(&Ticket{}).Where("org_id = ? AND responder_id = ? AND status NOT IN ('resolved','closed')", job.OrgID, u.ID).Update("responder_id", nil)
				tx.Where("user_id = ?", u.ID).Delete(&APIKey{})
				tx.Model(&RefreshSession{}).Where("user_id = ? AND revoked_at IS NULL", u.ID).Update("revoked_at", now())
				return nil
			})
			a.Invalidate(u.ID)
			db.Create(&AuditLog{Base: Base{OrgID: job.OrgID}, Action: "person.deactivated", EntityType: "user", EntityID: u.ID,
				Summary: "Deactivated " + email + " for leaver request", Details: jsonOf(map[string]string{"ticket_id": job.TicketID})})
			done = append(done, "- Switched off the TaskFlow account "+email+".")
		}
		job.Step = "taskflow_off"
		db.Save(job)
	}
	// 4. What stays manual.
	if job.Step == "taskflow_off" {
		to := handover
		if to == "" {
			to = "the manager"
		}
		a.jobTask(db, job, "Hand "+email+"'s mail and files to "+to, "Export or delegate the mailbox and move Zoho WorkDrive files before the account is deleted.", nil)
		a.jobTask(db, job, "Change every shared password "+email+" could see (Zoho Vault)", "", nil)
		if d := f.str("device"); d != "" {
			a.jobTask(db, job, "Collect the device: "+d, "Update the asset record when it is back.", nil)
		}
		done = append(done, "- Added the handover, password and device tasks.")
		job.Step = "done"
	}
	return done, nil
}

// GET /catalog/automation-forms — the standard forms for the automations.
func (a *App) automationForms(c *Ctx) error {
	conn, _ := zohoConnectionFor(c.DB(), c.P.OrgID)
	return c.JSON(http.StatusOK, map[string]interface{}{
		"zoho_connected": conn.connected(),
		"forms":          map[string][]CatalogField{"zoho_joiner": joinerFields, "zoho_leaver": leaverFields},
	})
}

// ---------------------------------------------------------------- ticket handlers

func (a *App) ticketJob(c *Ctx) (*PeopleJob, error) {
	t, err := c.loadTicket(c.Param("id"))
	if err != nil {
		return nil, err
	}
	var job PeopleJob
	if c.T(&PeopleJob{}).Where("ticket_id = ?", t.ID).Take(&job).Error != nil {
		return nil, errNotFound("automation")
	}
	return &job, nil
}

// GET /tickets/{id}/automation
func (a *App) getTicketAutomation(c *Ctx) error {
	t, err := c.loadTicket(c.Param("id"))
	if err != nil {
		return err
	}
	var job PeopleJob
	if c.T(&PeopleJob{}).Where("ticket_id = ?", t.ID).Take(&job).Error != nil {
		return c.JSON(http.StatusOK, map[string]interface{}{"job": nil})
	}
	var log []jobLogLine
	_ = json.Unmarshal(job.Log, &log)
	return c.JSON(http.StatusOK, map[string]interface{}{"job": job, "log": log, "emails": jobEmails(c.DB(), job.ID)})
}

// POST /tickets/{id}/automation/password {password} — the Zoho one-time password from the console.
func (a *App) setAutomationPassword(c *Ctx) error {
	job, err := a.ticketJob(c)
	if err != nil {
		return err
	}
	if job.State != "waiting_password" {
		return errBadRequest("This request is not waiting for a password.")
	}
	var in struct {
		Password string `json:"password"`
	}
	if err := c.Bind(&in); err != nil {
		return err
	}
	pw := strings.TrimSpace(in.Password)
	if len(pw) < 6 || len(pw) > 128 || strings.ContainsAny(pw, " \t\n") {
		return errValidation(map[string]string{"password": "paste the one-time password exactly as Zoho shows it"})
	}
	sealed, err := a.sealSecret(pw)
	if err != nil {
		return err
	}
	t := now()
	c.DB().Model(&PeopleJob{}).Where("id = ?", job.ID).Updates(map[string]interface{}{
		"zoho_password_sealed": sealed, "state": "queued", "run_after": &t, "attempts": 0, "updated_at": t})
	c.DB().Model(&WorkTask{}).Where("org_id = ? AND entity_type = 'ticket' AND entity_id = ? AND title LIKE ? AND status <> 'completed'",
		c.P.OrgID, job.TicketID, "Zoho: reset % password and paste%").Updates(map[string]interface{}{"status": "completed", "completed_at": &t})
	recordActivity(c.DB(), c.P.OrgID, "ticket", job.TicketID, &c.P.UserID, "automation", "added the Zoho one-time password", nil)
	c.audit("automation.password_added", "ticket", job.TicketID, "Added the Zoho one-time password for "+job.WorkEmail, nil)
	a.kickPeople()
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

// POST /tickets/{id}/automation/run — retry a stopped run, or switch a leaver off now.
func (a *App) runTicketAutomation(c *Ctx) error {
	job, err := a.ticketJob(c)
	if err != nil {
		return err
	}
	if !oneOf(job.State, "failed", "waiting_date", "queued") {
		return errBadRequest("There is nothing to run for this request now.")
	}
	t := now()
	c.DB().Model(&PeopleJob{}).Where("id = ?", job.ID).Updates(map[string]interface{}{"state": "queued", "run_after": &t, "attempts": 0, "updated_at": t})
	what := "retried the automation"
	if job.State == "waiting_date" {
		what = "ran the leaver automation now"
	}
	recordActivity(c.DB(), c.P.OrgID, "ticket", job.TicketID, &c.P.UserID, "automation", what, nil)
	a.kickPeople()
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

// POST /tickets/{id}/automation/cancel — stop the automation and its unsent emails.
func (a *App) cancelTicketAutomation(c *Ctx) error {
	job, err := a.ticketJob(c)
	if err != nil {
		return err
	}
	if oneOf(job.State, "done", "cancelled", "running") {
		return errBadRequest("This automation cannot be stopped now.")
	}
	c.DB().Model(&PeopleJob{}).Where("id = ?", job.ID).Updates(map[string]interface{}{"state": "cancelled", "zoho_password_sealed": "", "updated_at": now()})
	cancelJobEmails(c.DB(), job.ID)
	recordActivity(c.DB(), c.P.OrgID, "ticket", job.TicketID, &c.P.UserID, "automation", "stopped the automation", nil)
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}
