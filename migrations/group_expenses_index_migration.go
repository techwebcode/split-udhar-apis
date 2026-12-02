package migrations

import (
	"fmt"
	"split-udhar-apis/models"

	"gorm.io/gorm"
)

const GroupExpensesCursorIndexName = "idx_group_expenses_group_created_id"

// EnsureGroupExpensesCursorIndex non-destructively creates the composite index
// (group_id, created_at DESC, id DESC) on group_expenses when missing.
func EnsureGroupExpensesCursorIndex(db *gorm.DB) error {
	if db == nil {
		return nil
	}
	if db.Migrator().HasIndex(&models.GroupExpense{}, GroupExpensesCursorIndexName) {
		return nil
	}

	stmt := fmt.Sprintf(
		"CREATE INDEX %s ON group_expenses (group_id, created_at DESC, id DESC)",
		GroupExpensesCursorIndexName,
	)
	return db.Exec(stmt).Error
}
