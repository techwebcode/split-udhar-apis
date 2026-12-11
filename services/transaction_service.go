package services

import (
	"errors"
	"fmt"
	"log"
	"math"
	"math/rand"
	"sort"
	"time"

	"split-udhar-apis/dto"
	"split-udhar-apis/models"
	"split-udhar-apis/repositories"
	"split-udhar-apis/utils"

	"gorm.io/gorm"
)

type TransactionService struct {
	transactionRepo *repositories.TransactionRepository
	userRepo        *repositories.UserRepository
	fcmService      *FCMService
	dispatcher      *NotificationDispatcher
}

func NewTransactionService(db *gorm.DB) *TransactionService {
	return &TransactionService{
		transactionRepo: repositories.NewTransactionRepository(db),
		userRepo:        repositories.NewUserRepository(db),
		fcmService:      NewFCMService(db),
		dispatcher:      NewNotificationDispatcher(db, NewFCMService(db)),
	}
}

func (s *TransactionService) IsUserRegistered(mobile string) bool {
	norm := utils.NormalizeMobile(mobile)
	if norm == "" {
		return false
	}
	u, err := s.userRepo.GetByMobile(norm)
	return err == nil && u != nil
}

func (s *TransactionService) CreateTransaction(userMobile string, req dto.CreateTransactionRequest) error {
	normUser, err := utils.NormalizeToE164(userMobile)
	if err != nil {
		normUser = utils.NormalizeMobile(userMobile)
	}
	if normUser == "" {
		return errors.New("authenticated user mobile is invalid")
	}

	normContact, err := utils.NormalizeToE164(req.Mobile, firstRegionHint(req.Region, req.CountryCode))
	if err != nil {
		return err
	}

	// Prevent self transaction
	if utils.SameMobile(normUser, normContact) {
		return errors.New("you cannot create a transaction with yourself")
	}

	// Verify logged-in user exists
	currentUser, err := s.userRepo.GetByMobile(normUser)
	if err != nil {
		return err
	}
	if currentUser == nil {
		return errors.New("user not found")
	}

	transaction := models.Transaction{
		ReferenceID:     fmt.Sprintf("TXN-%d-%04d", time.Now().UnixNano(), rand.Intn(10000)),
		Amount:          req.Amount,
		Note:            req.Note,
		ContactName:     req.ContactName,
		Type:            models.TransactionType(req.Type),
		ExpenseType:     models.ExpensePersonal,
		Status:          models.StatusPending,
		TransactionDate: time.Now(),
		CreatedBy:       currentUser.Email,
	}

	switch req.Type {

	case string(models.TransactionGive):
		transaction.FromMobile = normUser
		transaction.ToMobile = normContact

	case string(models.TransactionReceive):
		transaction.FromMobile = normContact
		transaction.ToMobile = normUser

	default:
		return errors.New("invalid transaction type")
	}

	if err := s.transactionRepo.Create(&transaction); err != nil {
		return err
	}

	// Re-surface contact if either participant had previously hidden the other.
	_ = s.transactionRepo.UnhideFriendPair(normUser, normContact)

	// Dispatch FCM notification to target recipient asynchronously
	go func() {
		senderName := normUser
		currencyCode := ""
		if currentUser != nil {
			if currentUser.FullName != "" {
				senderName = currentUser.FullName
			}
			currencyCode = currentUser.PreferredCurrency
		}

		title := "New Transaction"
		body := fmt.Sprintf("%s added %s.", senderName, utils.FormatCurrencyAmount(currencyCode, req.Amount))

		data := map[string]string{
			"type":           "transaction",
			"transaction_id": fmt.Sprintf("%d", transaction.ID),
			"mobile":         normUser,
			"amount":         fmt.Sprintf("%.2f", req.Amount),
		}

		idempotencyKey := fmt.Sprintf("tx_%d_create", transaction.ID)
		_, _ = s.dispatcher.EnqueueNotification(idempotencyKey, "user", []string{normContact}, title, body, data)
	}()

	return nil
}

func (s *TransactionService) UpdateTransaction(
	transactionID uint,
	userMobile string,
	req dto.UpdateTransactionRequest,
) error {

	transaction, err := s.transactionRepo.GetByID(transactionID)
	if err != nil {
		return err
	}

	if transaction.GroupID != nil || transaction.ExpenseType == models.ExpenseGroup {
		return errors.New("group transactions can only be edited from group expense details")
	}

	// Only transaction creator/owner can update
	currentUser, _ := s.userRepo.GetByMobile(userMobile)
	userEmail := ""
	if currentUser != nil {
		userEmail = currentUser.Email
	}

	normUser := utils.NormalizeMobile(userMobile)
	if normUser == "" {
		normUser = userMobile
	}

	isOwner := false
	if transaction.CreatedBy != "" {
		isOwner = (utils.SameMobile(transaction.CreatedBy, userMobile) || (userEmail != "" && transaction.CreatedBy == userEmail))
	} else {
		// Fallback for legacy transactions where CreatedBy was empty
		isOwner = (transaction.Type == models.TransactionGive && utils.SameMobile(transaction.FromMobile, userMobile)) ||
			(transaction.Type == models.TransactionReceive && utils.SameMobile(transaction.ToMobile, userMobile))
	}

	if !isOwner {
		return errors.New("only the transaction creator can edit this transaction")
	}

	oldAmount := transaction.Amount
	oldNote := transaction.Note
	oldType := string(transaction.Type)
	newType := req.Type

	typeChanged := newType != "" && (newType == "give" || newType == "receive") && newType != oldType

	if typeChanged {
		transaction.Type = models.TransactionType(newType)
		if newType == string(models.TransactionReceive) && utils.SameMobile(transaction.FromMobile, normUser) {
			contactMobile := transaction.ToMobile
			transaction.FromMobile = contactMobile
			transaction.ToMobile = normUser
		} else if newType == string(models.TransactionGive) && utils.SameMobile(transaction.ToMobile, normUser) {
			contactMobile := transaction.FromMobile
			transaction.FromMobile = normUser
			transaction.ToMobile = contactMobile
		}
	}

	if oldAmount != req.Amount || oldNote != req.Note || typeChanged {
		now := time.Now()
		transaction.IsEdited = true
		transaction.PreviousAmount = oldAmount
		transaction.PreviousNote = oldNote
		transaction.EditedAt = &now
		transaction.UpdatedBy = normUser

		logNote := req.Note
		if typeChanged {
			logNote = fmt.Sprintf("[%s ➔ %s] %s", oldType, newType, req.Note)
		}

		editLog := models.TransactionEditLog{
			TransactionID: transaction.ID,
			OldAmount:     oldAmount,
			NewAmount:     req.Amount,
			OldNote:       oldNote,
			NewNote:       logNote,
			EditedBy:      userMobile,
			EditedAt:      now,
		}
		if err := s.transactionRepo.CreateEditLog(&editLog); err != nil {
			log.Printf("[EDIT LOG CREATION ERROR] Transaction ID %d: %v", transaction.ID, err)
		} else {
			log.Printf("[EDIT LOG CREATED] Log ID %d created for Transaction ID %d", editLog.ID, transaction.ID)
		}
	}

	transaction.Amount = req.Amount
	transaction.Note = req.Note

	return s.transactionRepo.Update(transaction)
}

func (s *TransactionService) GetAllTransactions(userMobile string) ([]models.Transaction, error) {
	return s.transactionRepo.GetUserTransactions(userMobile)
}

func (s *TransactionService) GetTransactionEditHistory(transactionID uint) ([]models.TransactionEditLog, error) {
	return s.transactionRepo.GetEditLogs(transactionID)
}

func (s *TransactionService) GetTransactionsByMobile(
	userMobile string,
	contactMobile string,
) ([]models.Transaction, error) {

	return s.transactionRepo.GetTransactionsByMobile(
		userMobile,
		contactMobile,
	)
}

func (s *TransactionService) DeleteTransaction(
	id uint,
	userMobile string,
) error {

	transaction, err := s.transactionRepo.GetByID(id)

	if err != nil {
		return err
	}

	if transaction.GroupID != nil || transaction.ExpenseType == models.ExpenseGroup {
		return errors.New("group transactions can only be deleted from group expense details")
	}

	// Only transaction creator/owner can delete
	currentUser, _ := s.userRepo.GetByMobile(userMobile)
	userEmail := ""
	if currentUser != nil {
		userEmail = currentUser.Email
	}

	isOwner := false
	if transaction.CreatedBy != "" {
		isOwner = (utils.SameMobile(transaction.CreatedBy, userMobile) || (userEmail != "" && transaction.CreatedBy == userEmail))
	} else {
		// Fallback for legacy transactions where CreatedBy was empty
		isOwner = (transaction.Type == models.TransactionGive && utils.SameMobile(transaction.FromMobile, userMobile)) ||
			(transaction.Type == models.TransactionReceive && utils.SameMobile(transaction.ToMobile, userMobile))
	}

	if !isOwner {
		return errors.New("only the transaction creator can delete this transaction")
	}

	normUser := utils.NormalizeMobile(userMobile)
	if normUser == "" {
		normUser = userMobile
	}

	now := time.Now()
	// Record deletion audit entry in TransactionEditLog
	editLog := models.TransactionEditLog{
		TransactionID: transaction.ID,
		OldAmount:     transaction.Amount,
		NewAmount:     0,
		OldNote:       transaction.Note,
		NewNote:       "[DELETED] Transaction deleted",
		EditedBy:      normUser,
		EditedAt:      now,
	}
	if err := s.transactionRepo.CreateEditLog(&editLog); err != nil {
		log.Printf("[DELETE LOG ERROR] Transaction ID %d: %v", id, err)
	}

	// Mark as deleted on transaction record to maintain full history
	transaction.IsDeleted = true
	transaction.IsEdited = true
	transaction.UpdatedBy = userMobile
	transaction.EditedAt = &now

	return s.transactionRepo.Update(transaction)
}

type DashboardResponse struct {
	TotalGiven        float64                          `json:"total_given"`
	TotalReceived     float64                          `json:"total_received"`
	Balance           float64                          `json:"balance"`
	MaineDiya         float64                          `json:"maine_diya"`
	MaineLiya         float64                          `json:"maine_liya"`
	NetBalance        float64                          `json:"net_balance"`
	TotalTransactions int64                            `json:"total_transactions"`
	Summary           []dto.TransactionSummaryResponse `json:"summary"`
	RemovedFriends    []string                         `json:"removed_friends"`
}

type RemovedFriendItem struct {
	Mobile                  string    `json:"mobile"`
	ContactName             string    `json:"contact_name"`
	RegisteredName          string    `json:"registered_name,omitempty"`
	IsRegistered            bool      `json:"is_registered"`
	Balance                 float64   `json:"balance"`
	TotalTransactions       int64     `json:"total_transactions"`
	LastTransactionDate     time.Time `json:"last_transaction_date"`
	RemovedAt               time.Time `json:"removed_at"`
	IsSettled               bool      `json:"is_settled"`
	HasActivityAfterRemoval bool      `json:"has_activity_after_removal"`
}

func hasActivityAfterRemoval(item dto.TransactionSummaryResponse, removedAt time.Time) bool {
	if item.LastTransactionDate.After(removedAt) {
		return true
	}
	for _, t := range item.Transactions {
		if t.EditedAt != nil && t.EditedAt.After(removedAt) {
			return true
		}
		if t.IsDeleted || t.IsArchived {
			continue
		}
		if t.CreatedAt.After(removedAt) || t.TransactionDate.After(removedAt) {
			return true
		}
	}
	return false
}

func (s *TransactionService) GetDashboard(
	mobile string,
) (*DashboardResponse, error) {
	transactions, err := s.transactionRepo.GetUserTransactions(mobile)
	if err != nil {
		return nil, err
	}
	agg, err := s.transactionRepo.GetDashboardAggregates(mobile)
	if err != nil {
		agg = &repositories.DashboardAggregate{}
	}

	summary := s.buildTransactionSummary(mobile, transactions)
	hiddenMap, _ := s.transactionRepo.GetHiddenFriendsMap(mobile)

	filteredSummary := make([]dto.TransactionSummaryResponse, 0, len(summary))
	removedList := make([]string, 0, len(hiddenMap))

	var given, received float64
	var count int64
	for _, item := range summary {
		key := utils.NormalizeMobile(item.Mobile)
		if key != "" {
			if removedAt, hidden := hiddenMap[key]; hidden &&
				math.Abs(item.Balance) < 0.001 &&
				!hasActivityAfterRemoval(item, removedAt) {
				removedList = append(removedList, key)
				continue
			}
		}

		filteredSummary = append(filteredSummary, item)
		count += int64(item.TotalTransactions)
		if item.Balance > 0 {
			received += item.Balance
		} else if item.Balance < 0 {
			given += -item.Balance
		}
	}

	return &DashboardResponse{
		TotalGiven:    given,
		TotalReceived: received,
		// Positive means the user is owed money overall, matching the sign
		// convention of GetTransactionHistory and of summary[].balance.
		Balance:           received - given,
		MaineDiya:         agg.MaineDiya,
		MaineLiya:         agg.MaineLiya,
		NetBalance:        agg.NetBalance,
		TotalTransactions: count,
		Summary:           filteredSummary,
		RemovedFriends:    removedList,
	}, nil
}

func (s *TransactionService) GetTransactionSummary(
	userMobile string,
) ([]dto.TransactionSummaryResponse, error) {
	transactions, err := s.transactionRepo.GetUserTransactions(userMobile)
	if err != nil {
		return nil, err
	}

	return s.buildTransactionSummary(userMobile, transactions), nil
}

func (s *TransactionService) buildTransactionSummary(
	userMobile string,
	transactions []models.Transaction,
) []dto.TransactionSummaryResponse {
	// Collect unique contact mobiles first so we resolve registered user names
	// in a single indexed batch query instead of an N+1 query per transaction row.
	uniqueMobiles := make([]string, 0)
	seenKeys := make(map[string]struct{})
	for _, transaction := range transactions {
		if transaction.IsDeleted || transaction.IsArchived {
			continue
		}
		if transaction.GroupID != nil || transaction.ExpenseType == models.ExpenseGroup {
			continue
		}
		userIsPayer := utils.SameMobile(transaction.FromMobile, userMobile)
		contactMobile := transaction.FromMobile
		if userIsPayer {
			contactMobile = transaction.ToMobile
		}
		key := utils.NormalizeMobile(contactMobile)
		if key == "" {
			key = contactMobile
		}
		if key != "" {
			if _, ok := seenKeys[key]; !ok {
				seenKeys[key] = struct{}{}
				uniqueMobiles = append(uniqueMobiles, contactMobile)
			}
		}
	}

	regUsers, err := s.userRepo.GetByMobiles(uniqueMobiles)
	if err != nil {
		regUsers = map[string]*models.User{}
	}

	summaryMap := make(map[string]*dto.TransactionSummaryResponse)

	for _, transaction := range transactions {
		if transaction.IsDeleted || transaction.IsArchived {
			continue
		}

		// Exclude group split transactions so they are not merged into peer friend balances
		if transaction.GroupID != nil || transaction.ExpenseType == models.ExpenseGroup {
			continue
		}

		// Match on the normalized number: the same contact can be stored as
		// "+919876543210" on one row and "9876543210" on another.
		userIsPayer := utils.SameMobile(transaction.FromMobile, userMobile)

		var contactMobile string
		if userIsPayer {
			contactMobile = transaction.ToMobile
		} else {
			contactMobile = transaction.FromMobile
		}

		// Key by the normalized number so one contact yields one summary row.
		key := utils.NormalizeMobile(contactMobile)
		if key == "" {
			key = contactMobile
		}

		regUser := regUsers[key]
		if regUser == nil {
			regUser = regUsers[contactMobile]
		}

		isRegistered := false
		registeredName := ""
		displayName := transaction.ContactName
		if regUser != nil && regUser.FullName != "" {
			isRegistered = true
			registeredName = regUser.FullName
			displayName = regUser.FullName
		}

		if _, exists := summaryMap[key]; !exists {
			summaryMap[key] = &dto.TransactionSummaryResponse{
				Mobile:              contactMobile,
				ContactName:         displayName,
				RegisteredName:      registeredName,
				IsRegistered:        isRegistered,
				LastTransactionDate: transaction.TransactionDate,
				Transactions:        make([]models.Transaction, 0),
			}
		} else {
			if isRegistered {
				summaryMap[key].IsRegistered = true
				summaryMap[key].RegisteredName = registeredName
				summaryMap[key].ContactName = registeredName
			} else if summaryMap[key].ContactName == "" || summaryMap[key].ContactName == contactMobile {
				if transaction.ContactName != "" {
					summaryMap[key].ContactName = transaction.ContactName
				}
			}
		}

		item := summaryMap[key]

		item.TotalTransactions++
		item.Transactions = append(item.Transactions, transaction)

		if transaction.TransactionDate.After(item.LastTransactionDate) {
			item.LastTransactionDate = transaction.TransactionDate
		}

		if userIsPayer {
			// User gave money, so the contact owes it back
			item.Balance += transaction.Amount
		} else {
			// User received money and owes it back
			item.Balance -= transaction.Amount
		}
	}

	response := make([]dto.TransactionSummaryResponse, 0, len(summaryMap))
	for _, item := range summaryMap {
		response = append(response, *item)
	}

	return response
}

func (s *TransactionService) GetTransactionHistory(
	userMobile string,
	contactMobile string,
) (*dto.TransactionHistoryResponse, error) {

	transactions, err :=
		s.transactionRepo.GetTransactionsByMobile(
			userMobile,
			contactMobile,
		)

	if err != nil {
		return nil, err
	}

	personalTxns := make([]models.Transaction, 0, len(transactions))
	for _, transaction := range transactions {
		if transaction.GroupID != nil || transaction.ExpenseType == models.ExpenseGroup {
			continue
		}
		personalTxns = append(personalTxns, transaction)
	}

	normContact := utils.NormalizeMobile(contactMobile)
	if normContact == "" {
		normContact = contactMobile
	}
	response := &dto.TransactionHistoryResponse{
		Mobile:       normContact,
		Transactions: personalTxns,
	}

	for _, transaction := range personalTxns {
		if transaction.IsDeleted || transaction.IsArchived {
			continue
		}
		if utils.SameMobile(transaction.FromMobile, userMobile) {
			response.TotalGiven += transaction.Amount
		} else {
			response.TotalReceived += transaction.Amount
		}
	}

	response.Balance =
		response.TotalGiven - response.TotalReceived

	return response, nil
}

func (s *TransactionService) ArchiveTransaction(id uint, userMobile string) error {
	transaction, err := s.transactionRepo.GetByID(id)
	if err != nil {
		return err
	}
	if transaction.GroupID != nil || transaction.ExpenseType == models.ExpenseGroup {
		return errors.New("group transactions cannot be archived from 1-to-1 history")
	}
	if transaction.IsDeleted {
		return errors.New("cannot archive a deleted transaction")
	}

	currentUser, _ := s.userRepo.GetByMobile(userMobile)
	userEmail := ""
	if currentUser != nil {
		userEmail = currentUser.Email
	}

	isAuthorized := false
	if transaction.CreatedBy != "" && (utils.SameMobile(transaction.CreatedBy, userMobile) || (userEmail != "" && transaction.CreatedBy == userEmail)) {
		isAuthorized = true
	} else if utils.SameMobile(transaction.FromMobile, userMobile) || utils.SameMobile(transaction.ToMobile, userMobile) {
		isAuthorized = true
	}

	if !isAuthorized {
		return errors.New("only transaction participants can archive this transaction")
	}

	return s.transactionRepo.Archive(id)
}

func (s *TransactionService) UnarchiveTransaction(id uint, userMobile string) error {
	transaction, err := s.transactionRepo.GetByID(id)
	if err != nil {
		return err
	}
	if transaction.GroupID != nil || transaction.ExpenseType == models.ExpenseGroup {
		return errors.New("group transactions cannot be unarchived from 1-to-1 history")
	}
	if transaction.IsDeleted {
		return errors.New("cannot unarchive a deleted transaction")
	}

	currentUser, _ := s.userRepo.GetByMobile(userMobile)
	userEmail := ""
	if currentUser != nil {
		userEmail = currentUser.Email
	}

	isAuthorized := false
	if transaction.CreatedBy != "" && (utils.SameMobile(transaction.CreatedBy, userMobile) || (userEmail != "" && transaction.CreatedBy == userEmail)) {
		isAuthorized = true
	} else if utils.SameMobile(transaction.FromMobile, userMobile) || utils.SameMobile(transaction.ToMobile, userMobile) {
		isAuthorized = true
	}

	if !isAuthorized {
		return errors.New("only transaction participants can unarchive this transaction")
	}

	return s.transactionRepo.Unarchive(id)
}

// RemoveFriend hides friendMobile from userMobile's own dashboard/friends list
// after their 1-to-1 balance is settled. Transaction history and the peer's
// own dashboard visibility remain completely untouched.
func (s *TransactionService) RemoveFriend(userMobile, friendMobile string) error {
	normUser, err := utils.NormalizeToE164(userMobile)
	if err != nil {
		normUser = utils.NormalizeMobile(userMobile)
	}
	normFriend, fErr := utils.NormalizeToE164(friendMobile)
	if fErr != nil || normUser == "" || normFriend == "" {
		return errors.New("valid friend mobile number is required")
	}
	if utils.SameMobile(normUser, normFriend) {
		return errors.New("you cannot remove yourself")
	}

	history, err := s.GetTransactionHistory(normUser, normFriend)
	if err != nil {
		return err
	}
	if math.Abs(history.Balance) > 0.001 {
		return errors.New("settle the balance before removing this friend")
	}

	return s.transactionRepo.HideFriend(normUser, normFriend)
}

// RestoreFriend clears userMobile's own RemovedFriend marker for friendMobile
// while preserving all transaction history and leaving peer visibility untouched.
func (s *TransactionService) RestoreFriend(userMobile, friendMobile string) error {
	normUser, err := utils.NormalizeToE164(userMobile)
	if err != nil {
		normUser = utils.NormalizeMobile(userMobile)
	}
	normFriend, fErr := utils.NormalizeToE164(friendMobile)
	if fErr != nil || normUser == "" || normFriend == "" {
		return errors.New("valid friend mobile number is required")
	}
	if utils.SameMobile(normUser, normFriend) {
		return errors.New("you cannot restore yourself")
	}

	return s.transactionRepo.RestoreFriend(normUser, normFriend)
}

func (s *TransactionService) GetRemovedFriends(userMobile string) ([]RemovedFriendItem, error) {
	hiddenMap, err := s.transactionRepo.GetHiddenFriendsMap(userMobile)
	if err != nil {
		return nil, err
	}
	if len(hiddenMap) == 0 {
		return []RemovedFriendItem{}, nil
	}

	transactions, err := s.transactionRepo.GetUserTransactions(userMobile)
	if err != nil {
		return nil, err
	}

	summary := s.buildTransactionSummary(userMobile, transactions)
	summaryByMobile := make(map[string]dto.TransactionSummaryResponse, len(summary))
	for _, item := range summary {
		key := utils.NormalizeMobile(item.Mobile)
		if key == "" {
			key = item.Mobile
		}
		if key != "" {
			summaryByMobile[key] = item
		}
	}

	res := make([]RemovedFriendItem, 0, len(hiddenMap))
	for mob, removedAt := range hiddenMap {
		if item, ok := summaryByMobile[mob]; ok {
			res = append(res, RemovedFriendItem{
				Mobile:                  mob,
				ContactName:             item.ContactName,
				RegisteredName:          item.RegisteredName,
				IsRegistered:            item.IsRegistered,
				Balance:                 item.Balance,
				TotalTransactions:       item.TotalTransactions,
				LastTransactionDate:     item.LastTransactionDate,
				RemovedAt:               removedAt,
				IsSettled:               math.Abs(item.Balance) < 0.001,
				HasActivityAfterRemoval: hasActivityAfterRemoval(item, removedAt),
			})
			continue
		}

		displayName := mob
		isRegistered := false
		regName := ""
		if u, uErr := s.userRepo.GetByMobile(mob); uErr == nil && u != nil && u.FullName != "" {
			displayName = u.FullName
			regName = u.FullName
			isRegistered = true
		}

		res = append(res, RemovedFriendItem{
			Mobile:              mob,
			ContactName:         displayName,
			RegisteredName:      regName,
			IsRegistered:        isRegistered,
			Balance:             0,
			TotalTransactions:   0,
			LastTransactionDate: time.Time{},
			RemovedAt:           removedAt,
			IsSettled:           true,
		})
	}

	sort.Slice(res, func(i, j int) bool {
		if !res[i].RemovedAt.Equal(res[j].RemovedAt) {
			return res[i].RemovedAt.After(res[j].RemovedAt)
		}
		return res[i].Mobile < res[j].Mobile
	})

	return res, nil
}
