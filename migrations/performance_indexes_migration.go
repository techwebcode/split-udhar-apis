package migrations

import (
	"fmt"
	"split-udhar-apis/models"

	"gorm.io/gorm"
)

const (
	TxFromGroupDeletedDateIndexName = "idx_tx_from_group_deleted_date"
	TxToGroupDeletedDateIndexName   = "idx_tx_to_group_deleted_date"
	TxPersonalFromIndexName         = "idx_tx_personal_from"
	TxPersonalToIndexName           = "idx_tx_personal_to"
	TxPersonalFlagsExpenseIndexName       = "idx_tx_personal_flags_expense"
	OutboxPollIndexName                   = "idx_outbox_poll"
	GroupExpensesFilterCreatedIndexName   = "idx_group_expenses_group_deleted_created"
	GroupExpensesFilterAmountIndexName    = "idx_group_expenses_group_deleted_amount"
	GroupMembersMobileGroupIndexName      = "idx_group_members_mobile_deleted_group"
	GroupMembersGroupDeletedIndexName     = "idx_group_members_group_deleted"
)

var legacyOutboxSingleColumnIndexes = []string{
	"idx_notification_outboxes_deleted_at",
	"idx_notification_outboxes_status",
	"idx_notification_outboxes_next_retry_at",
	"idx_notification_outboxes_locked_at",
}

type tableIndexSpec struct {
	model   any
	name    string
	table   string
	columns string
}

// EnsurePerformanceIndexes non-destructively creates composite indexes for hot
// dashboard and friend-history queries when they are not already present.
func EnsurePerformanceIndexes(db *gorm.DB) error {
	if db == nil {
		return nil
	}

	specs := []tableIndexSpec{
		{
			model:   &models.Transaction{},
			name:    TxFromGroupDeletedDateIndexName,
			table:   "transactions",
			columns: "(from_mobile, group_id, deleted_at, transaction_date)",
		},
		{
			model:   &models.Transaction{},
			name:    TxToGroupDeletedDateIndexName,
			table:   "transactions",
			columns: "(to_mobile, group_id, deleted_at, transaction_date)",
		},
		{
			model:   &models.Transaction{},
			name:    TxPersonalFromIndexName,
			table:   "transactions",
			columns: "(deleted_at, group_id, from_mobile, expense_type, created_at)",
		},
		{
			model:   &models.Transaction{},
			name:    TxPersonalToIndexName,
			table:   "transactions",
			columns: "(deleted_at, group_id, to_mobile, expense_type, created_at)",
		},
		{
			model:   &models.Transaction{},
			name:    TxPersonalFlagsExpenseIndexName,
			table:   "transactions",
			columns: "(deleted_at, group_id, expense_type, is_deleted, is_archived)",
		},
	}

	for _, spec := range specs {
		if db.Migrator().HasIndex(spec.model, spec.name) {
			continue
		}
		stmt := fmt.Sprintf("CREATE INDEX %s ON %s %s", spec.name, spec.table, spec.columns)
		if err := db.Exec(stmt).Error; err != nil {
			return err
		}
	}

	if db.Migrator().HasTable(&models.NotificationOutbox{}) {
		for _, legacyIdx := range legacyOutboxSingleColumnIndexes {
			if db.Migrator().HasIndex(&models.NotificationOutbox{}, legacyIdx) {
				if err := db.Migrator().DropIndex(&models.NotificationOutbox{}, legacyIdx); err != nil {
					return err
				}
			}
		}
		if !db.Migrator().HasIndex(&models.NotificationOutbox{}, OutboxPollIndexName) {
			stmt := fmt.Sprintf(
				"CREATE INDEX %s ON notification_outboxes (deleted_at, status, next_retry_at, locked_at)",
				OutboxPollIndexName,
			)
			if err := db.Exec(stmt).Error; err != nil {
				return err
			}
		}
	}

	if db.Migrator().HasTable(&models.GroupExpense{}) {
		groupExpSpecs := []tableIndexSpec{
			{
				model:   &models.GroupExpense{},
				name:    GroupExpensesFilterCreatedIndexName,
				table:   "group_expenses",
				columns: "(group_id, is_deleted, deleted_at, created_at)",
			},
			{
				model:   &models.GroupExpense{},
				name:    GroupExpensesFilterAmountIndexName,
				table:   "group_expenses",
				columns: "(group_id, is_deleted, deleted_at, amount, id)",
			},
		}
		for _, spec := range groupExpSpecs {
			if db.Migrator().HasIndex(spec.model, spec.name) {
				continue
			}
			stmt := fmt.Sprintf("CREATE INDEX %s ON %s %s", spec.name, spec.table, spec.columns)
			if err := db.Exec(stmt).Error; err != nil {
				return err
			}
		}
	}

	if db.Migrator().HasTable(&models.GroupMember{}) {
		memberSpecs := []tableIndexSpec{
			{
				model:   &models.GroupMember{},
				name:    GroupMembersMobileGroupIndexName,
				table:   "group_members",
				columns: "(user_mobile, deleted_at, group_id)",
			},
			{
				model:   &models.GroupMember{},
				name:    GroupMembersGroupDeletedIndexName,
				table:   "group_members",
				columns: "(group_id, deleted_at)",
			},
		}
		for _, spec := range memberSpecs {
			if db.Migrator().HasIndex(spec.model, spec.name) {
				continue
			}
			stmt := fmt.Sprintf("CREATE INDEX %s ON %s %s", spec.name, spec.table, spec.columns)
			if err := db.Exec(stmt).Error; err != nil {
				return err
			}
		}
	}

	return nil
}
