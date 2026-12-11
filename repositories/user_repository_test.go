package repositories

import (
	"fmt"
	"testing"
	"time"

	"split-udhar-apis/models"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupUserRepoTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:memdb_user_repo_%d?mode=memory&cache=shared&_busy_timeout=5000", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open sqlite db: %v", err)
	}
	if err := db.AutoMigrate(&models.User{}); err != nil {
		t.Fatalf("failed to migrate user schema: %v", err)
	}
	return db
}

func TestUserRepository_GetByMobileAndGetByMobilesIndexedVariants(t *testing.T) {
	db := setupUserRepoTestDB(t)
	repo := NewUserRepository(db)

	seed := []models.User{
		{FullName: "Alice", Email: "alice@example.com", Mobile: "9161826834"},
		{FullName: "Bob", Email: "bob@example.com", Mobile: "+916394485721"},
		{FullName: "Charlie", Email: "charlie@example.com", Mobile: "07607063760"},
	}
	for i := range seed {
		if err := repo.Create(&seed[i]); err != nil {
			t.Fatalf("failed to seed user %d: %v", i, err)
		}
	}

	u1, err := repo.GetByMobile("+91 91618 26834")
	if err != nil || u1 == nil || u1.FullName != "Alice" {
		t.Fatalf("expected Alice for +91 variant, got %+v err=%v", u1, err)
	}

	u2, err := repo.GetByMobile("6394485721")
	if err != nil || u2 == nil || u2.FullName != "Bob" {
		t.Fatalf("expected Bob for 10-digit lookup, got %+v err=%v", u2, err)
	}

	batch, err := repo.GetByMobiles([]string{
		"+919161826834",
		"6394485721",
		"7607063760",
		"9999999999",
	})
	if err != nil {
		t.Fatalf("batch lookup failed: %v", err)
	}
	if batch["+919161826834"] == nil || batch["+919161826834"].FullName != "Alice" {
		t.Fatalf("expected Alice in batch map, got %+v", batch["+919161826834"])
	}
	if batch["+916394485721"] == nil || batch["+916394485721"].FullName != "Bob" {
		t.Fatalf("expected Bob in batch map, got %+v", batch["+916394485721"])
	}
	if batch["+917607063760"] == nil || batch["+917607063760"].FullName != "Charlie" {
		t.Fatalf("expected Charlie in batch map, got %+v", batch["+917607063760"])
	}
	if batch["+919999999999"] != nil || batch["9999999999"] != nil {
		t.Fatalf("expected unregistered mobile to be absent, got %+v", batch["+919999999999"])
	}

	// Verify repeat calls use in-memory cache (0 DB hits) and Create invalidates cache cleanly
	if err := db.Exec("UPDATE users SET full_name = 'Alice Updated Raw' WHERE mobile = '+919161826834'").Error; err != nil {
		t.Fatalf("raw sql update failed: %v", err)
	}
	cachedBatch, err := repo.GetByMobiles([]string{"9161826834"})
	if err != nil || cachedBatch["+919161826834"] == nil || cachedBatch["+919161826834"].FullName != "Alice" {
		t.Fatalf("expected cached Alice before TTL expiry, got %+v err=%v", cachedBatch["+919161826834"], err)
	}

	newUser := models.User{FullName: "Diana", Email: "diana@example.com", Mobile: "8888777766"}
	if err := repo.Create(&newUser); err != nil {
		t.Fatalf("create failed: %v", err)
	}
	refreshedBatch, err := repo.GetByMobiles([]string{"8888777766"})
	if err != nil || refreshedBatch["+918888777766"] == nil || refreshedBatch["+918888777766"].FullName != "Diana" {
		t.Fatalf("expected Diana immediately after Create cache invalidation, got %+v err=%v", refreshedBatch["+918888777766"], err)
	}
}
