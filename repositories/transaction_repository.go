package repositories

import (
	"split-udhar-apis/models"
	"split-udhar-apis/utils"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
)

type removedFriendsTableState struct {
	once   sync.Once
	mu     sync.Mutex
	exists atomic.Bool
}

var removedFriendsTableStates sync.Map

func (r *TransactionRepository) getRemovedFriendsState() *removedFriendsTableState {
	var key any = r.DB
	if r.DB != nil {
		if sqlDB, err := r.DB.DB(); err == nil && sqlDB != nil {
			key = sqlDB
		} else if r.DB.ConnPool != nil {
			key = r.DB.ConnPool
		}
	}
	if cached, ok := removedFriendsTableStates.Load(key); ok {
		return cached.(*removedFriendsTableState)
	}
	fresh := &removedFriendsTableState{}
	actual, _ := removedFriendsTableStates.LoadOrStore(key, fresh)
	return actual.(*removedFriendsTableState)
}

func (r *TransactionRepository) hasRemovedFriendsTable() bool {
	if r.DB == nil {
		return false
	}
	state := r.getRemovedFriendsState()
	state.once.Do(func() {
		state.exists.Store(r.DB.Migrator().HasTable(&models.RemovedFriend{}))
	})
	return state.exists.Load()
}

func (r *TransactionRepository) ensureRemovedFriendsTable() error {
	if r.hasRemovedFriendsTable() {
		return nil
	}
	state := r.getRemovedFriendsState()
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.exists.Load() {
		return nil
	}
	if err := r.DB.AutoMigrate(&models.RemovedFriend{}); err != nil {
		return err
	}
	state.exists.Store(true)
	return nil
}

type TransactionRepository struct {
	DB *gorm.DB
}

func NewTransactionRepository(db *gorm.DB) *TransactionRepository {
	return &TransactionRepository{
		DB: db,
	}
}

// WithTx returns a repository bound to tx, so a caller can run several writes
// inside one database transaction and have them roll back together.
func (r *TransactionRepository) WithTx(tx *gorm.DB) *TransactionRepository {
	return &TransactionRepository{DB: tx}
}

func (r *TransactionRepository) Create(transaction *models.Transaction) error {
	if transaction != nil {
		if norm := utils.NormalizeMobile(transaction.FromMobile); norm != "" {
			transaction.FromMobile = norm
		}
		if norm := utils.NormalizeMobile(transaction.ToMobile); norm != "" {
			transaction.ToMobile = norm
		}
	}
	return r.DB.Create(transaction).Error
}

func (r *TransactionRepository) Delete(id uint) error {
	return r.DB.Delete(&models.Transaction{}, id).Error
}

func extractTenDigits(mobile string) string {
	return utils.NormalizeMobile(mobile)
}

// personalOnlyScope restricts transaction queries strictly to 1-to-1 personal
// ledger rows, excluding any group-linked or group-type transactions.
func (r *TransactionRepository) personalOnlyScope(db *gorm.DB) *gorm.DB {
	return db.Where(
		"transactions.group_id IS NULL AND (transactions.expense_type IS NULL OR transactions.expense_type = '' OR transactions.expense_type != ?)",
		models.ExpenseGroup,
	)
}

// dashboardTxColumns projects only the transaction columns needed by the dashboard
// and 1-on-1 ledger views, avoiding pulling unused audit/soft-delete columns.
const dashboardTxColumns = "transactions.id, transactions.created_at, transactions.reference_id, transactions.from_mobile, transactions.to_mobile, transactions.type, transactions.amount, transactions.note, transactions.contact_name, transactions.expense_type, transactions.group_id, transactions.group_expense_id, transactions.status, transactions.transaction_date, transactions.created_by, transactions.is_archived, transactions.is_edited, transactions.is_deleted, transactions.previous_amount, transactions.previous_note, transactions.edited_at"

// DashboardAggregate holds pre-aggregated personal ledger totals computed directly in SQL.
type DashboardAggregate struct {
	MaineDiya         float64 `gorm:"column:maine_diya" json:"maine_diya"`
	MaineLiya         float64 `gorm:"column:maine_liya" json:"maine_liya"`
	NetBalance        float64 `gorm:"column:net_balance" json:"net_balance"`
	TotalTransactions int64   `gorm:"column:total_transactions" json:"total_transactions"`
}

func (r *TransactionRepository) GetTransactionsBetween(userMobile, otherMobile string) ([]models.Transaction, error) {
	normUser := utils.NormalizeMobile(userMobile)
	normOther := utils.NormalizeMobile(otherMobile)
	if normUser == "" || normOther == "" {
		return []models.Transaction{}, nil
	}

	var transactions []models.Transaction
	err := r.personalOnlyScope(r.DB.Model(&models.Transaction{})).
		Select(dashboardTxColumns).
		Where(
			"((transactions.from_mobile = ? AND transactions.to_mobile = ?) OR (transactions.from_mobile = ? AND transactions.to_mobile = ?))",
			normUser, normOther,
			normOther, normUser,
		).
		Order("transactions.transaction_date DESC, transactions.id DESC").
		Find(&transactions).Error

	return transactions, err
}

// GetUserTransactions fetches the authenticated user's 1-on-1 non-group transactions
// with a single deduplicated, parameterized SELECT ordered newest-first by created_at.
func (r *TransactionRepository) GetUserTransactions(userMobile string) ([]models.Transaction, error) {
	normUser := utils.NormalizeMobile(userMobile)
	if normUser == "" {
		return []models.Transaction{}, nil
	}

	var transactions []models.Transaction
	err := r.personalOnlyScope(r.DB.Model(&models.Transaction{})).
		Select(dashboardTxColumns).
		Where(
			"(transactions.from_mobile = ? OR transactions.to_mobile = ?)",
			normUser, normUser,
		).
		Order("transactions.created_at DESC, transactions.id DESC").
		Find(&transactions).Error

	return transactions, err
}

// GetDashboardAggregates computes maine_diya, maine_liya, net_balance, and
// total_transactions in a single SQL aggregate query with self-entry protection.
func (r *TransactionRepository) GetDashboardAggregates(mobile string) (*DashboardAggregate, error) {
	normMobile := utils.NormalizeMobile(mobile)
	if normMobile == "" {
		return &DashboardAggregate{}, nil
	}

	var agg DashboardAggregate
	err := r.DB.Raw(
		`SELECT
			COALESCE(SUM(CASE
				WHEN from_mobile = ? AND to_mobile != ? THEN amount
				ELSE 0
			END), 0) AS maine_diya,
			COALESCE(SUM(CASE
				WHEN to_mobile = ? AND from_mobile != ? THEN amount
				ELSE 0
			END), 0) AS maine_liya,
			COALESCE(SUM(CASE
				WHEN from_mobile = ? AND to_mobile != ? THEN amount
				WHEN to_mobile = ? AND from_mobile != ? THEN -amount
				ELSE 0
			END), 0) AS net_balance,
			COUNT(CASE
				WHEN (from_mobile = ? AND to_mobile != ?)
				  OR (to_mobile = ? AND from_mobile != ?) THEN 1
				ELSE NULL
			END) AS total_transactions
		FROM transactions
		WHERE deleted_at IS NULL
		  AND group_id IS NULL
		  AND (expense_type IS NULL OR expense_type = '' OR expense_type != ?)
		  AND is_deleted = ?
		  AND is_archived = ?
		  AND (from_mobile = ? OR to_mobile = ?)`,
		normMobile, normMobile,
		normMobile, normMobile,
		normMobile, normMobile,
		normMobile, normMobile,
		normMobile, normMobile,
		normMobile, normMobile,
		models.ExpenseGroup,
		false,
		false,
		normMobile, normMobile,
	).Scan(&agg).Error
	if err != nil {
		return nil, err
	}

	return &agg, nil
}

func (r *TransactionRepository) GetByID(id uint) (*models.Transaction, error) {

	var transaction models.Transaction

	err := r.DB.First(&transaction, id).Error
	if err != nil {
		return nil, err
	}

	return &transaction, nil
}

func (r *TransactionRepository) Update(transaction *models.Transaction) error {
	return r.DB.Save(transaction).Error
}

// DeleteByGroupExpense removes the per-member transactions generated by a group
// expense. Used when that expense is edited or deleted, so the personal ledger
// does not keep rows for a split that no longer exists.
func (r *TransactionRepository) DeleteByGroupExpense(expenseID uint) error {
	_ = r.DB.Model(&models.Transaction{}).
		Where("group_expense_id = ?", expenseID).
		Updates(map[string]interface{}{
			"is_deleted": true,
		}).Error
	return r.DB.Where("group_expense_id = ?", expenseID).
		Delete(&models.Transaction{}).Error
}

func (r *TransactionRepository) CreateEditLog(log *models.TransactionEditLog) error {
	return r.DB.Create(log).Error
}

// HideFriend records a one-directional hidden-friend preference for userMobile
// without touching transaction rows or affecting friendMobile's dashboard.
func (r *TransactionRepository) HideFriend(userMobile, friendMobile string) error {
	normUser := utils.NormalizeMobile(userMobile)
	normFriend := utils.NormalizeMobile(friendMobile)
	if normUser == "" || normFriend == "" {
		return nil
	}
	if err := r.ensureRemovedFriendsTable(); err != nil {
		return err
	}

	now := time.Now()
	var existing models.RemovedFriend
	err := r.DB.Where("user_mobile = ? AND friend_mobile = ?", normUser, normFriend).
		First(&existing).Error
	if err == nil {
		return r.DB.Model(&existing).Update("removed_at", now).Error
	}

	entry := models.RemovedFriend{
		UserMobile:   normUser,
		FriendMobile: normFriend,
		RemovedAt:    now,
	}
	return r.DB.Create(&entry).Error
}

// UnhideFriendPair removes hidden-friend markers between two mobiles in either
// direction (used when new personal transactions are created).
func (r *TransactionRepository) UnhideFriendPair(mobileA, mobileB string) error {
	normA := utils.NormalizeMobile(mobileA)
	normB := utils.NormalizeMobile(mobileB)
	if normA == "" || normB == "" {
		return nil
	}
	if !r.hasRemovedFriendsTable() {
		return nil
	}
	return r.DB.Where(
		"(user_mobile = ? AND friend_mobile = ?) OR (user_mobile = ? AND friend_mobile = ?)",
		normA, normB,
		normB, normA,
	).Delete(&models.RemovedFriend{}).Error
}

// RestoreFriend deletes only userMobile's one-directional hidden-friend marker
// for friendMobile, leaving any transactions and the peer's own hidden settings untouched.
func (r *TransactionRepository) RestoreFriend(userMobile, friendMobile string) error {
	normUser := utils.NormalizeMobile(userMobile)
	normFriend := utils.NormalizeMobile(friendMobile)
	if normUser == "" || normFriend == "" {
		return nil
	}
	if !r.hasRemovedFriendsTable() {
		return nil
	}
	return r.DB.Where(
		"user_mobile = ? AND friend_mobile = ?",
		normUser, normFriend,
	).Delete(&models.RemovedFriend{}).Error
}

// GetHiddenFriendsMap returns normalized friendMobile -> removedAt solely for
// userMobile so removals stay scoped to the user who removed the contact.
func (r *TransactionRepository) GetHiddenFriendsMap(userMobile string) (map[string]time.Time, error) {
	hidden := make(map[string]time.Time)
	if !r.hasRemovedFriendsTable() {
		return hidden, nil
	}
	normUser := utils.NormalizeMobile(userMobile)
	if normUser == "" {
		return hidden, nil
	}

	var rows []models.RemovedFriend
	if err := r.DB.Where("user_mobile = ?", normUser).Find(&rows).Error; err != nil {
		return hidden, err
	}
	for _, row := range rows {
		key := utils.NormalizeMobile(row.FriendMobile)
		if key != "" {
			hidden[key] = row.RemovedAt
		}
	}
	return hidden, nil
}

func (r *TransactionRepository) GetEditLogs(transactionID uint) ([]models.TransactionEditLog, error) {
	var logs []models.TransactionEditLog
	err := r.DB.Where("transaction_id = ?", transactionID).Order("created_at DESC").Find(&logs).Error
	return logs, err
}

func (r *TransactionRepository) GetDashboardData(mobile string) (
	given float64,
	received float64,
	count int64,
	err error,
) {
	variants := utils.MobileLookupVariants(mobile)
	if len(variants) == 0 {
		return
	}

	transactions, err := r.GetUserTransactions(mobile)
	u10 := extractTenDigits(mobile)

	if err != nil {
		return
	}

	contactBalances := make(map[string]float64)

	for _, transaction := range transactions {
		if transaction.IsDeleted || transaction.IsArchived {
			continue
		}
		// Defensive guard: group split transactions must never bleed into 1-to-1 dashboard totals
		if transaction.GroupID != nil || transaction.ExpenseType == models.ExpenseGroup {
			continue
		}
		from10 := extractTenDigits(transaction.FromMobile)
		to10 := extractTenDigits(transaction.ToMobile)
		if (transaction.FromMobile == mobile || from10 == u10) &&
			(transaction.ToMobile == mobile || to10 == u10) {
			continue
		}
		count++

		var otherContact string
		if transaction.FromMobile == mobile || from10 == u10 {
			otherContact = to10
			if otherContact == "" {
				otherContact = transaction.ToMobile
			}
			contactBalances[otherContact] += transaction.Amount
		} else if transaction.ToMobile == mobile || to10 == u10 {
			otherContact = from10
			if otherContact == "" {
				otherContact = transaction.FromMobile
			}
			contactBalances[otherContact] -= transaction.Amount
		}
	}

	// A positive net means the contact owes the user, i.e. money still to be
	// received; a negative net is money the user still owes.
	for _, net := range contactBalances {
		if net > 0 {
			received += net
		} else if net < 0 {
			given += -net
		}
	}

	return
}

func (r *TransactionRepository) GetTransactionsByMobile(
	userMobile string,
	contactMobile string,
) ([]models.Transaction, error) {
	return r.GetTransactionsBetween(userMobile, contactMobile)
}

func (r *TransactionRepository) Archive(id uint) error {
	return r.DB.Model(&models.Transaction{}).Where("id = ?", id).Update("is_archived", true).Error
}

func (r *TransactionRepository) Unarchive(id uint) error {
	return r.DB.Model(&models.Transaction{}).Where("id = ?", id).Update("is_archived", false).Error
}
