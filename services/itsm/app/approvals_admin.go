package app

import (
	"net/http"
	"strings"

	"gorm.io/gorm"
)

// DELETE /approvals/{id}?reason= — an account admin removes an approver from a
// pending approval, for example when the approver has left. The approval is kept
// as "cancelled" with the reason, so the history stays complete. The record then
// settles on the approvers that remain; when none remain, a change goes back to
// planning so approval can be requested again.
func (a *App) removeApprover(c *Ctx) error {
	if !c.P.IsAccountAdmin {
		return errForbidden("only account admins can remove an approver")
	}
	var ap Approval
	if err := c.T(&Approval{}).Where("id = ?", c.Param("id")).Take(&ap).Error; err != nil {
		return errNotFound("approval")
	}
	if ap.Status != "requested" {
		return errConflict("this approval has already been " + ap.Status)
	}
	reason := strings.TrimSpace(c.Query("reason"))
	if reason == "" {
		reason = "approver removed by an admin"
	}
	approver := approverName(c.DB(), ap.ApproverID)
	n := now()
	err := c.DB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&Approval{}).Where("id = ?", ap.ID).Updates(map[string]interface{}{
			"status": "cancelled", "remark": truncate("Removed by "+c.P.Name+": "+reason, 1000), "responded_at": &n,
		}).Error; err != nil {
			return err
		}
		c.activity(tx, ap.EntityType, ap.EntityID, "approval", "removed "+approver+" as an approver: "+reason, nil)
		return a.settleAfterRemoval(c, tx, ap.EntityType, ap.EntityID)
	})
	if err != nil {
		return err
	}
	c.audit("approval.approver_removed", ap.EntityType, ap.EntityID, "Removed "+approver+" as an approver: "+reason, map[string]interface{}{"approval_id": ap.ID})
	return c.JSON(http.StatusOK, map[string]interface{}{"id": ap.ID, "status": "cancelled"})
}

// settleAfterRemoval decides the record once an approver is gone.
func (a *App) settleAfterRemoval(c *Ctx, tx *gorm.DB, entityType, entityID string) error {
	var active int64
	tx.Model(&Approval{}).Where("org_id = ? AND entity_type = ? AND entity_id = ? AND status IN ('requested','approved','rejected')",
		c.P.OrgID, entityType, entityID).Count(&active)
	if active == 0 {
		if entityType == "change" {
			tx.Model(&Change{}).Where("org_id = ? AND id = ? AND status = 'awaiting_approval'", c.P.OrgID, entityID).
				Updates(map[string]interface{}{"approval_status": "not_requested", "status": "planning"})
			recordActivity(tx, c.P.OrgID, "change", entityID, nil, "approval", "no approvers left; change back to planning", nil)
		}
		return nil
	}
	return a.resolveApprovalOutcome(c, tx, entityType, entityID)
}

func approverName(db *gorm.DB, userID string) string {
	var name string
	db.Table("users").Select("COALESCE(NULLIF(full_name, ''), email)").Where("id = ?", userID).Scan(&name)
	if name == "" {
		return "an approver"
	}
	return name
}

// cancelApprovalsOf cancels every pending approval held by one person, for
// example when they are deactivated. Each approval is kept as "cancelled" with
// the reason, and each record then settles on the approvers that remain, the
// same way as when an admin removes an approver by hand.
func (a *App) cancelApprovalsOf(c *Ctx, tx *gorm.DB, userID, reason string) error {
	var pending []Approval
	if err := tx.Where("org_id = ? AND approver_id = ? AND status = 'requested'", c.P.OrgID, userID).Find(&pending).Error; err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	approver := approverName(tx, userID)
	n := now()
	for _, ap := range pending {
		if err := tx.Model(&Approval{}).Where("id = ?", ap.ID).Updates(map[string]interface{}{
			"status": "cancelled", "remark": truncate("Cancelled by "+c.P.Name+": "+reason, 1000), "responded_at": &n,
		}).Error; err != nil {
			return err
		}
		c.activity(tx, ap.EntityType, ap.EntityID, "approval", "removed "+approver+" as an approver: "+reason, nil)
		if err := a.settleAfterRemoval(c, tx, ap.EntityType, ap.EntityID); err != nil {
			return err
		}
	}
	return nil
}
