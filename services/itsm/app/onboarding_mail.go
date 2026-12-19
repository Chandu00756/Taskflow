package app

// Onboarding and offboarding emails.
//
// Each organization keeps an editable list of emails for joiners and leavers
// (Admin > Onboarding emails): subject, text, who receives it and when, as an
// anchor (request approved, accounts ready, start date, last day) plus a number
// of days. When a joiner or leaver request runs (zoho_people.go) the emails are
// filled in and queued in the outbox with the time they may go out; agents see
// them on the ticket and can edit, send now or cancel any that have not gone.
//
// The sign-in details email is the one marked Credentials. It carries the
// one-time passwords, is queued once and its text is wiped from the outbox
// after it has been sent.

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/chanduchitikam/task-management-system/pkg/mailer"
	"gorm.io/gorm"
)

// OnboardingEmail is one email of the joiner or leaver sequence.
type OnboardingEmail struct {
	Base
	Flow        string `gorm:"index;not null" json:"flow"` // joiner | leaver
	Name        string `gorm:"not null" json:"name"`
	Subject     string `json:"subject"`
	Title       string `json:"title"`
	Body        string `gorm:"type:text" json:"body"`
	ButtonLabel string `json:"button_label"`
	ButtonURL   string `json:"button_url"`
	Recipient   string `json:"recipient"` // personal | work | manager | handover
	Anchor      string `json:"anchor"`    // approved | account_ready | start_date | last_day
	OffsetDays  int    `json:"offset_days"`
	SendHour    int    `json:"send_hour"` // local hour for date anchors
	Credentials bool   `json:"credentials"`
	Enabled     bool   `json:"enabled"`
	Position    int    `json:"position"`
}

var onboardingRecipients = []string{"personal", "work", "manager", "handover"}
var onboardingAnchors = []string{"approved", "account_ready", "start_date", "last_day"}

// onboardingPlaceholders are documented on the admin screen.
var onboardingPlaceholders = []string{
	"first_name", "last_name", "full_name", "work_email", "personal_email", "job_title", "department",
	"manager_name", "manager_email", "start_date", "last_day", "handover_name", "handover_email",
	"org_name", "taskflow_url", "zoho_signin_url",
}

// defaultOnboardingEmails is the starting set; every organization edits its own copy.
func defaultOnboardingEmails() []OnboardingEmail {
	e := func(flow, name, subject, title, body, recipient, anchor string, offset int, cred bool) OnboardingEmail {
		return OnboardingEmail{Flow: flow, Name: name, Subject: subject, Title: title, Body: body, Recipient: recipient,
			Anchor: anchor, OffsetDays: offset, SendHour: 9, Credentials: cred, Enabled: true}
	}
	list := []OnboardingEmail{
		e("joiner", "Before day 1", "Getting ready for your first day at {{org_name}}", "See you on {{start_date}}",
			"Hi {{first_name}},\n\nWe are looking forward to having you at {{org_name}} as our new {{job_title}} in {{department}}. Here is what happens before you start.\n\n"+
				"**Your work account.** You will get a separate email with your work address, {{work_email}}, and how to sign in for the first time.\n\n"+
				"**Your phone.** Keep it handy: you will set up two-factor sign-in with the Zoho OneAuth app.\n\n"+
				"**Your first day.** {{manager_name}} will meet you on {{start_date}} and walk you through the first week.\n\nSee you soon,\n{{manager_name}}",
			"personal", "start_date", -3, false),
		e("joiner", "Sign-in details", "Your {{org_name}} sign-in details", "Your work accounts are ready",
			"Hi {{first_name}},\n\nWelcome to {{org_name}}. Your work accounts are ready, and this email shows how to sign in the first time. The details are in the box below.\n\n"+
				"**1. Zoho (email and chat).** Go to {{zoho_signin_url}} and sign in with {{work_email}} and the Zoho one-time password. Zoho asks you to choose your own password straight away, then to set up two-factor sign-in with the Zoho OneAuth app.\n\n"+
				"[if taskflow] **2. TaskFlow (IT and service requests).** Go to {{taskflow_url}}, type {{work_email}} and choose **Sign in with Zoho**. If you ever need it, \"Use a password instead\" works with the TaskFlow one-time password; TaskFlow then asks you to choose your own.\n\n"+
				"Each one-time password works once. Never share a password or a sign-in code with anyone, including us: we will never ask for them.",
			"personal", "account_ready", 0, true),
		e("joiner", "First day", "Your first day at {{org_name}}: start here", "Your first day",
			"Hi {{first_name}},\n\nWelcome aboard. This is your guide for today.\n\n"+
				"**Sign in.** Make sure you can sign in to Zoho and TaskFlow with {{work_email}}, and that two-factor sign-in is on.\n\n"+
				"**Meet the team.** {{manager_name}} will introduce you and set up your first week.\n\n"+
				"**Need something?** Raise a request in TaskFlow: {{taskflow_url}}",
			"work", "start_date", 0, false),
		e("joiner", "Policies", "Please read and accept {{org_name}}'s policies", "Our policies",
			"Hi {{first_name}},\n\nPlease read and accept the company policies this week: acceptable use, data protection and the code of conduct. Your manager or People and HR can answer any questions.",
			"work", "start_date", 0, false),
		e("joiner", "Two-factor reminder", "Reminder: turn on two-factor sign-in", "Two-factor sign-in",
			"Hi {{first_name}},\n\nIf you have not yet turned on two-factor sign-in for {{work_email}}, please do it today: install the Zoho OneAuth app on your phone and follow the steps Zoho shows when you sign in. It keeps your account safe even if your password leaks.",
			"work", "start_date", 1, false),
		e("joiner", "Access ready", "Your access to {{org_name}} tools is ready", "Your tools",
			"Hi {{first_name}},\n\nYour access to the tools you need has been set up. Sign in with {{work_email}}; most tools offer \"Sign in with Zoho\". If anything is missing, raise a request in TaskFlow: {{taskflow_url}}",
			"work", "start_date", 1, false),
		e("joiner", "First week", "How was your first week at {{org_name}}?", "Your first week",
			"Hi {{first_name}},\n\nYou have finished your first week. How did it go? Reply to {{manager_name}} ({{manager_email}}) with anything that would have made it easier, or anything you still need.",
			"work", "start_date", 4, false),
		e("joiner", "One month", "One month at {{org_name}}: let's check in", "One month in",
			"Hi {{first_name}},\n\nIt has been a month. {{manager_name}} will set up a short check-in to talk about how things are going and what comes next.",
			"work", "start_date", 30, false),
		e("leaver", "Before the last day", "Your last day at {{org_name}}: what happens next", "Your last day",
			"Hi {{first_name}},\n\nYour last day is {{last_day}}. Before then, please hand over your work and files to {{handover_name}}, return any company device, and save anything personal you need.\n\n"+
				"At the end of {{last_day}} your work accounts ({{work_email}}) are switched off. After that we will write to you here, at your personal email.",
			"personal", "last_day", -3, false),
		e("leaver", "Handover", "Handover: {{full_name}}'s mail and files", "Handover",
			"Hi {{handover_name}},\n\n{{full_name}} has left {{org_name}}. Their mail and files are being handed to you. Please check them in the next few days and raise a request in TaskFlow if anything is missing: {{taskflow_url}}",
			"handover", "last_day", 1, false),
		e("leaver", "After leaving", "Thank you, {{first_name}}", "Thank you",
			"Hi {{first_name}},\n\nThank you for your time at {{org_name}}. Your work accounts are now switched off. We will use this email address for anything that still needs your attention, such as your final documents.",
			"personal", "last_day", 1, false),
	}
	for i := range list {
		list[i].Position = i + 1
	}
	return list
}

// ensureOnboardingEmails seeds an organization's list the first time it is needed.
func ensureOnboardingEmails(db *gorm.DB, orgID string) {
	var n int64
	db.Model(&OnboardingEmail{}).Where("org_id = ?", orgID).Count(&n)
	if n > 0 {
		return
	}
	for _, e := range defaultOnboardingEmails() {
		e.OrgID = orgID
		db.Create(&e)
	}
}

// onboardingSendAt is when an email anchored at a date (YYYY-MM-DD, local) or an
// event time goes out. A time already past means now.
func onboardingSendAt(e OnboardingEmail, event *time.Time, date string, loc *time.Location, nowT time.Time) (time.Time, bool) {
	var at time.Time
	switch e.Anchor {
	case "approved", "account_ready":
		if event == nil {
			return time.Time{}, false
		}
		at = event.Add(time.Duration(e.OffsetDays) * 24 * time.Hour)
	default:
		d, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(date), loc)
		if err != nil {
			return time.Time{}, false
		}
		h := e.SendHour
		if h < 0 || h > 23 {
			h = 9
		}
		at = d.AddDate(0, 0, e.OffsetDays).Add(time.Duration(h) * time.Hour)
	}
	if at.Before(nowT) {
		at = nowT
	}
	return at.UTC(), true
}

// onboardingText fills in the body. A paragraph starting with [if taskflow] or
// [if mailbox] is kept only for people who get a TaskFlow account or a mailbox.
func onboardingText(body string, vars map[string]string) string {
	out := []string{}
	for _, p := range mailer.SplitParagraphs(renderTemplate(body, vars)) {
		keep := true
		for cond, key := range map[string]string{"[if taskflow]": "has_taskflow", "[if mailbox]": "has_mailbox"} {
			if strings.HasPrefix(strings.ToLower(p), cond) {
				p = strings.TrimSpace(p[len(cond):])
				keep = vars[key] != "no"
			}
		}
		if keep && p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n\n")
}

// onboardingLayout fills one email in for a person.
func (a *App) onboardingLayout(db *gorm.DB, orgID string, e OnboardingEmail, vars map[string]string, details []mailer.Detail) (string, mailer.Layout) {
	l := a.emailLayout(db, orgID)
	l.Title = renderTemplate(e.Title, vars)
	l.Preheader = renderTemplate(e.Subject, vars)
	l.Paragraphs = mailer.SplitParagraphs(onboardingText(e.Body, vars))
	if e.ButtonLabel != "" && e.ButtonURL != "" {
		l.Button = &mailer.Button{Label: renderTemplate(e.ButtonLabel, vars), URL: renderTemplate(e.ButtonURL, vars)}
	}
	l.Details = details
	l.Footer = "You received this email from " + l.Brand + " about your work accounts."
	return renderTemplate(e.Subject, vars), l
}

// ---------------------------------------------------------------- admin handlers

// GET /onboarding-emails
func (a *App) listOnboardingEmails(c *Ctx) error {
	ensureOnboardingEmails(c.DB(), c.P.OrgID)
	var items []OnboardingEmail
	c.T(&OnboardingEmail{}).Order("flow DESC, position, created_at").Find(&items)
	return c.JSON(http.StatusOK, map[string]interface{}{"items": items, "placeholders": onboardingPlaceholders,
		"recipients": onboardingRecipients, "anchors": onboardingAnchors})
}

func (a *App) saveOnboardingEmail(create bool) handlerFunc {
	return func(c *Ctx) error {
		e := OnboardingEmail{Base: Base{OrgID: c.P.OrgID}, Flow: "joiner", Recipient: "work", Anchor: "start_date", SendHour: 9, Enabled: true}
		if !create {
			if err := c.T(&OnboardingEmail{}).Where("id = ?", c.Param("id")).Take(&e).Error; err != nil {
				return errNotFound("onboarding email")
			}
		}
		var in struct {
			Flow        *string `json:"flow"`
			Name        *string `json:"name"`
			Subject     *string `json:"subject"`
			Title       *string `json:"title"`
			Body        *string `json:"body"`
			ButtonLabel *string `json:"button_label"`
			ButtonURL   *string `json:"button_url"`
			Recipient   *string `json:"recipient"`
			Anchor      *string `json:"anchor"`
			OffsetDays  *int    `json:"offset_days"`
			SendHour    *int    `json:"send_hour"`
			Credentials *bool   `json:"credentials"`
			Enabled     *bool   `json:"enabled"`
			Position    *int    `json:"position"`
		}
		if err := c.Bind(&in); err != nil {
			return err
		}
		setText(&e.Flow, in.Flow)
		setText(&e.Name, in.Name)
		setText(&e.Subject, in.Subject)
		setText(&e.Title, in.Title)
		if in.Body != nil {
			e.Body = strings.TrimSpace(*in.Body)
		}
		setText(&e.ButtonLabel, in.ButtonLabel)
		setText(&e.ButtonURL, in.ButtonURL)
		setText(&e.Recipient, in.Recipient)
		setText(&e.Anchor, in.Anchor)
		if in.OffsetDays != nil {
			e.OffsetDays = *in.OffsetDays
		}
		if in.SendHour != nil {
			e.SendHour = *in.SendHour
		}
		if in.Credentials != nil {
			e.Credentials = *in.Credentials
		}
		if in.Enabled != nil {
			e.Enabled = *in.Enabled
		}
		if in.Position != nil {
			e.Position = *in.Position
		}
		errs := map[string]string{}
		if !oneOf(e.Flow, "joiner", "leaver") {
			errs["flow"] = "must be joiner or leaver"
		}
		if e.Name == "" {
			errs["name"] = "is required"
		}
		if e.Subject == "" {
			errs["subject"] = "is required"
		}
		if e.Body == "" {
			errs["body"] = "is required"
		}
		if !oneOf(e.Recipient, onboardingRecipients...) {
			errs["recipient"] = "is invalid"
		}
		if !oneOf(e.Anchor, onboardingAnchors...) {
			errs["anchor"] = "is invalid"
		}
		if e.Flow == "joiner" && e.Anchor == "last_day" || e.Flow == "leaver" && (e.Anchor == "start_date" || e.Anchor == "account_ready") {
			errs["anchor"] = "does not fit a " + e.Flow + " email"
		}
		if e.OffsetDays < -60 || e.OffsetDays > 365 {
			errs["offset_days"] = "must be between -60 and 365"
		}
		if e.SendHour < 0 || e.SendHour > 23 {
			errs["send_hour"] = "must be an hour from 0 to 23"
		}
		if e.Credentials && (e.Flow != "joiner" || e.Anchor != "account_ready" || e.Recipient != "personal") {
			errs["credentials"] = "the sign-in details email goes to the personal email when the accounts are ready"
		}
		if e.ButtonURL != "" && !strings.HasPrefix(e.ButtonURL, "https://") && !strings.HasPrefix(e.ButtonURL, "{{") {
			errs["button_url"] = "must start with https://"
		}
		if len(errs) > 0 {
			return errValidation(errs)
		}
		if e.Credentials {
			// Only one email carries the passwords.
			c.T(&OnboardingEmail{}).Where("id <> ? AND credentials", e.ID).Update("credentials", false)
		}
		if err := c.DB().Save(&e).Error; err != nil {
			return err
		}
		c.audit("onboarding_email.saved", "onboarding_email", e.ID, "Saved onboarding email "+e.Name, nil)
		return c.JSON(map[bool]int{true: http.StatusCreated, false: http.StatusOK}[create], e)
	}
}

// DELETE /onboarding-emails/{id}
func (a *App) deleteOnboardingEmail(c *Ctx) error {
	res := c.T(&OnboardingEmail{}).Where("id = ?", c.Param("id")).Delete(&OnboardingEmail{})
	if res.RowsAffected == 0 {
		return errNotFound("onboarding email")
	}
	c.audit("onboarding_email.deleted", "onboarding_email", c.Param("id"), "Deleted an onboarding email", nil)
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

// POST /onboarding-emails/preview {subject,title,body,button_label,button_url} — HTML with sample values.
func (a *App) previewOnboardingEmail(c *Ctx) error {
	var in OnboardingEmail
	if err := c.Bind(&in); err != nil {
		return err
	}
	vars := sampleOnboardingVars(c.settings(), a.Cfg.PublicURL)
	vars["org_name"] = orgDisplayName(c.DB(), c.P.OrgID, c.settings())
	var details []mailer.Detail
	if in.Credentials {
		details = []mailer.Detail{{Label: "Work email", Value: vars["work_email"]}, {Label: "Zoho one-time password", Value: "Ab3!sample-only"},
			{Label: "TaskFlow one-time password", Value: "Cd4@sample-only"}}
	}
	subject, l := a.onboardingLayout(c.DB(), c.P.OrgID, in, vars, details)
	return c.JSON(http.StatusOK, map[string]string{"subject": subject, "html": mailer.RenderHTML(l)})
}

func sampleOnboardingVars(s *Settings, publicURL string) map[string]string {
	org := "Your company"
	if s != nil && s.HelpdeskName != "" {
		org = s.HelpdeskName
	}
	return map[string]string{
		"first_name": "Asha", "last_name": "Rao", "full_name": "Asha Rao", "work_email": "asha.rao@example.com",
		"personal_email": "asha@example.org", "job_title": "Engineer", "department": "Application Development",
		"manager_name": "Priya Shah", "manager_email": "priya.shah@example.com", "start_date": "5 January 2027",
		"last_day": "30 June 2027", "handover_name": "Priya Shah", "handover_email": "priya.shah@example.com",
		"org_name": org, "taskflow_url": strings.TrimRight(publicURL, "/"), "zoho_signin_url": "https://accounts.zoho.in",
	}
}

// ---------------------------------------------------------------- ticket handlers

type ticketEmailDTO struct {
	ID        string     `json:"id"`
	Label     string     `json:"label"`
	To        string     `json:"to"`
	Subject   string     `json:"subject"`
	Body      string     `json:"body"`
	Status    string     `json:"status"`
	SendAfter *time.Time `json:"send_after"`
	SentAt    *time.Time `json:"sent_at"`
	Sensitive bool       `json:"sensitive"`
	LastError string     `json:"last_error"`
}

// jobEmails lists a people job's emails for its ticket.
func jobEmails(db *gorm.DB, jobID string) []ticketEmailDTO {
	var rows []EmailOutbox
	db.Where("people_job_id = ?", jobID).Find(&rows)
	out := []ticketEmailDTO{}
	for _, r := range rows {
		d := ticketEmailDTO{ID: r.ID, Label: r.Label, To: r.ToAddr, Subject: r.Subject, Status: r.Status, SendAfter: r.SendAfter,
			SentAt: r.SentAt, Sensitive: r.Sensitive, LastError: r.LastError}
		if !r.Sensitive {
			d.Body = r.Body
		}
		out = append(out, d)
	}
	sort.SliceStable(out, func(i, j int) bool {
		ti, tj := out[i].SendAfter, out[j].SendAfter
		if ti == nil || tj == nil {
			return ti == nil && tj != nil
		}
		return ti.Before(*tj)
	})
	return out
}

func (a *App) loadJobEmail(c *Ctx) (*EmailOutbox, error) {
	t, err := c.loadTicket(c.Param("id"))
	if err != nil {
		return nil, err
	}
	var job PeopleJob
	if c.T(&PeopleJob{}).Where("ticket_id = ?", t.ID).Take(&job).Error != nil {
		return nil, errNotFound("email")
	}
	var e EmailOutbox
	if c.T(&EmailOutbox{}).Where("id = ? AND people_job_id = ?", c.Param("email_id"), job.ID).Take(&e).Error != nil {
		return nil, errNotFound("email")
	}
	return &e, nil
}

// PUT /tickets/{id}/emails/{email_id} {subject?, body?, send_after?}
func (a *App) updateTicketEmail(c *Ctx) error {
	e, err := a.loadJobEmail(c)
	if err != nil {
		return err
	}
	if e.Status != "queued" {
		return errBadRequest("This email has already gone out or was cancelled.")
	}
	var in struct {
		Subject   *string `json:"subject"`
		Body      *string `json:"body"`
		SendAfter *string `json:"send_after"`
	}
	if err := c.Bind(&in); err != nil {
		return err
	}
	updates := map[string]interface{}{"updated_at": now()}
	if in.Subject != nil && strings.TrimSpace(*in.Subject) != "" {
		updates["subject"] = truncate(strings.TrimSpace(*in.Subject), 250)
	}
	if in.Body != nil {
		if e.Sensitive {
			return errBadRequest("The sign-in details email cannot be edited here; edit its template instead.")
		}
		body := strings.TrimSpace(*in.Body)
		if body == "" {
			return errValidation(map[string]string{"body": "is required"})
		}
		l := a.emailLayout(c.DB(), c.P.OrgID)
		l.Title = e.Heading
		l.Preheader = e.Subject
		l.Paragraphs = mailer.SplitParagraphs(body)
		l.Footer = "You received this email from " + l.Brand + " about your work accounts."
		updates["body"], updates["html_body"] = body, mailer.RenderHTML(l)
	}
	if in.SendAfter != nil {
		at, ok := parseTime(*in.SendAfter)
		if !ok || at == nil {
			return errValidation(map[string]string{"send_after": "is not a date and time"})
		}
		updates["send_after"] = at.UTC()
	}
	c.DB().Model(&EmailOutbox{}).Where("id = ?", e.ID).Updates(updates)
	recordActivity(c.DB(), c.P.OrgID, "ticket", c.Param("id"), &c.P.UserID, "email", "edited the scheduled email "+e.Label, nil)
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

// POST /tickets/{id}/emails/{email_id}/send-now
func (a *App) sendTicketEmailNow(c *Ctx) error {
	e, err := a.loadJobEmail(c)
	if err != nil {
		return err
	}
	if e.Status != "queued" {
		return errBadRequest("This email has already gone out or was cancelled.")
	}
	t := now()
	c.DB().Model(&EmailOutbox{}).Where("id = ?", e.ID).Updates(map[string]interface{}{"send_after": &t, "updated_at": t})
	a.kickMail()
	recordActivity(c.DB(), c.P.OrgID, "ticket", c.Param("id"), &c.P.UserID, "email", "sent the scheduled email "+e.Label+" now", nil)
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

// POST /tickets/{id}/emails/{email_id}/cancel
func (a *App) cancelTicketEmail(c *Ctx) error {
	e, err := a.loadJobEmail(c)
	if err != nil {
		return err
	}
	if e.Status != "queued" {
		return errBadRequest("This email has already gone out or was cancelled.")
	}
	updates := map[string]interface{}{"status": "cancelled", "updated_at": now()}
	if e.Sensitive {
		updates["body"], updates["html_body"] = sensitiveRemoved, sensitiveRemoved
	}
	c.DB().Model(&EmailOutbox{}).Where("id = ?", e.ID).Updates(updates)
	recordActivity(c.DB(), c.P.OrgID, "ticket", c.Param("id"), &c.P.UserID, "email", "cancelled the scheduled email "+e.Label, nil)
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

// sensitiveRemoved replaces the text of a sign-in details email once it is no longer needed.
const sensitiveRemoved = "(The sign-in details were removed from TaskFlow after this email was handled.)"
