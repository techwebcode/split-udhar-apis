package services

import (
	"fmt"
	"math"
	"testing"
	"time"

	"split-udhar-apis/dto"
	"split-udhar-apis/models"
	"split-udhar-apis/repositories"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupIsolationTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:memdb_iso_%d?mode=memory&cache=shared&_busy_timeout=5000", time.Now().UnixNano())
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

	return db
}

func TestStrictIsolationBetweenOneToOneAndGroupTransactions(t *testing.T) {
	db := setupIsolationTestDB(t)
	txService := NewTransactionService(db)
	groupService := NewGroupService(db)
	userRepo := repositories.NewUserRepository(db)

	userAMobile := "9000000001"
	friendBMobile := "9876543210"
	memberCMobile := "9111111111"

	for _, u := range []models.User{
		{FullName: "Alice", Email: "alice@test.com", Mobile: userAMobile, IsVerified: true},
		{FullName: "Bob", Email: "bob@test.com", Mobile: friendBMobile, IsVerified: true},
		{FullName: "Charlie", Email: "charlie@test.com", Mobile: memberCMobile, IsVerified: true},
	} {
		user := u
		if err := userRepo.Create(&user); err != nil {
			t.Fatalf("failed to create user %s: %v", u.FullName, err)
		}
	}

	// 1. Create 1-to-1 personal transactions between Alice and Bob:
	//    Alice gave Bob 500, Bob gave Alice 100 -> Alice net 1-to-1 = +400 (Bob owes Alice 400).
	if err := txService.CreateTransaction(userAMobile, dto.CreateTransactionRequest{
		Mobile:      friendBMobile,
		ContactName: "Bob",
		Amount:      500,
		Type:        "give",
		Note:        "1-to-1 Lunch",
	}); err != nil {
		t.Fatalf("CreateTransaction give failed: %v", err)
	}
	if err := txService.CreateTransaction(userAMobile, dto.CreateTransactionRequest{
		Mobile:      friendBMobile,
		ContactName: "Bob",
		Amount:      100,
		Type:        "receive",
		Note:        "1-to-1 Partial Return",
	}); err != nil {
		t.Fatalf("CreateTransaction receive failed: %v", err)
	}

	// 2. Create two groups containing Alice and Bob (and Charlie in Group 1):
	group1, err := groupService.CreateGroup(userAMobile, dto.CreateGroupRequest{
		Name: "Goa Trip",
		Members: []dto.GroupMemberReq{
			{Mobile: friendBMobile, Name: "Bob"},
			{Mobile: memberCMobile, Name: "Charlie"},
		},
	})
	if err != nil {
		t.Fatalf("CreateGroup 1 failed: %v", err)
	}

	group2, err := groupService.CreateGroup(userAMobile, dto.CreateGroupRequest{
		Name: "Office Snacks",
		Members: []dto.GroupMemberReq{
			{Mobile: friendBMobile, Name: "Bob"},
		},
	})
	if err != nil {
		t.Fatalf("CreateGroup 2 failed: %v", err)
	}

	// 3. Add a group expense in Group 1: Bob pays 900 split 3 ways (300 each).
	//    Alice owes 300 in Group 1; Bob is owed 600 in Group 1.
	if err := groupService.AddGroupExpense(group1.ID, userAMobile, dto.AddGroupExpenseRequest{
		Description: "Hotel Booking",
		Amount:      900,
		PayerMobile: friendBMobile,
	}); err != nil {
		t.Fatalf("AddGroupExpense group 1 failed: %v", err)
	}

	// 4. Add a group expense in Group 2: Alice pays 200 split 2 ways (100 each).
	//    Alice is owed 100 in Group 2.
	if err := groupService.AddGroupExpense(group2.ID, userAMobile, dto.AddGroupExpenseRequest{
		Description: "Coffee",
		Amount:      200,
		PayerMobile: userAMobile,
	}); err != nil {
		t.Fatalf("AddGroupExpense group 2 failed: %v", err)
	}

	// 5. Verify Alice's Dashboard contains ONLY 1-to-1 totals and ONLY Bob's 1-to-1 summary.
	dash, err := txService.GetDashboard(userAMobile)
	if err != nil {
		t.Fatalf("GetDashboard failed: %v", err)
	}
	if math.Abs(dash.TotalReceived-400) > 1e-6 || math.Abs(dash.TotalGiven-0) > 1e-6 || math.Abs(dash.Balance-400) > 1e-6 {
		t.Fatalf("dashboard totals polluted by groups: got received=%.2f given=%.2f balance=%.2f, want 400/0/400",
			dash.TotalReceived, dash.TotalGiven, dash.Balance)
	}
	if dash.TotalTransactions != 2 {
		t.Fatalf("expected 2 personal transactions on dashboard, got %d", dash.TotalTransactions)
	}
	if len(dash.Summary) != 1 {
		t.Fatalf("expected 1 contact (Bob) on dashboard summary (Charlie has no 1-to-1), got %d", len(dash.Summary))
	}
	if math.Abs(dash.Summary[0].Balance-400) > 1e-6 || dash.Summary[0].TotalTransactions != 2 {
		t.Fatalf("summary for Bob polluted: balance=%.2f count=%d", dash.Summary[0].Balance, dash.Summary[0].TotalTransactions)
	}

	// 6. Verify GetAllTransactions and GetTransactionHistory(Alice, Bob) exclude all group rows.
	allPersonal, err := txService.GetAllTransactions(userAMobile)
	if err != nil {
		t.Fatalf("GetAllTransactions failed: %v", err)
	}
	if len(allPersonal) != 2 {
		t.Fatalf("expected 2 personal transactions in GetAllTransactions, got %d", len(allPersonal))
	}
	for _, tx := range allPersonal {
		if tx.GroupID != nil || tx.ExpenseType == models.ExpenseGroup {
			t.Fatalf("group transaction leaked into GetAllTransactions: %+v", tx)
		}
	}

	hist, err := txService.GetTransactionHistory(userAMobile, friendBMobile)
	if err != nil {
		t.Fatalf("GetTransactionHistory failed: %v", err)
	}
	if math.Abs(hist.TotalGiven-500) > 1e-6 || math.Abs(hist.TotalReceived-100) > 1e-6 || math.Abs(hist.Balance-400) > 1e-6 {
		t.Fatalf("1-to-1 history with Bob polluted: given=%.2f received=%.2f balance=%.2f",
			hist.TotalGiven, hist.TotalReceived, hist.Balance)
	}
	histTxns, ok := hist.Transactions.([]models.Transaction)
	if !ok || len(histTxns) != 2 {
		t.Fatalf("expected 2 personal transactions in 1-to-1 history with Bob, got %#v", hist.Transactions)
	}

	// 7. Settle inside Group 1 (Alice pays Bob 300 in Group 1).
	//    Must zero Alice's balance in Group 1, leave Group 2 untouched (+100), and leave 1-to-1 untouched (+400).
	if err := groupService.SettleGroup(group1.ID, userAMobile, dto.SettleGroupRequest{
		PayerMobile:    userAMobile,
		ReceiverMobile: friendBMobile,
		Amount:         300,
	}); err != nil {
		t.Fatalf("SettleGroup failed: %v", err)
	}

	g1Details, err := groupService.GetGroupDetails(group1.ID, userAMobile)
	if err != nil {
		t.Fatalf("GetGroupDetails 1 failed: %v", err)
	}
	for _, m := range g1Details.Members {
		if m.UserMobile == userAMobile && math.Abs(m.Balance-0) > 1e-6 {
			t.Fatalf("expected Alice's Group 1 balance to be 0 after settlement, got %.2f", m.Balance)
		}
		if m.UserMobile == friendBMobile && math.Abs(m.Balance-300) > 1e-6 {
			t.Fatalf("expected Bob's Group 1 balance to be 300 after settlement, got %.2f", m.Balance)
		}
	}

	g2Details, err := groupService.GetGroupDetails(group2.ID, userAMobile)
	if err != nil {
		t.Fatalf("GetGroupDetails 2 failed: %v", err)
	}
	for _, m := range g2Details.Members {
		if m.UserMobile == userAMobile && math.Abs(m.Balance-100) > 1e-6 {
			t.Fatalf("expected Alice's Group 2 balance to remain 100, got %.2f", m.Balance)
		}
	}

	// Confirm 1-to-1 dashboard & Bob history remain completely unchanged after Group 1 settlement.
	dashAfterSettle, err := txService.GetDashboard(userAMobile)
	if err != nil {
		t.Fatalf("GetDashboard after settle failed: %v", err)
	}
	if math.Abs(dashAfterSettle.Balance-400) > 1e-6 || dashAfterSettle.TotalTransactions != 2 {
		t.Fatalf("dashboard changed after group settlement: balance=%.2f count=%d",
			dashAfterSettle.Balance, dashAfterSettle.TotalTransactions)
	}

	histAfterSettle, err := txService.GetTransactionHistory(userAMobile, friendBMobile)
	if err != nil {
		t.Fatalf("GetTransactionHistory after settle failed: %v", err)
	}
	if math.Abs(histAfterSettle.Balance-400) > 1e-6 {
		t.Fatalf("1-to-1 balance with Bob changed after group settlement: %.2f", histAfterSettle.Balance)
	}

	// 8. Verify 1-to-1 mutation endpoints reject group-linked transaction rows.
	var groupTx models.Transaction
	if err := db.Where("group_id = ?", group1.ID).First(&groupTx).Error; err != nil {
		t.Fatalf("expected group transaction row in DB: %v", err)
	}
	if err := txService.UpdateTransaction(groupTx.ID, userAMobile, dto.UpdateTransactionRequest{Amount: 999, Note: "hack"}); err == nil {
		t.Fatal("expected UpdateTransaction to reject group transaction")
	}
	if err := txService.DeleteTransaction(groupTx.ID, userAMobile); err == nil {
		t.Fatal("expected DeleteTransaction to reject group transaction")
	}
	if err := txService.ArchiveTransaction(groupTx.ID, userAMobile); err == nil {
		t.Fatal("expected ArchiveTransaction to reject group transaction")
	}
	if err := txService.UnarchiveTransaction(groupTx.ID, userAMobile); err == nil {
		t.Fatal("expected UnarchiveTransaction to reject group transaction")
	}
}
