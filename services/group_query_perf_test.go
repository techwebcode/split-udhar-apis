package services

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"split-udhar-apis/dto"
	"split-udhar-apis/migrations"
	"split-udhar-apis/models"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type sqlCaptureLogger struct {
	mu      sync.Mutex
	queries []string
}

func (l *sqlCaptureLogger) LogMode(level logger.LogLevel) logger.Interface { return l }
func (l *sqlCaptureLogger) Info(ctx context.Context, msg string, data ...interface{}) {
}
func (l *sqlCaptureLogger) Warn(ctx context.Context, msg string, data ...interface{}) {
}
func (l *sqlCaptureLogger) Error(ctx context.Context, msg string, data ...interface{}) {
}
func (l *sqlCaptureLogger) Trace(
	ctx context.Context,
	begin time.Time,
	fc func() (sql string, rowsAffected int64),
	err error,
) {
	sql, _ := fc()
	if strings.TrimSpace(sql) != "" {
		l.mu.Lock()
		l.queries = append(l.queries, sql)
		l.mu.Unlock()
	}
}

func (l *sqlCaptureLogger) reset() {
	l.mu.Lock()
	l.queries = nil
	l.mu.Unlock()
}

func (l *sqlCaptureLogger) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.queries))
	copy(out, l.queries)
	return out
}

func (l *sqlCaptureLogger) countMatching(substr string) int {
	needle := strings.ToLower(substr)
	count := 0
	for _, q := range l.snapshot() {
		if strings.Contains(strings.ToLower(q), needle) {
			count++
		}
	}
	return count
}

func setupGroupQueryPerfDB(t *testing.T) (*gorm.DB, *sqlCaptureLogger) {
	t.Helper()
	capLogger := &sqlCaptureLogger{}
	dsn := fmt.Sprintf("file:memdb_grp_perf_%d?mode=memory&cache=shared&_busy_timeout=5000", time.Now().UnixNano())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: capLogger,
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
		&models.Group{},
		&models.GroupMember{},
		&models.GroupExpense{},
		&models.GroupExpenseEditLog{},
		&models.GroupInvite{},
		&models.UserDevice{},
		&models.NotificationOutbox{},
	); err != nil {
		t.Fatalf("failed to migrate schema: %v", err)
	}
	if err := migrations.EnsureGroupExpensesCursorIndex(db); err != nil {
		t.Fatalf("failed to ensure cursor index: %v", err)
	}
	if err := migrations.EnsurePerformanceIndexes(db); err != nil {
		t.Fatalf("failed to ensure performance indexes: %v", err)
	}
	return db, capLogger
}

func TestGroupQueryOptimization_CompositeIndexesCreated(t *testing.T) {
	db, _ := setupGroupQueryPerfDB(t)

	for _, idxName := range []string{
		migrations.GroupExpensesFilterCreatedIndexName,
		migrations.GroupExpensesFilterAmountIndexName,
	} {
		if !db.Migrator().HasIndex(&models.GroupExpense{}, idxName) {
			t.Fatalf("expected group_expenses index %s to exist", idxName)
		}
	}

	for _, idxName := range []string{
		migrations.GroupMembersMobileGroupIndexName,
		migrations.GroupMembersGroupDeletedIndexName,
	} {
		if !db.Migrator().HasIndex(&models.GroupMember{}, idxName) {
			t.Fatalf("expected group_members index %s to exist", idxName)
		}
	}
}

func TestGroupQueryOptimization_DeduplicatesLookupsAndScopesQueries(t *testing.T) {
	db, capLogger := setupGroupQueryPerfDB(t)
	groupSvc := NewGroupService(db)

	users := []models.User{
		{FullName: "Creator", Email: "creator@test.com", Mobile: "+919000000001", IsVerified: true},
		{FullName: "Member Two", Email: "m2@test.com", Mobile: "+919000000002", IsVerified: true},
		{FullName: "Member Three", Email: "m3@test.com", Mobile: "+919000000003", IsVerified: true},
		{FullName: "Member Four", Email: "m4@test.com", Mobile: "+919000000004", IsVerified: true},
		{FullName: "Member Five", Email: "m5@test.com", Mobile: "+919000000005", IsVerified: true},
	}
	for i := range users {
		if err := db.Create(&users[i]).Error; err != nil {
			t.Fatalf("failed creating user %d: %v", i, err)
		}
	}

	// 1. CreateGroup: single batch user lookup, zero follow-up SELECT on groups.
	capLogger.reset()
	created, err := groupSvc.CreateGroup("+919000000001", dto.CreateGroupRequest{
		Name:        "Trip",
		Description: "Weekend",
		Members: []dto.GroupMemberReq{
			{Mobile: "+919000000002", Name: "M2"},
			{Mobile: "+919000000003", Name: "M3"},
			{Mobile: "+919000000004", Name: "M4"},
		},
	})
	if err != nil {
		t.Fatalf("CreateGroup failed: %v", err)
	}
	if got := capLogger.countMatching("from `users`"); got > 1 {
		t.Fatalf("expected at most 1 batch user lookup in CreateGroup, got %d: %v", got, capLogger.queries)
	}
	if got := capLogger.countMatching("select * from `groups`"); got != 0 {
		t.Fatalf("expected no SELECT * on groups in CreateGroup, got %d", got)
	}

	// 2. AddMember & AddGroupExpense: use GetGroupMetaByID (zero group_expenses preload SELECTs).
	time.Sleep(40 * time.Millisecond)
	capLogger.reset()
	if err := groupSvc.AddMember(created.ID, "+919000000001", dto.GroupMemberReq{
		Mobile: "+919000000005",
		Name:   "M5",
	}); err != nil {
		t.Fatalf("AddMember failed: %v", err)
	}
	if got := capLogger.countMatching("from `group_expenses`"); got != 0 {
		t.Fatalf("AddMember must not query group_expenses, got %d: %v", got, capLogger.snapshot())
	}
	if got := capLogger.countMatching("from `groups`"); got != 1 {
		t.Fatalf("AddMember should fetch groups once, got %d: %v", got, capLogger.snapshot())
	}

	// Let async notification goroutine from AddMember finish before resetting query capture.
	time.Sleep(40 * time.Millisecond)
	capLogger.reset()
	if err := groupSvc.AddGroupExpense(created.ID, "+919000000001", dto.AddGroupExpenseRequest{
		Description: "Dinner",
		Amount:      500,
		PayerMobile: "+919000000001",
	}); err != nil {
		t.Fatalf("AddGroupExpense failed: %v", err)
	}
	if got := capLogger.countMatching("from `group_expenses`"); got != 0 {
		t.Fatalf("AddGroupExpense should not SELECT group_expenses, got %d: %v", got, capLogger.snapshot())
	}
	if got := capLogger.countMatching("select * from `groups`") + capLogger.countMatching("select * from `group_expenses`") + capLogger.countMatching("select * from `group_members`"); got != 0 {
		t.Fatalf("AddGroupExpense must avoid SELECT * on group tables, queries: %v", capLogger.snapshot())
	}
	if got := capLogger.countMatching("from `groups`"); got != 1 {
		t.Fatalf("AddGroupExpense should fetch groups once, got %d: %v", got, capLogger.snapshot())
	}

	// Let async notification goroutine finish before resetting query capture.
	time.Sleep(40 * time.Millisecond)

	// 3. GetUserGroups: zero group_expenses queries, single batch users lookup, no SELECT *.
	capLogger.reset()
	groupsList, err := groupSvc.GetUserGroups("+919000000001")
	if err != nil {
		t.Fatalf("GetUserGroups failed: %v", err)
	}
	if len(groupsList) != 1 || len(groupsList[0].Members) != 5 {
		t.Fatalf("unexpected GetUserGroups payload: %+v", groupsList)
	}
	if got := capLogger.countMatching("group_expenses"); got != 0 {
		t.Fatalf("GetUserGroups must not query group_expenses across groups, got %d: %v", got, capLogger.snapshot())
	}
	if got := capLogger.countMatching("from `users`"); got > 1 {
		t.Fatalf("GetUserGroups should resolve member profiles in <=1 batch query, got %d: %v", got, capLogger.snapshot())
	}
	if got := capLogger.countMatching("select * from `groups`"); got != 0 {
		t.Fatalf("GetUserGroups must not SELECT * on groups, queries: %v", capLogger.snapshot())
	}

	// 4. GetGroupDetails & GetGroupTransactions: scoped strictly to single group_id with no SELECT * or multi-group IN.
	capLogger.reset()
	details, err := groupSvc.GetGroupDetails(created.ID, "+919000000001")
	if err != nil {
		t.Fatalf("GetGroupDetails failed: %v", err)
	}
	if len(details.Expenses) != 1 {
		t.Fatalf("expected 1 expense in GetGroupDetails, got %d", len(details.Expenses))
	}
	if got := capLogger.countMatching("from `groups`"); got != 1 {
		t.Fatalf("GetGroupDetails should query groups once, got %d: %v", got, capLogger.snapshot())
	}
	if got := capLogger.countMatching("from `users`"); got > 1 {
		t.Fatalf("GetGroupDetails should batch user lookup in <=1 query, got %d: %v", got, capLogger.snapshot())
	}
	if got := capLogger.countMatching("select * from"); got != 0 {
		t.Fatalf("GetGroupDetails must avoid SELECT *, queries: %v", capLogger.snapshot())
	}

	capLogger.reset()
	txResp, err := groupSvc.GetGroupTransactions(created.ID, "+919000000001", dto.GroupTransactionsQuery{Limit: 10})
	if err != nil {
		t.Fatalf("GetGroupTransactions failed: %v", err)
	}
	if len(txResp.Data) != 1 {
		t.Fatalf("expected 1 transaction in GetGroupTransactions, got %d", len(txResp.Data))
	}
	if got := capLogger.countMatching("select * from"); got != 0 {
		t.Fatalf("GetGroupTransactions must avoid SELECT *, queries: %v", capLogger.snapshot())
	}
	if got := capLogger.countMatching("where id in"); got != 0 {
		t.Fatalf("GetGroupTransactions must not run multi-group WHERE id IN queries: %v", capLogger.snapshot())
	}

	// 5. AcceptInvite fetches groups once (no GetByID + GetGroupDetails double fetch).
	invitee := models.User{FullName: "Invitee", Email: "inv@test.com", Mobile: "+919000000006", IsVerified: true}
	if err := db.Create(&invitee).Error; err != nil {
		t.Fatalf("failed creating invitee: %v", err)
	}
	inv, err := groupSvc.InviteMember(created.ID, "+919000000001", dto.GroupInviteRequest{Mobile: "+919000000006"})
	if err != nil {
		t.Fatalf("InviteMember failed: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	capLogger.reset()
	acceptedGroup, err := groupSvc.AcceptInvite(inv.ID, "+919000000006")
	if err != nil {
		t.Fatalf("AcceptInvite failed: %v", err)
	}
	if len(acceptedGroup.Members) != 6 {
		t.Fatalf("expected 6 members after AcceptInvite, got %d", len(acceptedGroup.Members))
	}
	if got := capLogger.countMatching("from `groups`"); got != 1 {
		t.Fatalf("AcceptInvite should query groups once (not twice), got %d: %v", got, capLogger.snapshot())
	}
}
