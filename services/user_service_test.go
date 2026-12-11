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

func setupUserTestDB(t *testing.T) *gorm.DB {
	dsn := fmt.Sprintf("file:memdb_user_svc_%d?mode=memory", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open sqlite test db: %v", err)
	}

	if err := db.AutoMigrate(&models.User{}, &models.Group{}, &models.GroupMember{}); err != nil {
		t.Fatalf("failed to migrate schema: %v", err)
	}

	return db
}

func TestUserService_PreferredCurrency(t *testing.T) {
	db := setupUserTestDB(t)
	svc := NewUserService(db)
	userRepo := repositories.NewUserRepository(db)

	// 1. Verify new user defaults to INR
	user := &models.User{
		FullName: "Rohan Verma",
		Email:    "rohan@example.com",
		Mobile:   "9876543210",
	}
	if err := userRepo.Create(user); err != nil {
		t.Fatalf("failed to create user: %v", err)
	}

	profile, err := svc.GetProfile(user.ID)
	if err != nil {
		t.Fatalf("GetProfile failed: %v", err)
	}
	if profile.PreferredCurrency != models.CurrencyINR {
		t.Errorf("expected default currency INR, got %s", profile.PreferredCurrency)
	}

	// 2. Test updating to valid international currencies
	supported := []string{"USD", "EUR", "GBP", "AED", "CAD", "AUD", "SGD", "JPY", "CHF", "INR"}
	for _, curr := range supported {
		err := svc.UpdateProfile(user.ID, dto.UpdateProfileRequest{
			PreferredCurrency: curr,
		})
		if err != nil {
			t.Errorf("expected success updating to %s, got error: %v", curr, err)
		}
		updated, _ := svc.GetProfile(user.ID)
		if updated.PreferredCurrency != curr {
			t.Errorf("expected currency %s, got %s", curr, updated.PreferredCurrency)
		}
	}

	// 3. Test updating to lowercase code gets normalized
	err = svc.UpdateProfile(user.ID, dto.UpdateProfileRequest{
		PreferredCurrency: "usd",
	})
	if err != nil {
		t.Fatalf("failed to update with lowercase usd: %v", err)
	}
	updated, _ := svc.GetProfile(user.ID)
	if updated.PreferredCurrency != "USD" {
		t.Errorf("expected USD, got %s", updated.PreferredCurrency)
	}

	// 4. Test unsupported currency rejection
	err = svc.UpdateProfile(user.ID, dto.UpdateProfileRequest{
		PreferredCurrency: "XYZ",
	})
	if err == nil {
		t.Errorf("expected error for unsupported currency XYZ, got nil")
	}

	// Ensure value remains USD
	updated, _ = svc.GetProfile(user.ID)
	if updated.PreferredCurrency != "USD" {
		t.Errorf("expected currency to remain USD, got %s", updated.PreferredCurrency)
	}

	// 5. Test empty currency does not overwrite existing preference
	err = svc.UpdateProfile(user.ID, dto.UpdateProfileRequest{
		FullName: "Rohan Updated",
	})
	if err != nil {
		t.Fatalf("update profile failed: %v", err)
	}
	updated, _ = svc.GetProfile(user.ID)
	if updated.PreferredCurrency != "USD" {
		t.Errorf("expected currency to remain USD after updating name, got %s", updated.PreferredCurrency)
	}
}

func TestAuthService_AutoDetectPreferredCurrencyOnSignup(t *testing.T) {
	dsn := fmt.Sprintf("file:memdb_auth_curr_%d?mode=memory", time.Now().UnixNano())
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
		&models.Group{},
		&models.GroupMember{},
	); err != nil {
		t.Fatalf("failed to migrate schema: %v", err)
	}

	authSvc := NewAuthService(db)

	// 1. Google signup persists normalized region currency
	_, _, uUS, err := authSvc.CompleteGoogleSignup(dto.CompleteGoogleSignupRequest{
		GoogleID:          "gid_us_1",
		Email:             "us_user@example.com",
		FullName:          "US User",
		Mobile:            "9876500001",
		PreferredCurrency: "usd",
	})
	if err != nil {
		t.Fatalf("CompleteGoogleSignup US failed: %v", err)
	}
	if uUS.PreferredCurrency != "USD" {
		t.Fatalf("expected USD on signup, got %s", uUS.PreferredCurrency)
	}

	// 2. Completing an existing incomplete Google stub (mobile == "") applies detected currency
	stub := models.User{
		FullName:     "UK Stub",
		Email:        "uk_user@example.com",
		GoogleID:     "gid_uk_2",
		AuthProvider: "google",
	}
	if err := db.Create(&stub).Error; err != nil {
		t.Fatalf("failed to create stub: %v", err)
	}
	_, _, uUK, err := authSvc.CompleteGoogleSignup(dto.CompleteGoogleSignupRequest{
		GoogleID:          "gid_uk_2",
		Email:             "uk_user@example.com",
		FullName:          "UK User",
		Mobile:            "9876500002",
		PreferredCurrency: "gbp",
	})
	if err != nil {
		t.Fatalf("CompleteGoogleSignup UK stub failed: %v", err)
	}
	if uUK.PreferredCurrency != "GBP" {
		t.Fatalf("expected GBP on stub completion, got %s", uUK.PreferredCurrency)
	}

	// 3. Invalid currency falls back safely to INR without rejecting signup
	_, _, uFallback, err := authSvc.CompleteGoogleSignup(dto.CompleteGoogleSignupRequest{
		GoogleID:          "gid_bad_3",
		Email:             "bad_curr@example.com",
		FullName:          "Fallback User",
		Mobile:            "9876500003",
		PreferredCurrency: "XYZ",
	})
	if err != nil {
		t.Fatalf("CompleteGoogleSignup fallback failed: %v", err)
	}
	if uFallback.PreferredCurrency != models.CurrencyINR {
		t.Fatalf("expected INR fallback for XYZ, got %s", uFallback.PreferredCurrency)
	}

	// 4. Email OTP signup preserves PreferredCurrency from PendingUser to verified User
	pending := models.PendingUser{
		FullName:          "Euro Email User",
		Email:             "eur_user@example.com",
		Mobile:            "9876500004",
		PreferredCurrency: "EUR",
	}
	if err := db.Create(&pending).Error; err != nil {
		t.Fatalf("failed to create pending user: %v", err)
	}
	otpRec := models.OTPVerification{
		Email:     "eur_user@example.com",
		OTP:       "123456",
		Purpose:   "signup",
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}
	if err := db.Create(&otpRec).Error; err != nil {
		t.Fatalf("failed to create otp: %v", err)
	}
	_, _, verifiedUser, err := authSvc.VerifySignup(dto.SignupVerifyRequest{
		Email: "eur_user@example.com",
		OTP:   "123456",
	})
	if err != nil {
		t.Fatalf("VerifySignup failed: %v", err)
	}
	if verifiedUser.PreferredCurrency != "EUR" {
		t.Fatalf("expected EUR carried over from PendingUser, got %s", verifiedUser.PreferredCurrency)
	}
}
