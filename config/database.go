package config

import (
	"fmt"
	"log"
	"os"
	"split-udhar-apis/migrations"
	"split-udhar-apis/models"
	"strconv"
	"time"

	"github.com/joho/godotenv"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func AutoMigrate(db *gorm.DB) error {
	if err := db.AutoMigrate(
		&models.User{},
		&models.PendingUser{},
		&models.OTPVerification{},
		&models.Transaction{},
		&models.TransactionEditLog{},
		&models.Group{},
		&models.GroupMember{},
		&models.GroupExpense{},
		&models.GroupExpenseEditLog{},
		&models.GroupInvite{},
		&models.UserDevice{},
		&models.NotificationOutbox{},
		&models.RemovedFriend{},
	); err != nil {
		return err
	}

	if err := migrations.MigratePhonesToE164(db); err != nil {
		return err
	}
	if err := migrations.EnsureGroupExpensesCursorIndex(db); err != nil {
		return err
	}
	if err := migrations.EnsurePerformanceIndexes(db); err != nil {
		return err
	}

	// Ensure existing users default to INR if preferred_currency is blank
	_ = db.Model(&models.User{}).
		Where("preferred_currency = '' OR preferred_currency IS NULL").
		Update("preferred_currency", models.CurrencyINR).Error

	return nil
}

var DB *gorm.DB

func ConnectDB() (*gorm.DB, error) {

	// Load .env
	if err := godotenv.Load(); err != nil {
		log.Println(".env file not found")
	}

	dsn := fmt.Sprintf(
		"%s:%s@tcp(%s:%s)/%s?charset=utf8mb4&parseTime=True&loc=Local",
		os.Getenv("DB_USER"),
		os.Getenv("DB_PASSWORD"),
		os.Getenv("DB_HOST"),
		os.Getenv("DB_PORT"),
		os.Getenv("DB_NAME"),
	)
	slowThreshold := 500 * time.Millisecond
	if raw := os.Getenv("DB_SLOW_QUERY_THRESHOLD_MS"); raw != "" {
		if ms, parseErr := strconv.Atoi(raw); parseErr == nil && ms > 0 {
			slowThreshold = time.Duration(ms) * time.Millisecond
		}
	}

	gormLogger := logger.New(
		log.New(os.Stdout, "\r\n", log.LstdFlags),
		logger.Config{
			SlowThreshold:             slowThreshold,
			LogLevel:                  logger.Warn,
			IgnoreRecordNotFoundError: true,
			Colorful:                  false,
		},
	)

	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{
		Logger: gormLogger,
	})
	if err != nil {
		return nil, err
	}

	if sqlDB, poolErr := db.DB(); poolErr == nil && sqlDB != nil {
		sqlDB.SetMaxIdleConns(25)
		sqlDB.SetMaxOpenConns(50)
		sqlDB.SetConnMaxLifetime(30 * time.Minute)
		sqlDB.SetConnMaxIdleTime(5 * time.Minute)
	}

	DB = db
	log.Println("Database connection established")
	return db, nil
}
