package repositories

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"split-udhar-apis/migrations"
	"split-udhar-apis/models"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupPerfTestDB(t *testing.T, migrateRemovedFriends bool) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:memdb_perf_%d?mode=memory&cache=shared&_busy_timeout=5000", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	if err := db.AutoMigrate(&models.User{}, &models.Transaction{}); err != nil {
		t.Fatalf("failed to migrate core schema: %v", err)
	}
	if migrateRemovedFriends {
		if err := db.AutoMigrate(&models.RemovedFriend{}); err != nil {
			t.Fatalf("failed to migrate removed_friends: %v", err)
		}
	}
	return db
}

func TestTransactionRepository_UnionBranchesAndPerformanceIndexes(t *testing.T) {
	db := setupPerfTestDB(t, true)
	if err := migrations.EnsurePerformanceIndexes(db); err != nil {
		t.Fatalf("EnsurePerformanceIndexes failed: %v", err)
	}
	// Idempotent second call must also succeed without error.
	if err := migrations.EnsurePerformanceIndexes(db); err != nil {
		t.Fatalf("second EnsurePerformanceIndexes call failed: %v", err)
	}
	if !db.Migrator().HasIndex(&models.Transaction{}, migrations.TxFromGroupDeletedDateIndexName) {
		t.Fatalf("expected index %s to exist", migrations.TxFromGroupDeletedDateIndexName)
	}
	if !db.Migrator().HasIndex(&models.Transaction{}, migrations.TxToGroupDeletedDateIndexName) {
		t.Fatalf("expected index %s to exist", migrations.TxToGroupDeletedDateIndexName)
	}
	for _, idxName := range []string{
		migrations.TxPersonalFromIndexName,
		migrations.TxPersonalToIndexName,
		migrations.TxPersonalFlagsExpenseIndexName,
	} {
		if !db.Migrator().HasIndex(&models.Transaction{}, idxName) {
			t.Fatalf("expected index %s to exist", idxName)
		}
	}

	repo := NewTransactionRepository(db)
	now := time.Now().UTC()
	gid := uint(42)

	rows := []models.Transaction{
		{
			ReferenceID:     "TX-1",
			FromMobile:      "9000000001",
			ToMobile:        "+919876543210",
			Amount:          200,
			Type:            models.TransactionGive,
			ExpenseType:     models.ExpensePersonal,
			TransactionDate: now.Add(-2 * time.Hour),
		},
		{
			ReferenceID:     "TX-2",
			FromMobile:      "9876543210",
			ToMobile:        "+919000000001",
			Amount:          50,
			Type:            models.TransactionReceive,
			ExpenseType:     models.ExpensePersonal,
			TransactionDate: now.Add(-1 * time.Hour),
		},
		{
			ReferenceID:     "TX-SELF-OR-GROUP",
			FromMobile:      "9000000001",
			ToMobile:        "9876543210",
			Amount:          999,
			Type:            models.TransactionGive,
			ExpenseType:     models.ExpenseGroup,
			GroupID:         &gid,
			TransactionDate: now,
		},
	}
	for i := range rows {
		if err := repo.Create(&rows[i]); err != nil {
			t.Fatalf("seed tx %d failed: %v", i, err)
		}
	}

	if err := repo.Create(&models.Transaction{
		ReferenceID:     "TX-SELF-ENTRY",
		FromMobile:      "9000000001",
		ToMobile:        "+919000000001",
		Amount:          777,
		Type:            models.TransactionGive,
		ExpenseType:     models.ExpensePersonal,
		TransactionDate: now,
	}); err != nil {
		t.Fatalf("seed self tx failed: %v", err)
	}

	got, err := repo.GetUserTransactions("9000000001")
	if err != nil {
		t.Fatalf("GetUserTransactions failed: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 non-group rows, got %d (%+v)", len(got), got)
	}
	// Ordered by created_at DESC, id DESC
	if got[0].ID < got[1].ID || got[1].ID < got[2].ID {
		t.Fatalf("expected descending order by created_at/id, got IDs [%d, %d, %d]", got[0].ID, got[1].ID, got[2].ID)
	}

	between, err := repo.GetTransactionsBetween("9000000001", "9876543210")
	if err != nil {
		t.Fatalf("GetTransactionsBetween failed: %v", err)
	}
	if len(between) != 2 {
		t.Fatalf("expected 2 txns between Alice & Bob, got %d", len(between))
	}

	agg, err := repo.GetDashboardAggregates("9000000001")
	if err != nil {
		t.Fatalf("GetDashboardAggregates failed: %v", err)
	}
	// Self-entry (TX-SELF-ENTRY = 777) must NOT inflate maine_diya, maine_liya, or total_transactions
	if agg.MaineDiya != 200 || agg.MaineLiya != 50 || agg.NetBalance != 150 || agg.TotalTransactions != 2 {
		t.Fatalf("unexpected dashboard aggregate totals: %+v", agg)
	}

	given, received, count, err := repo.GetDashboardData("9000000001")
	if err != nil {
		t.Fatalf("GetDashboardData failed: %v", err)
	}
	if count != 2 || given != 0 || received != 150 {
		t.Fatalf("unexpected dashboard net totals: given=%.2f received=%.2f count=%d", given, received, count)
	}
}

func TestTransactionRepository_RemovedFriendsCheckCachedWithoutSchemaQueries(t *testing.T) {
	db := setupPerfTestDB(t, true)
	repo := NewTransactionRepository(db)

	var mu sync.Mutex
	schemaQueries := 0
	cbName := fmt.Sprintf("test:count_schema_%d", time.Now().UnixNano())
	_ = db.Callback().Raw().Before("gorm:raw").Register(cbName, func(tx *gorm.DB) {
		sql := strings.ToLower(tx.Statement.SQL.String())
		if strings.Contains(sql, "sqlite_master") || strings.Contains(sql, "information_schema") {
			mu.Lock()
			schemaQueries++
			mu.Unlock()
		}
	})
	_ = db.Callback().Query().Before("gorm:query").Register(cbName, func(tx *gorm.DB) {
		sql := strings.ToLower(tx.Statement.SQL.String())
		if strings.Contains(sql, "sqlite_master") || strings.Contains(sql, "information_schema") {
			mu.Lock()
			schemaQueries++
			mu.Unlock()
		}
	})

	for i := 0; i < 5; i++ {
		if _, err := repo.GetHiddenFriendsMap("9000000001"); err != nil {
			t.Fatalf("GetHiddenFriendsMap call %d failed: %v", i, err)
		}
	}

	mu.Lock()
	observed := schemaQueries
	mu.Unlock()
	if observed > 1 {
		t.Fatalf("expected cached table check to hit schema at most once across 5 calls, saw %d", observed)
	}
}

func TestUserRepository_GetByIDCacheAndInvalidation(t *testing.T) {
	db := setupUserRepoTestDB(t)
	repo := NewUserRepository(db)

	u := models.User{FullName: "Cache User", Email: "cache@example.com", Mobile: "9111222333"}
	if err := repo.Create(&u); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	first, err := repo.GetByID(u.ID)
	if err != nil || first.FullName != "Cache User" {
		t.Fatalf("first GetByID failed: %+v err=%v", first, err)
	}

	// Raw DB mutation should stay hidden until TTL or explicit Update invalidation
	if err := db.Exec("UPDATE users SET full_name = 'Raw Bypass' WHERE id = ?", u.ID).Error; err != nil {
		t.Fatalf("raw update failed: %v", err)
	}
	cached, err := repo.GetByID(u.ID)
	if err != nil || cached.FullName != "Cache User" {
		t.Fatalf("expected cached FullName 'Cache User', got %+v err=%v", cached, err)
	}

	u.FullName = "Updated User"
	if err := repo.Update(&u); err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	afterUpdate, err := repo.GetByID(u.ID)
	if err != nil || afterUpdate.FullName != "Updated User" {
		t.Fatalf("expected invalidated name 'Updated User', got %+v err=%v", afterUpdate, err)
	}
}

func TestUserRepository_MobileChangeInvalidatesOldKeyAndRaceSafeCopies(t *testing.T) {
	db := setupUserRepoTestDB(t)
	repo := NewUserRepository(db)

	u := models.User{FullName: "Swap Mobile", Email: "swap@example.com", Mobile: "9111000111"}
	if err := repo.Create(&u); err != nil {
		t.Fatalf("Create failed: %v", err)
	}

	// Populate both GetByID and mobileCache (including trimmed formatted lookup key)
	_, _ = repo.GetByID(u.ID)
	batch1, err := repo.GetByMobiles([]string{"+91 91110 00111", "9999888777"})
	if err != nil {
		t.Fatalf("GetByMobiles failed: %v", err)
	}
	if batch1["+91 91110 00111"] == nil || batch1["+919111000111"] == nil {
		t.Fatalf("expected formatted and normalized E.164 keys on miss, got %+v", batch1)
	}

	// Mutate returned copy outside repo; cached entry must stay intact
	batch1["+919111000111"].FullName = "Mutated Caller Copy"
	batchHit, err := repo.GetByMobiles([]string{"9111000111"})
	if err != nil || batchHit["+919111000111"] == nil || batchHit["+919111000111"].FullName != "Swap Mobile" {
		t.Fatalf("caller mutation leaked into cache: %+v err=%v", batchHit["+919111000111"], err)
	}

	// Update user's mobile to a new number; old mobile must be evicted from mobileCache
	u.Mobile = "9222000222"
	if err := repo.Update(&u); err != nil {
		t.Fatalf("Update mobile failed: %v", err)
	}
	afterOldLookup, err := repo.GetByMobiles([]string{"9111000111"})
	if err != nil {
		t.Fatalf("GetByMobiles old failed: %v", err)
	}
	if afterOldLookup["+919111000111"] != nil || afterOldLookup["9111000111"] != nil {
		t.Fatalf("expected old mobile to be invalidated after Update, got %+v", afterOldLookup["+919111000111"])
	}
	afterNewLookup, err := repo.GetByMobiles([]string{"9222000222"})
	if err != nil || afterNewLookup["+919222000222"] == nil {
		t.Fatalf("expected new mobile to resolve cleanly, got %+v err=%v", afterNewLookup, err)
	}

	// Concurrent GetByMobiles / GetByID calls for go test -race safety
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				_, _ = repo.GetByMobiles([]string{"9222000222", "9111000111"})
				_, _ = repo.GetByID(u.ID)
			}
		}()
	}
	wg.Wait()
}

func TestNotificationOutbox_CompositePollIndexAndLegacyDrop(t *testing.T) {
	db := setupPerfTestDB(t, false)
	if err := db.AutoMigrate(&models.NotificationOutbox{}); err != nil {
		t.Fatalf("AutoMigrate NotificationOutbox failed: %v", err)
	}

	legacyIndexes := []struct {
		name string
		col  string
	}{
		{"idx_notification_outboxes_deleted_at", "deleted_at"},
		{"idx_notification_outboxes_status", "status"},
		{"idx_notification_outboxes_next_retry_at", "next_retry_at"},
		{"idx_notification_outboxes_locked_at", "locked_at"},
	}

	for _, idx := range legacyIndexes {
		if db.Migrator().HasIndex(&models.NotificationOutbox{}, idx.name) {
			t.Fatalf("fresh AutoMigrate should not create legacy index %s", idx.name)
		}
		if err := db.Exec(fmt.Sprintf("CREATE INDEX %s ON notification_outboxes (%s)", idx.name, idx.col)).Error; err != nil {
			t.Fatalf("failed to seed legacy index %s: %v", idx.name, err)
		}
	}

	if err := migrations.EnsurePerformanceIndexes(db); err != nil {
		t.Fatalf("EnsurePerformanceIndexes failed: %v", err)
	}
	if err := migrations.EnsurePerformanceIndexes(db); err != nil {
		t.Fatalf("second EnsurePerformanceIndexes call failed: %v", err)
	}

	if !db.Migrator().HasIndex(&models.NotificationOutbox{}, migrations.OutboxPollIndexName) {
		t.Fatalf("expected composite index %s to exist", migrations.OutboxPollIndexName)
	}
	for _, idx := range legacyIndexes {
		if db.Migrator().HasIndex(&models.NotificationOutbox{}, idx.name) {
			t.Fatalf("expected legacy index %s to be dropped", idx.name)
		}
	}
}
