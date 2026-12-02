package services

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"split-udhar-apis/dto"
	"split-udhar-apis/migrations"
	"split-udhar-apis/models"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupPaginationTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:memdb_pag_%d?mode=memory&cache=shared&_busy_timeout=5000", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}

	if err := db.AutoMigrate(
		&models.User{},
		&models.Transaction{},
		&models.TransactionEditLog{},
		&models.Group{},
		&models.GroupMember{},
		&models.GroupExpense{},
		&models.GroupExpenseEditLog{},
		&models.UserDevice{},
		&models.NotificationOutbox{},
	); err != nil {
		t.Fatalf("failed to migrate schema: %v", err)
	}

	if err := migrations.EnsureGroupExpensesCursorIndex(db); err != nil {
		t.Fatalf("failed to ensure cursor index: %v", err)
	}

	return db
}

func seedPaginationGroup(t *testing.T, db *gorm.DB) (models.Group, string, string) {
	t.Helper()
	userA := "9876543210"
	userB := "9123456789"

	group := models.Group{
		Name:      "Pagination Test Group",
		CreatedBy: userA,
		Members: []models.GroupMember{
			{UserMobile: userA, UserName: "Alice", Balance: 350.0},
			{UserMobile: userB, UserName: "Bob", Balance: -350.0},
		},
	}
	if err := db.Create(&group).Error; err != nil {
		t.Fatalf("failed to seed group: %v", err)
	}
	return group, userA, userB
}

func TestEnsureGroupExpensesCursorIndexIdempotent(t *testing.T) {
	db := setupPaginationTestDB(t)

	if !db.Migrator().HasIndex(&models.GroupExpense{}, migrations.GroupExpensesCursorIndexName) {
		t.Fatalf("expected composite cursor index %s to exist", migrations.GroupExpensesCursorIndexName)
	}

	// Second call must be safe and non-destructive
	if err := migrations.EnsureGroupExpensesCursorIndex(db); err != nil {
		t.Fatalf("expected idempotent index check to succeed, got: %v", err)
	}
}

func TestGetGroupTransactions_CompositeCursorTieBreakerNoDuplicatesOrSkips(t *testing.T) {
	db := setupPaginationTestDB(t)
	group, userA, userB := seedPaginationGroup(t, db)
	groupSvc := NewGroupService(db)

	sharedTs := time.Date(2026, time.November, 15, 14, 30, 0, 0, time.Local)
	// Insert 5 expenses sharing the exact same timestamp, plus 2 earlier ones.
	for i := 1; i <= 7; i++ {
		ts := sharedTs
		if i > 5 {
			ts = sharedTs.Add(-time.Duration(i) * time.Minute)
		}
		payer := userA
		if i%2 == 0 {
			payer = userB
		}
		exp := models.GroupExpense{
			Model:       gorm.Model{CreatedAt: ts, UpdatedAt: ts},
			GroupID:     group.ID,
			Description: fmt.Sprintf("Tx-%d", i),
			Amount:      float64(i * 100),
			PayerMobile: payer,
			PayerName:   "Member",
			CreatedBy:   userA,
			Kind:        models.GroupExpenseKindExpense,
			ExpenseDate: &ts,
		}
		if err := db.Create(&exp).Error; err != nil {
			t.Fatalf("failed inserting expense %d: %v", i, err)
		}
	}

	seenIDs := make(map[uint]bool)
	var collected []models.GroupExpense
	var cursor string

	for page := 1; page <= 4; page++ {
		resp, err := groupSvc.GetGroupTransactions(group.ID, userA, dto.GroupTransactionsQuery{
			Limit:  2,
			Cursor: cursor,
		})
		if err != nil {
			t.Fatalf("page %d query failed: %v", page, err)
		}

		for _, item := range resp.Data {
			if seenIDs[item.ID] {
				t.Fatalf("duplicate transaction ID %d encountered on page %d", item.ID, page)
			}
			seenIDs[item.ID] = true
			collected = append(collected, item)
		}

		if page < 4 {
			if !resp.HasMore || resp.NextCursor == nil || *resp.NextCursor == "" {
				t.Fatalf("expected has_more=true and non-empty next_cursor on page %d", page)
			}
			cursor = *resp.NextCursor
		} else {
			if resp.HasMore || resp.NextCursor != nil {
				t.Fatalf("expected final page has_more=false and next_cursor=nil, got has_more=%v", resp.HasMore)
			}
		}
	}

	if len(collected) != 7 {
		t.Fatalf("expected all 7 transactions across pages without skips, got %d", len(collected))
	}

	// Verify deterministic ordering: newest CreatedAt DESC, then ID DESC for tied timestamps.
	for i := 1; i < len(collected); i++ {
		prev := collected[i-1]
		curr := collected[i]
		if prev.CreatedAt.Before(curr.CreatedAt) {
			t.Fatalf("ordering violated at index %d: %v < %v", i, prev.CreatedAt, curr.CreatedAt)
		}
		if prev.CreatedAt.Equal(curr.CreatedAt) && prev.ID <= curr.ID {
			t.Fatalf("tie-breaker ID DESC violated at index %d: %d <= %d", i, prev.ID, curr.ID)
		}
	}
}

func TestGetGroupTransactions_DefaultAndMaxLimit(t *testing.T) {
	db := setupPaginationTestDB(t)
	group, userA, _ := seedPaginationGroup(t, db)
	groupSvc := NewGroupService(db)

	baseTs := time.Date(2026, time.December, 1, 9, 0, 0, 0, time.Local)
	for i := 1; i <= 55; i++ {
		ts := baseTs.Add(time.Duration(i) * time.Minute)
		exp := models.GroupExpense{
			Model:       gorm.Model{CreatedAt: ts, UpdatedAt: ts},
			GroupID:     group.ID,
			Description: fmt.Sprintf("Bulk-%d", i),
			Amount:      10,
			PayerMobile: userA,
			Kind:        models.GroupExpenseKindExpense,
			ExpenseDate: &ts,
		}
		if err := db.Create(&exp).Error; err != nil {
			t.Fatalf("failed inserting bulk expense %d: %v", i, err)
		}
	}

	// Default limit when omitted -> 20
	defResp, err := groupSvc.GetGroupTransactions(group.ID, userA, dto.GroupTransactionsQuery{})
	if err != nil {
		t.Fatalf("default query failed: %v", err)
	}
	if len(defResp.Data) != DefaultGroupTransactionsLimit || !defResp.HasMore {
		t.Fatalf("expected default limit %d with has_more=true, got len=%d has_more=%v",
			DefaultGroupTransactionsLimit, len(defResp.Data), defResp.HasMore)
	}

	// Excessive limit capped at 50
	maxResp, err := groupSvc.GetGroupTransactions(group.ID, userA, dto.GroupTransactionsQuery{Limit: 120})
	if err != nil {
		t.Fatalf("max limit query failed: %v", err)
	}
	if len(maxResp.Data) != MaxGroupTransactionsLimit || !maxResp.HasMore {
		t.Fatalf("expected capped limit %d with has_more=true, got len=%d has_more=%v",
			MaxGroupTransactionsLimit, len(maxResp.Data), maxResp.HasMore)
	}
}

func TestGetGroupTransactions_ServerMonthAndDateFilteringWithAccurateSummary(t *testing.T) {
	db := setupPaginationTestDB(t)
	group, userA, userB := seedPaginationGroup(t, db)
	groupSvc := NewGroupService(db)

	nov1 := time.Date(2026, time.November, 5, 10, 0, 0, 0, time.Local)
	nov2 := time.Date(2026, time.November, 20, 12, 0, 0, 0, time.Local)
	novSettlement := time.Date(2026, time.November, 25, 18, 0, 0, 0, time.Local)
	dec1 := time.Date(2026, time.December, 2, 11, 0, 0, 0, time.Local)

	seed := []models.GroupExpense{
		{
			Model:       gorm.Model{CreatedAt: nov1, UpdatedAt: nov1},
			GroupID:     group.ID,
			Description: "Nov Groceries",
			Amount:      400,
			PayerMobile: userA,
			Kind:        models.GroupExpenseKindExpense,
			ExpenseDate: &nov1,
		},
		{
			Model:       gorm.Model{CreatedAt: nov2, UpdatedAt: nov2},
			GroupID:     group.ID,
			Description: "Nov Rent",
			Amount:      1200,
			PayerMobile: userB,
			Kind:        models.GroupExpenseKindExpense,
			ExpenseDate: &nov2,
		},
		{
			Model:          gorm.Model{CreatedAt: novSettlement, UpdatedAt: novSettlement},
			GroupID:        group.ID,
			Description:    "Settlement: Bob paid Alice",
			Amount:         300,
			PayerMobile:    userB,
			ReceiverMobile: userA,
			Kind:           models.GroupExpenseKindSettlement,
			ExpenseDate:    &novSettlement,
		},
		{
			Model:       gorm.Model{CreatedAt: dec1, UpdatedAt: dec1},
			GroupID:     group.ID,
			Description: "Dec Coffee",
			Amount:      250,
			PayerMobile: userA,
			Kind:        models.GroupExpenseKindExpense,
			ExpenseDate: &dec1,
		},
	}
	for i := range seed {
		if err := db.Create(&seed[i]).Error; err != nil {
			t.Fatalf("failed seeding expense: %v", err)
		}
	}

	// Request page 1 with limit=1 for November 2026; filtered_total must include BOTH
	// non-settlement November rows (400 + 1200 = 1600), not just page 1 or settlements.
	resp, err := groupSvc.GetGroupTransactions(group.ID, userA, dto.GroupTransactionsQuery{
		Month: "11",
		Year:  "2026",
		Limit: 1,
	})
	if err != nil {
		t.Fatalf("month filtered query failed: %v", err)
	}

	if len(resp.Data) != 1 || !resp.HasMore || resp.NextCursor == nil {
		t.Fatalf("expected 1 row with has_more=true, got len=%d has_more=%v", len(resp.Data), resp.HasMore)
	}
	if resp.Summary.TotalSpend != 2150 {
		t.Fatalf("expected TotalSpend=2150, got %.2f", resp.Summary.TotalSpend)
	}
	if resp.Summary.FilteredTotal != 1600 {
		t.Fatalf("expected November non-settlement FilteredTotal=1600, got %.2f", resp.Summary.FilteredTotal)
	}
	if resp.Summary.YouReceive != 350 || resp.Summary.NetBalance != 350 {
		t.Fatalf("expected member balance summary receive=350, got %+v", resp.Summary)
	}
	if len(resp.AvailableMonths) != 2 || resp.AvailableMonths[0] != "2026-12" || resp.AvailableMonths[1] != "2026-11" {
		t.Fatalf("expected available months [2026-12, 2026-11], got %v", resp.AvailableMonths)
	}

	// Verify start_date / end_date inclusive day filter
	rangeResp, err := groupSvc.GetGroupTransactions(group.ID, userA, dto.GroupTransactionsQuery{
		StartDate: "2026-11-20",
		EndDate:   "2026-11-20",
	})
	if err != nil {
		t.Fatalf("date range query failed: %v", err)
	}
	if len(rangeResp.Data) != 1 || rangeResp.Data[0].Description != "Nov Rent" {
		t.Fatalf("expected only Nov Rent on 2026-11-20, got %+v", rangeResp.Data)
	}

	// Verify invalid query & non-member guards
	_, invalidErr := groupSvc.GetGroupTransactions(group.ID, userA, dto.GroupTransactionsQuery{Cursor: "!!!not-base64"})
	var qErr *InvalidGroupQueryError
	if !errors.As(invalidErr, &qErr) {
		t.Fatalf("expected InvalidGroupQueryError on malformed cursor, got %v", invalidErr)
	}

	_, authErr := groupSvc.GetGroupTransactions(group.ID, "9999999999", dto.GroupTransactionsQuery{})
	if authErr == nil || authErr.Error() != "unauthorized access to group" {
		t.Fatalf("expected unauthorized error for non-member, got %v", authErr)
	}
}
