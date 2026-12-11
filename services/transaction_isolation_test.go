package services

import (
	"fmt"
	"math"
	"testing"
	"time"

	"split-udhar-apis/dto"
	"split-udhar-apis/models"
	"split-udhar-apis/repositories"
	"split-udhar-apis/utils"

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
		&models.RemovedFriend{},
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

func TestRemoveFriend_AsymmetricVisibility_A_vs_B(t *testing.T) {
	db := setupIsolationTestDB(t)
	txService := NewTransactionService(db)
	userRepo := repositories.NewUserRepository(db)

	aliceMobile := "9000000001"
	bobMobile := "9876543210"

	for _, u := range []models.User{
		{FullName: "Alice", Email: "alice_rm@test.com", Mobile: aliceMobile, IsVerified: true},
		{FullName: "Bob", Email: "bob_rm@test.com", Mobile: bobMobile, IsVerified: true},
	} {
		user := u
		if err := userRepo.Create(&user); err != nil {
			t.Fatalf("failed to seed user: %v", err)
		}
	}

	// Alice gives Bob 300 -> unsettled, RemoveFriend must fail
	if err := txService.CreateTransaction(aliceMobile, dto.CreateTransactionRequest{
		Mobile: bobMobile, ContactName: "Bob", Amount: 300, Type: "give", Note: "Cab",
	}); err != nil {
		t.Fatalf("CreateTransaction give failed: %v", err)
	}
	if err := txService.RemoveFriend(aliceMobile, bobMobile); err == nil {
		t.Fatal("expected RemoveFriend to reject unsettled friend")
	}

	// Settle: Alice receives 300 from Bob -> net balance = 0
	if err := txService.CreateTransaction(aliceMobile, dto.CreateTransactionRequest{
		Mobile: bobMobile, ContactName: "Bob", Amount: 300, Type: "receive", Note: "Settled",
	}); err != nil {
		t.Fatalf("CreateTransaction receive failed: %v", err)
	}
	if err := txService.RemoveFriend(aliceMobile, bobMobile); err != nil {
		t.Fatalf("expected RemoveFriend to succeed after settle, got %v", err)
	}

	// Alice's dashboard MUST NOT show Bob in summary, but still returns removed_friends = ["9876543210"]
	dashA, err := txService.GetDashboard(aliceMobile)
	if err != nil {
		t.Fatalf("GetDashboard(Alice) failed: %v", err)
	}
	if len(dashA.Summary) != 0 {
		t.Fatalf("expected Bob hidden from Alice's dashboard summary, got %d items", len(dashA.Summary))
	}
	if len(dashA.RemovedFriends) != 1 || !utils.SameMobile(dashA.RemovedFriends[0], bobMobile) || dashA.RemovedFriends[0] != "+919876543210" {
		t.Fatalf("expected removed_friends=[+919876543210] for Alice, got %+v", dashA.RemovedFriends)
	}

	// Bob's dashboard MUST STILL show Alice!
	dashB, err := txService.GetDashboard(bobMobile)
	if err != nil {
		t.Fatalf("GetDashboard(Bob) failed: %v", err)
	}
	if len(dashB.Summary) != 1 {
		t.Fatalf("expected Alice still visible on Bob's dashboard, got %d items", len(dashB.Summary))
	}
	if len(dashB.RemovedFriends) != 0 {
		t.Fatalf("expected empty removed_friends for Bob, got %+v", dashB.RemovedFriends)
	}

	// History remains preserved for Alice too
	histA, err := txService.GetTransactionHistory(aliceMobile, bobMobile)
	if err != nil {
		t.Fatalf("GetTransactionHistory failed: %v", err)
	}
	histTxns, ok := histA.Transactions.([]models.Transaction)
	if !ok || len(histTxns) != 2 {
		t.Fatalf("expected preserved 2 history items for Alice, got %+v", histA.Transactions)
	}

	// Adding a new transaction later re-surfaces Bob cleanly on Alice's dashboard
	if err := txService.CreateTransaction(bobMobile, dto.CreateTransactionRequest{
		Mobile: aliceMobile, ContactName: "Alice", Amount: 50, Type: "give", Note: "Coffee",
	}); err != nil {
		t.Fatalf("new CreateTransaction failed: %v", err)
	}
	dashAAfter, err := txService.GetDashboard(aliceMobile)
	if err != nil {
		t.Fatalf("GetDashboard(Alice) after new tx failed: %v", err)
	}
	if len(dashAAfter.Summary) != 1 {
		t.Fatalf("expected Bob to reappear on Alice's dashboard after new tx, got %d", len(dashAAfter.Summary))
	}
}

func TestRestoreFriend_ExplicitRestore_And_PostRemovalBalanceChange(t *testing.T) {
	db := setupIsolationTestDB(t)
	txService := NewTransactionService(db)
	userRepo := repositories.NewUserRepository(db)

	aliceMobile := "9000000011"
	bobMobile := "9876543211"

	for _, u := range []models.User{
		{FullName: "Alice", Email: "alice_restore@test.com", Mobile: aliceMobile, IsVerified: true},
		{FullName: "Bob", Email: "bob_restore@test.com", Mobile: bobMobile, IsVerified: true},
	} {
		user := u
		if err := userRepo.Create(&user); err != nil {
			t.Fatalf("failed to seed user: %v", err)
		}
	}

	// Seed settled 1-to-1 ledger (give 500, receive 500)
	if err := txService.CreateTransaction(aliceMobile, dto.CreateTransactionRequest{
		Mobile: bobMobile, ContactName: "Bob", Amount: 500, Type: "give", Note: "Rent",
	}); err != nil {
		t.Fatalf("CreateTransaction give failed: %v", err)
	}
	if err := txService.CreateTransaction(aliceMobile, dto.CreateTransactionRequest{
		Mobile: bobMobile, ContactName: "Bob", Amount: 500, Type: "receive", Note: "Settled",
	}); err != nil {
		t.Fatalf("CreateTransaction receive failed: %v", err)
	}

	// Both Alice and Bob independently hide each other
	if err := txService.RemoveFriend(aliceMobile, bobMobile); err != nil {
		t.Fatalf("Alice RemoveFriend failed: %v", err)
	}
	if err := txService.RemoveFriend(bobMobile, aliceMobile); err != nil {
		t.Fatalf("Bob RemoveFriend failed: %v", err)
	}

	// Verify GetRemovedFriends returns rich item metadata for Alice
	removedA, err := txService.GetRemovedFriends(aliceMobile)
	if err != nil {
		t.Fatalf("GetRemovedFriends failed: %v", err)
	}
	if len(removedA) != 1 || !utils.SameMobile(removedA[0].Mobile, bobMobile) || removedA[0].Mobile != "+919876543211" || !removedA[0].IsSettled || removedA[0].TotalTransactions != 2 {
		t.Fatalf("unexpected GetRemovedFriends payload: %+v", removedA)
	}

	// Explicit Restore by Alice: Bob returns to Alice's active dashboard, history preserved,
	// while Bob's independent removal of Alice stays untouched.
	if err := txService.RestoreFriend(aliceMobile, bobMobile); err != nil {
		t.Fatalf("RestoreFriend failed: %v", err)
	}
	removedAAfter, _ := txService.GetRemovedFriends(aliceMobile)
	if len(removedAAfter) != 0 {
		t.Fatalf("expected Alice's removed friends empty after restore, got %+v", removedAAfter)
	}
	dashA, _ := txService.GetDashboard(aliceMobile)
	if len(dashA.Summary) != 1 {
		t.Fatalf("expected Bob restored on Alice's dashboard, got %d items", len(dashA.Summary))
	}
	removedB, _ := txService.GetRemovedFriends(bobMobile)
	if len(removedB) != 1 || !utils.SameMobile(removedB[0].Mobile, aliceMobile) || removedB[0].Mobile != "+919000000011" {
		t.Fatalf("expected Bob's independent removal of Alice untouched, got %+v", removedB)
	}

	// History preserved
	histA, _ := txService.GetTransactionHistory(aliceMobile, bobMobile)
	histTxns := histA.Transactions.([]models.Transaction)
	if len(histTxns) != 2 {
		t.Fatalf("expected 2 preserved transactions after restore, got %d", len(histTxns))
	}

	// Edge Case: Re-remove Bob while settled, then edit one transaction so balance becomes non-zero
	if err := txService.RemoveFriend(aliceMobile, bobMobile); err != nil {
		t.Fatalf("second RemoveFriend failed: %v", err)
	}
	targetTxID := histTxns[0].ID
	if err := txService.UpdateTransaction(targetTxID, aliceMobile, dto.UpdateTransactionRequest{
		TransactionID: targetTxID,
		Amount:        800,
		Note:          "Adjusted rent",
	}); err != nil {
		t.Fatalf("UpdateTransaction failed: %v", err)
	}

	// Dashboard must NOT hide Bob when net balance became non-zero!
	dashAAfterEdit, err := txService.GetDashboard(aliceMobile)
	if err != nil {
		t.Fatalf("GetDashboard after edit failed: %v", err)
	}
	if len(dashAAfterEdit.Summary) != 1 || math.Abs(dashAAfterEdit.Summary[0].Balance) < 0.001 {
		t.Fatalf("expected Bob with non-zero balance visible on Alice's dashboard after edit, got %+v", dashAAfterEdit.Summary)
	}

	// Archived list must surface non-settled balance status & post-removal activity cleanly
	removedAfterEdit, err := txService.GetRemovedFriends(aliceMobile)
	if err != nil {
		t.Fatalf("GetRemovedFriends after edit failed: %v", err)
	}
	if len(removedAfterEdit) != 1 || removedAfterEdit[0].IsSettled || !removedAfterEdit[0].HasActivityAfterRemoval || math.Abs(removedAfterEdit[0].Balance) < 0.001 {
		t.Fatalf("expected GetRemovedFriends to report unsettled post-removal activity, got %+v", removedAfterEdit)
	}
}
