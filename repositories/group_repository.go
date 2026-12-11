package repositories

import (
	"math"
	"time"

	"split-udhar-apis/dto"
	"split-udhar-apis/models"
	"split-udhar-apis/utils"

	"gorm.io/gorm"
)

const (
	groupSelectColumns        = "id, created_at, updated_at, deleted_at, name, description, created_by, group_image_key"
	groupMemberSelectColumns  = "id, created_at, updated_at, deleted_at, group_id, user_id, user_mobile, user_name, balance"
	groupExpenseSelectColumns = "id, created_at, updated_at, deleted_at, group_id, description, amount, payer_mobile, payer_name, created_by, kind, receiver_mobile, split_with, expense_date, is_edited, previous_amount, previous_desc, edited_at, is_deleted, deleted_at_time, deleted_by"

	DefaultGroupDetailsExpenseLimit = 50
)

// GroupExpensePageFilter specifies SQL filter, sort, and composite cursor bounds
// for paginated group transaction queries.
type GroupExpensePageFilter struct {
	GroupID         uint
	StartTime       *time.Time
	EndTime         *time.Time
	EndInclusive    bool
	PaidByMobiles   []string
	Kind            string
	Sort            string
	CursorCreatedAt *time.Time
	CursorAmount    *float64
	CursorID        uint
	HasCursor       bool
	Limit           int
}

type GroupRepository struct {
	DB *gorm.DB
}

func NewGroupRepository(db *gorm.DB) *GroupRepository {
	return &GroupRepository{
		DB: db,
	}
}

// WithTx returns a repository bound to tx, so a caller can run several writes
// inside one database transaction and have them roll back together.
func (r *GroupRepository) WithTx(tx *gorm.DB) *GroupRepository {
	return &GroupRepository{DB: tx}
}

func (r *GroupRepository) Create(group *models.Group) error {
	return r.DB.Create(group).Error
}

func (r *GroupRepository) GetUserGroups(userMobile string) ([]models.Group, error) {
	normMobile := utils.NormalizeMobile(userMobile)
	if normMobile == "" {
		return []models.Group{}, nil
	}

	var groupIDs []uint
	err := r.DB.Model(&models.GroupMember{}).
		Distinct("group_id").
		Where("user_mobile = ?", normMobile).
		Pluck("group_id", &groupIDs).Error

	if err != nil {
		return nil, err
	}

	if len(groupIDs) == 0 {
		return []models.Group{}, nil
	}

	var groups []models.Group
	err = r.DB.
		Select(groupSelectColumns).
		Preload("Members", func(db *gorm.DB) *gorm.DB {
			return db.Select(groupMemberSelectColumns).Where("deleted_at IS NULL")
		}).
		Where("id IN ?", groupIDs).
		Order("created_at DESC").
		Find(&groups).Error
	if err != nil {
		return nil, err
	}

	for i := range groups {
		if groups[i].Expenses == nil {
			groups[i].Expenses = []models.GroupExpense{}
		}
	}
	return groups, nil
}

func (r *GroupRepository) GetByID(id uint) (*models.Group, error) {
	var group models.Group
	err := r.DB.Unscoped().
		Select(groupSelectColumns).
		Preload("Members", func(db *gorm.DB) *gorm.DB {
			return db.Select(groupMemberSelectColumns).Where("deleted_at IS NULL")
		}).
		Preload("Expenses", func(db *gorm.DB) *gorm.DB {
			return db.Select(groupExpenseSelectColumns).
				Where("deleted_at IS NULL AND is_deleted = false").
				Order("created_at DESC, id DESC").
				Limit(DefaultGroupDetailsExpenseLimit)
		}).
		First(&group, id).Error

	if err != nil {
		return nil, err
	}
	if group.Expenses == nil {
		group.Expenses = []models.GroupExpense{}
	}
	return &group, nil
}

// GetAllWithRelations loads every group with its members and expenses, for
// maintenance tasks that replay the whole ledger.
func (r *GroupRepository) GetAllWithRelations() ([]models.Group, error) {
	var groups []models.Group
	err := r.DB.Preload("Members").
		Preload("Expenses", func(db *gorm.DB) *gorm.DB {
			return db.Order("created_at ASC")
		}).
		Order("id ASC").
		Find(&groups).Error
	return groups, err
}

// SetMemberBalance overwrites a member's balance with an absolute value, as
// opposed to UpdateMemberBalance which applies a relative delta.
func (r *GroupRepository) SetMemberBalance(groupID uint, userMobile string, balance float64) error {
	if norm := utils.NormalizeMobile(userMobile); norm != "" {
		userMobile = norm
	}
	return r.DB.Model(&models.GroupMember{}).
		Where("group_id = ? AND user_mobile = ?", groupID, userMobile).
		Update("balance", balance).Error
}

func (r *GroupRepository) UpdateMemberBalance(groupID uint, userMobile string, delta float64) error {
	if norm := utils.NormalizeMobile(userMobile); norm != "" {
		userMobile = norm
	}
	return r.DB.Model(&models.GroupMember{}).
		Where("group_id = ? AND user_mobile = ?", groupID, userMobile).
		Update("balance", gorm.Expr("balance + ?", delta)).Error
}

func (r *GroupRepository) AddMember(member *models.GroupMember) error {
	if member != nil {
		if norm := utils.NormalizeMobile(member.UserMobile); norm != "" {
			member.UserMobile = norm
		}
	}
	return r.DB.Create(member).Error
}

func (r *GroupRepository) RemoveMember(groupID uint, userMobile string) error {
	if norm := utils.NormalizeMobile(userMobile); norm != "" {
		userMobile = norm
	}
	return r.DB.Where("group_id = ? AND user_mobile = ?", groupID, userMobile).
		Delete(&models.GroupMember{}).Error
}

func (r *GroupRepository) CreateExpense(expense *models.GroupExpense) error {
	return r.DB.Create(expense).Error
}

func (r *GroupRepository) GetExpenseByID(expenseID uint) (*models.GroupExpense, error) {
	var expense models.GroupExpense
	err := r.DB.First(&expense, expenseID).Error
	if err != nil {
		return nil, err
	}
	return &expense, nil
}

func (r *GroupRepository) UpdateExpense(expense *models.GroupExpense) error {
	return r.DB.Save(expense).Error
}

func (r *GroupRepository) DeleteExpense(expenseID uint, deletedBy string) error {
	now := time.Now()
	updates := map[string]interface{}{
		"is_deleted":      true,
		"deleted_at_time": &now,
	}
	if deletedBy != "" {
		updates["deleted_by"] = deletedBy
	}
	if err := r.DB.Model(&models.GroupExpense{}).Where("id = ?", expenseID).Updates(updates).Error; err != nil {
		return err
	}
	return r.DB.Delete(&models.GroupExpense{Model: gorm.Model{ID: expenseID}}).Error
}

func (r *GroupRepository) CreateExpenseEditLog(log *models.GroupExpenseEditLog) error {
	return r.DB.Create(log).Error
}

func (r *GroupRepository) GetExpenseEditLogs(expenseID uint) ([]models.GroupExpenseEditLog, error) {
	var logs []models.GroupExpenseEditLog
	err := r.DB.Where("expense_id = ?", expenseID).Order("edited_at desc").Find(&logs).Error
	return logs, err
}

func (r *GroupRepository) UpdateGroupDetails(groupID uint, name, description string) error {
	return r.DB.Model(&models.Group{}).
		Where("id = ?", groupID).
		Updates(map[string]interface{}{
			"name":        name,
			"description": description,
		}).Error
}

func (r *GroupRepository) Delete(id uint) error {
	return r.DB.Select("Members", "Expenses").Delete(&models.Group{Model: gorm.Model{ID: id}}).Error
}

// LinkUserToGroupMembers links any group_members matching the user's mobile number
// to their registered UserID and updates their canonical UserName to the user's FullName.
func (r *GroupRepository) LinkUserToGroupMembers(user *models.User) error {
	if user == nil || user.ID == 0 || user.Mobile == "" {
		return nil
	}
	cleanMobile := utils.NormalizeMobile(user.Mobile)
	if cleanMobile == "" {
		cleanMobile = user.Mobile
	}
	return r.DB.Model(&models.GroupMember{}).
		Where("user_mobile = ?", cleanMobile).
		Updates(map[string]interface{}{
			"user_id":   user.ID,
			"user_name": user.FullName,
		}).Error
}



func (r *GroupRepository) UpdateGroupImageKey(groupID uint, key string) error {
	return r.DB.Model(&models.Group{}).Where("id = ?", groupID).Update("group_image_key", key).Error
}

// GetGroupMetaByID fetches a single group and its active members without preloading expenses.
func (r *GroupRepository) GetGroupMetaByID(id uint) (*models.Group, error) {
	var group models.Group
	err := r.DB.Unscoped().
		Select(groupSelectColumns).
		Preload("Members", func(db *gorm.DB) *gorm.DB {
			return db.Select(groupMemberSelectColumns).Where("deleted_at IS NULL")
		}).
		First(&group, id).Error

	if err != nil {
		return nil, err
	}
	return &group, nil
}

// GetRecentExpensesByGroupID loads the latest bounded active expenses strictly
// for a single group_id using trimmed column selection.
func (r *GroupRepository) GetRecentExpensesByGroupID(groupID uint, limit int) ([]models.GroupExpense, error) {
	if limit <= 0 {
		limit = DefaultGroupDetailsExpenseLimit
	}
	var expenses []models.GroupExpense
	err := r.DB.
		Select(groupExpenseSelectColumns).
		Where("group_id = ? AND deleted_at IS NULL AND is_deleted = false", groupID).
		Order("created_at DESC, id DESC").
		Limit(limit).
		Find(&expenses).Error
	if err != nil {
		return nil, err
	}
	if expenses == nil {
		expenses = []models.GroupExpense{}
	}
	return expenses, nil
}

func (r *GroupRepository) applyGroupExpenseFilters(query *gorm.DB, filter GroupExpensePageFilter) *gorm.DB {
	query = query.Where("group_id = ? AND deleted_at IS NULL AND is_deleted = false", filter.GroupID)

	if filter.StartTime != nil {
		query = query.Where("created_at >= ?", *filter.StartTime)
	}
	if filter.EndTime != nil {
		if filter.EndInclusive {
			query = query.Where("created_at <= ?", *filter.EndTime)
		} else {
			query = query.Where("created_at < ?", *filter.EndTime)
		}
	}
	if len(filter.PaidByMobiles) > 0 {
		query = query.Where("payer_mobile IN ?", filter.PaidByMobiles)
	}
	switch filter.Kind {
	case string(models.GroupExpenseKindExpense):
		query = query.Where("kind = ? AND description NOT LIKE ?", models.GroupExpenseKindExpense, "Settlement:%")
	case string(models.GroupExpenseKindSettlement):
		query = query.Where("(kind = ? OR description LIKE ?)", models.GroupExpenseKindSettlement, "Settlement:%")
	}

	return query
}

// GetGroupExpensesPaginated queries up to limit+1 group transactions using composite cursor
// tie-breaking and server-side date/member/kind filters without running COUNT(*).
func (r *GroupRepository) GetGroupExpensesPaginated(filter GroupExpensePageFilter) ([]models.GroupExpense, error) {
	query := r.applyGroupExpenseFilters(r.DB.Model(&models.GroupExpense{}), filter)

	sortMode := filter.Sort
	if sortMode == "" {
		sortMode = "newest"
	}

	if filter.HasCursor {
		switch sortMode {
		case "oldest":
			if filter.CursorCreatedAt != nil {
				query = query.Where(
					"(created_at > ? OR (created_at = ? AND id > ?))",
					*filter.CursorCreatedAt, *filter.CursorCreatedAt, filter.CursorID,
				)
			}
		case "highest":
			if filter.CursorAmount != nil {
				query = query.Where(
					"(amount < ? OR (amount = ? AND id < ?))",
					*filter.CursorAmount, *filter.CursorAmount, filter.CursorID,
				)
			}
		case "lowest":
			if filter.CursorAmount != nil {
				query = query.Where(
					"(amount > ? OR (amount = ? AND id < ?))",
					*filter.CursorAmount, *filter.CursorAmount, filter.CursorID,
				)
			}
		default: // "newest"
			if filter.CursorCreatedAt != nil {
				query = query.Where(
					"(created_at < ? OR (created_at = ? AND id < ?))",
					*filter.CursorCreatedAt, *filter.CursorCreatedAt, filter.CursorID,
				)
			}
		}
	}

	switch sortMode {
	case "oldest":
		query = query.Order("created_at ASC, id ASC")
	case "highest":
		query = query.Order("amount DESC, id DESC")
	case "lowest":
		query = query.Order("amount ASC, id DESC")
	default:
		query = query.Order("created_at DESC, id DESC")
	}

	var expenses []models.GroupExpense
	if err := query.Select(groupExpenseSelectColumns).Limit(filter.Limit + 1).Find(&expenses).Error; err != nil {
		return nil, err
	}
	return expenses, nil
}

// GetGroupTransactionsSummary computes authoritative full-group and filtered totals
// on the backend so UI cards never rely on partially paginated client arrays.
func (r *GroupRepository) GetGroupTransactionsSummary(
	group *models.Group,
	userMobile string,
	filter GroupExpensePageFilter,
) (dto.GroupTransactionsSummary, error) {
	var summary dto.GroupTransactionsSummary

	var totalSpend float64
	if err := r.DB.Model(&models.GroupExpense{}).
		Where("group_id = ? AND deleted_at IS NULL AND is_deleted = false", filter.GroupID).
		Select("COALESCE(SUM(amount), 0)").
		Scan(&totalSpend).Error; err != nil {
		return summary, err
	}

	var filteredTotal float64
	filteredQuery := r.applyGroupExpenseFilters(r.DB.Model(&models.GroupExpense{}), filter).
		Where("kind <> ? AND description NOT LIKE ?", models.GroupExpenseKindSettlement, "Settlement:%")
	if err := filteredQuery.Select("COALESCE(SUM(amount), 0)").Scan(&filteredTotal).Error; err != nil {
		return summary, err
	}

	var netBalance float64
	if group != nil {
		for _, m := range group.Members {
			if utils.SameMobile(m.UserMobile, userMobile) {
				netBalance = m.Balance
				break
			}
		}
	}

	summary.TotalSpend = math.Round(totalSpend*100) / 100
	summary.FilteredTotal = math.Round(filteredTotal*100) / 100
	summary.NetBalance = math.Round(netBalance*100) / 100
	if summary.NetBalance > 0 {
		summary.YouReceive = summary.NetBalance
	} else if summary.NetBalance < 0 {
		summary.ToPay = math.Round((-summary.NetBalance)*100) / 100
	}

	return summary, nil
}

// GetGroupAvailableMonths returns distinct YYYY-MM month keys containing active
// transactions for the group, ordered newest first.
func (r *GroupRepository) GetGroupAvailableMonths(groupID uint) ([]string, error) {
	monthExpr := "DATE_FORMAT(created_at, '%Y-%m')"
	if r.DB.Dialector.Name() == "sqlite" {
		monthExpr = "strftime('%Y-%m', created_at)"
	}

	var months []string
	err := r.DB.Model(&models.GroupExpense{}).
		Where("group_id = ? AND deleted_at IS NULL AND is_deleted = false", groupID).
		Select("DISTINCT " + monthExpr + " AS month_key").
		Order("month_key DESC").
		Pluck("month_key", &months).Error
	if err != nil {
		return nil, err
	}

	result := make([]string, 0, len(months))
	for _, m := range months {
		if m != "" {
			result = append(result, m)
		}
	}
	return result, nil
}
