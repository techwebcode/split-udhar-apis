package dto

import "split-udhar-apis/models"

type CreateGroupRequest struct {
	Name        string         `json:"name" binding:"required"`
	Description string         `json:"description"`
	Members     []GroupMemberReq `json:"members"`
}

type GroupMemberReq struct {
	Mobile      string `json:"mobile" binding:"required"`
	CountryCode string `json:"country_code"`
	Region      string `json:"region"`
	Name        string `json:"name"`
}

type AddGroupExpenseRequest struct {
	Amount      float64  `json:"amount" binding:"required"`
	Description string   `json:"description" binding:"required"`
	PayerMobile string   `json:"payer_mobile" binding:"required"`
	SplitWith   []string `json:"split_with"` // List of member mobiles
	ExpenseDate string   `json:"expense_date"`
}

type SettleGroupRequest struct {
	PayerMobile    string  `json:"payer_mobile" binding:"required"`
	ReceiverMobile string  `json:"receiver_mobile" binding:"required"`
	Amount         float64 `json:"amount" binding:"required"`
}

type UpdateGroupExpenseRequest struct {
	Description string  `json:"description" binding:"required"`
	Amount      float64 `json:"amount" binding:"required,gt=0"`
	PayerMobile string  `json:"payer_mobile"`
}

type UpdateGroupRequest struct {
	Name        string `json:"name" binding:"required"`
	Description string `json:"description"`
}

type GroupInviteRequest struct {
	Mobile      string `json:"mobile"`
	CountryCode string `json:"country_code"`
	Region      string `json:"region"`
	Email       string `json:"email"`
}

type GroupImageResponse struct {
	GroupImageKey string `json:"group_image_key"`
	GroupImageURL string `json:"group_image_url"`
}

// GroupTransactionsQuery captures pagination, sorting, and server-side filter inputs
// for GET /groups/:id/transactions.
type GroupTransactionsQuery struct {
	Limit     int
	Cursor    string
	StartDate string
	EndDate   string
	Month     string
	Year      string
	PaidBy    string
	Kind      string
	Sort      string
}

// GroupTransactionsSummary contains authoritative server-computed totals across the
// full group and the active filter set.
type GroupTransactionsSummary struct {
	TotalSpend    float64 `json:"total_spend"`
	FilteredTotal float64 `json:"filtered_total"`
	YouReceive    float64 `json:"you_receive"`
	ToPay         float64 `json:"to_pay"`
	NetBalance    float64 `json:"net_balance"`
}

// GroupTransactionsResponse is the paginated payload returned by GET /groups/:id/transactions.
type GroupTransactionsResponse struct {
	Data            []models.GroupExpense    `json:"data"`
	NextCursor      *string                  `json:"next_cursor"`
	HasMore         bool                     `json:"has_more"`
	Summary         GroupTransactionsSummary `json:"summary"`
	AvailableMonths []string                 `json:"available_months"`
}
