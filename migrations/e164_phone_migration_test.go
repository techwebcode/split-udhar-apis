package migrations

import (
	"fmt"
	"testing"
	"time"

	"split-udhar-apis/models"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupE164MigrationTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:memdb_e164_mig_%d?mode=memory&cache=shared&_busy_timeout=5000", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	if err := db.AutoMigrate(
		&models.User{},
		&models.PendingUser{},
		&models.OTPVerification{},
		&models.Transaction{},
		&models.Group{},
		&models.GroupMember{},
		&models.GroupExpense{},
		&models.GroupInvite{},
		&models.UserDevice{},
		&models.RemovedFriend{},
	); err != nil {
		t.Fatalf("failed to migrate schema: %v", err)
	}
	return db
}

func TestMigratePhonesToE164_IdempotentAndAllTables(t *testing.T) {
	db := setupE164MigrationTestDB(t)

	// Seed legacy un-normalized 10-digit, 0-prefixed, 91-prefixed, and already E.164 values
	if err := db.Exec(`INSERT INTO users (full_name, email, mobile, is_verified, preferred_currency) VALUES
		('Alice', 'alice@example.com', '9876543210', 1, 'INR'),
		('Bob', 'bob@example.com', '09161826834', 1, 'INR'),
		('Charlie', 'charlie@example.com', '+14155550199', 1, 'USD')`).Error; err != nil {
		t.Fatalf("seed users failed: %v", err)
	}

	if err := db.Exec(`INSERT INTO transactions (reference_id, from_mobile, to_mobile, type, amount, created_by) VALUES
		('TX-1', '9876543210', '919161826834', 'give', 250, 'alice@example.com'),
		('TX-2', '09161826834', '+1 415 555 0199', 'receive', 100, '09161826834')`).Error; err != nil {
		t.Fatalf("seed transactions failed: %v", err)
	}

	if err := db.Exec(`INSERT INTO groups (name, created_by) VALUES ('Goa Trip', '9876543210')`).Error; err != nil {
		t.Fatalf("seed group failed: %v", err)
	}
	if err := db.Exec(`INSERT INTO group_members (group_id, user_mobile, user_name, balance) VALUES
		(1, '9876543210', 'Alice', 100),
		(1, '09161826834', 'Bob', -100)`).Error; err != nil {
		t.Fatalf("seed group_members failed: %v", err)
	}
	if err := db.Exec(`INSERT INTO group_expenses (group_id, description, amount, payer_mobile, created_by, split_with) VALUES
		(1, 'Dinner', 200, '9876543210', '9876543210', '9876543210, 09161826834')`).Error; err != nil {
		t.Fatalf("seed group_expenses failed: %v", err)
	}
	if err := db.Exec(`INSERT INTO group_invites (group_id, group_name, inviter_mobile, invitee_mobile, status) VALUES
		(1, 'Goa Trip', '9876543210', '+44 7700 900123', 'pending')`).Error; err != nil {
		t.Fatalf("seed group_invites failed: %v", err)
	}
	// Seed overlapping removed_friends rows that collapse to the same canonical pair
	if err := db.Exec(`INSERT INTO removed_friends (user_mobile, friend_mobile, removed_at) VALUES
		('9876543210', '09161826834', CURRENT_TIMESTAMP),
		('+919876543210', '9161826834', CURRENT_TIMESTAMP)`).Error; err != nil {
		t.Fatalf("seed removed_friends failed: %v", err)
	}

	// Dry run should report changes without mutating DB
	dryReport, err := MigratePhonesToE164WithOptions(db, E164MigrationOptions{Apply: false})
	if err != nil {
		t.Fatalf("dry-run migration failed: %v", err)
	}
	if dryReport.TotalUpdated == 0 || !dryReport.DryRun {
		t.Fatalf("expected non-zero dry run count, got %+v", dryReport)
	}

	var aliceMob string
	_ = db.Table("users").Select("mobile").Where("email = 'alice@example.com'").Scan(&aliceMob).Error
	if aliceMob != "9876543210" {
		t.Fatalf("dry-run should not mutate data, got %s", aliceMob)
	}

	// Apply migration
	applyReport, err := MigratePhonesToE164WithOptions(db, E164MigrationOptions{Apply: true, FailOnConflict: true})
	if err != nil {
		t.Fatalf("apply migration failed: %v", err)
	}
	if applyReport.TotalUpdated == 0 || len(applyReport.Conflicts) != 0 {
		t.Fatalf("unexpected apply report: %+v", applyReport)
	}

	// Verify converted values across all tables
	_ = db.Table("users").Select("mobile").Where("email = 'alice@example.com'").Scan(&aliceMob).Error
	if aliceMob != "+919876543210" {
		t.Fatalf("expected Alice mobile '+919876543210', got %q", aliceMob)
	}

	var splitWith string
	_ = db.Table("group_expenses").Select("split_with").Where("id = 1").Scan(&splitWith).Error
	if splitWith != "+919876543210,+919161826834" {
		t.Fatalf("expected converted split_with, got %q", splitWith)
	}

	var invTarget string
	_ = db.Table("group_invites").Select("invitee_mobile").Where("id = 1").Scan(&invTarget).Error
	if invTarget != "+447700900123" {
		t.Fatalf("expected converted UK invitee_mobile, got %q", invTarget)
	}

	var rfCount int64
	_ = db.Table("removed_friends").Count(&rfCount).Error
	if rfCount != 1 {
		t.Fatalf("expected duplicate legacy removed_friends rows collapsed to 1, got %d", rfCount)
	}

	// Verify idempotency: second run updates 0 rows
	secondReport, err := MigratePhonesToE164WithOptions(db, E164MigrationOptions{Apply: true, FailOnConflict: true})
	if err != nil {
		t.Fatalf("second migration run failed: %v", err)
	}
	if secondReport.TotalUpdated != 0 {
		t.Fatalf("expected 0 updates on idempotent re-run, got %+v", secondReport)
	}
}

func TestMigratePhonesToE164_DetectsDuplicateUserConflict(t *testing.T) {
	db := setupE164MigrationTestDB(t)

	// Simulate duplicate legacy user rows with different phone formats of same subscriber
	if err := db.Exec(`INSERT INTO users (full_name, email, mobile, is_verified, preferred_currency) VALUES
		('Primary', 'primary@example.com', '+919876543210', 1, 'INR'),
		('Duplicate', 'dup@example.com', '9876543210', 0, 'INR')`).Error; err != nil {
		t.Fatalf("seed duplicate users failed: %v", err)
	}

	// Strict mode without resolution flags and aborts cleanly
	report, err := MigratePhonesToE164WithOptions(db, E164MigrationOptions{
		Apply:          true,
		FailOnConflict: true,
	})
	if err == nil || len(report.Conflicts) != 1 || report.Conflicts[0].CanonicalMobile != "+919876543210" {
		t.Fatalf("expected conflict abort with 1 conflict report, got err=%v report=%+v", err, report)
	}

	// Explicit duplicate resolution removes unverified duplicate safely
	resolveReport, err := MigratePhonesToE164WithOptions(db, E164MigrationOptions{
		Apply:             true,
		ResolveDuplicates: true,
		FailOnConflict:    false,
	})
	if err != nil {
		t.Fatalf("resolve duplicate run failed: %v", err)
	}
	var userCount int64
	_ = db.Table("users").Count(&userCount).Error
	if userCount != 1 || resolveReport.RowsUpdated["users_duplicates_removed"] != 1 {
		t.Fatalf("expected 1 surviving primary user, count=%d report=%+v", userCount, resolveReport)
	}
}
