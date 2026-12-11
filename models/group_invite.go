package models

import (
	"time"

	"gorm.io/gorm"
)

type GroupInviteStatus string

const (
	GroupInviteStatusPending  GroupInviteStatus = "pending"
	GroupInviteStatusAccepted GroupInviteStatus = "accepted"
	GroupInviteStatusDeclined GroupInviteStatus = "declined"
)

// GroupInvite tracks a pending/resolved invitation for a user to join a group
// by mobile number or email address.
type GroupInvite struct {
	ID            uint              `gorm:"primaryKey" json:"id"`
	CreatedAt     time.Time         `json:"created_at"`
	UpdatedAt     time.Time         `json:"updated_at"`
	DeletedAt     gorm.DeletedAt    `gorm:"index" json:"-"`
	GroupID       uint              `gorm:"not null;index" json:"group_id"`
	GroupName     string            `gorm:"size:100;not null" json:"group_name"`
	InviterMobile string            `gorm:"size:20;not null" json:"inviter_mobile"`
	InviterName   string            `gorm:"size:100" json:"inviter_name"`
	InviteeMobile string            `gorm:"size:20;index" json:"invitee_mobile,omitempty"`
	InviteeEmail  string            `gorm:"size:120;index" json:"invitee_email,omitempty"`
	InvitedVia    string            `gorm:"size:20;default:'phone'" json:"invited_via"`
	Status        GroupInviteStatus `gorm:"type:varchar(20);not null;default:'pending';index" json:"status"`
}
