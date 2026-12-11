package services

import (
	"fmt"
	"testing"
	"time"

	"split-udhar-apis/dto"
	"split-udhar-apis/models"
	"split-udhar-apis/repositories"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupGroupInviteTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:memdb_grp_invite_%d?mode=memory&cache=shared&_busy_timeout=5000", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil && sqlDB != nil {
		sqlDB.SetMaxOpenConns(1)
	}
	if err := db.AutoMigrate(
		&models.User{},
		&models.Group{},
		&models.GroupMember{},
		&models.GroupExpense{},
		&models.GroupInvite{},
		&models.NotificationOutbox{},
		&models.UserDevice{},
	); err != nil {
		t.Fatalf("failed to migrate schema: %v", err)
	}
	return db
}

func TestGroupInvites_PhoneAndEmail_AcceptAndDecline(t *testing.T) {
	db := setupGroupInviteTestDB(t)
	userRepo := repositories.NewUserRepository(db)
	groupService := NewGroupService(db)

	alice := models.User{FullName: "Alice", Email: "alice@example.com", Mobile: "9000000001"}
	bob := models.User{FullName: "Bob", Email: "bob@example.com", Mobile: "9876543210"}
	charlie := models.User{FullName: "Charlie", Email: "charlie@example.com", Mobile: "9876543211"}
	for _, u := range []*models.User{&alice, &bob, &charlie} {
		if err := userRepo.Create(u); err != nil {
			t.Fatalf("seed user failed: %v", err)
		}
	}

	group, err := groupService.CreateGroup(alice.Mobile, dto.CreateGroupRequest{
		Name:        "Goa Trip",
		Description: "Weekend beach plan",
	})
	if err != nil {
		t.Fatalf("CreateGroup failed: %v", err)
	}

	// Invite Bob by email and Charlie by phone number
	invBob, err := groupService.InviteMember(group.ID, alice.Mobile, dto.GroupInviteRequest{Email: "bob@example.com"})
	if err != nil {
		t.Fatalf("InviteMember email failed: %v", err)
	}
	if invBob.InvitedVia != "email" || invBob.Status != models.GroupInviteStatusPending {
		t.Fatalf("unexpected email invite: %+v", invBob)
	}

	invCharlie, err := groupService.InviteMember(group.ID, alice.Mobile, dto.GroupInviteRequest{Mobile: "+91 98765 43211"})
	if err != nil {
		t.Fatalf("InviteMember phone failed: %v", err)
	}
	if invCharlie.InvitedVia != "phone" || invCharlie.Status != models.GroupInviteStatusPending {
		t.Fatalf("unexpected phone invite: %+v", invCharlie)
	}

	// Both see their pending invites
	bobPending, err := groupService.GetPendingInvites(bob.Mobile)
	if err != nil || len(bobPending) != 1 || bobPending[0].GroupName != "Goa Trip" {
		t.Fatalf("expected 1 pending invite for Bob, got %+v err=%v", bobPending, err)
	}
	charliePending, err := groupService.GetPendingInvites(charlie.Mobile)
	if err != nil || len(charliePending) != 1 {
		t.Fatalf("expected 1 pending invite for Charlie, got %+v err=%v", charliePending, err)
	}

	// Bob accepts -> joins group & pending count drops to 0
	joinedGroup, err := groupService.AcceptInvite(invBob.ID, bob.Mobile)
	if err != nil {
		t.Fatalf("AcceptInvite failed: %v", err)
	}
	if len(joinedGroup.Members) != 2 {
		t.Fatalf("expected 2 members after Bob accepts, got %d", len(joinedGroup.Members))
	}
	bobPendingAfter, _ := groupService.GetPendingInvites(bob.Mobile)
	if len(bobPendingAfter) != 0 {
		t.Fatalf("expected 0 pending invites for Bob after accept, got %d", len(bobPendingAfter))
	}

	// Charlie declines -> status updated, NOT added to group
	if err := groupService.DeclineInvite(invCharlie.ID, charlie.Mobile); err != nil {
		t.Fatalf("DeclineInvite failed: %v", err)
	}
	charliePendingAfter, _ := groupService.GetPendingInvites(charlie.Mobile)
	if len(charliePendingAfter) != 0 {
		t.Fatalf("expected 0 pending invites for Charlie after decline, got %d", len(charliePendingAfter))
	}
	detailsAfter, _ := groupService.GetGroupDetails(group.ID, alice.Mobile)
	if len(detailsAfter.Members) != 2 {
		t.Fatalf("expected Charlie NOT to be added after decline, got %d members", len(detailsAfter.Members))
	}
}
