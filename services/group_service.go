package services

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"split-udhar-apis/dto"
	"split-udhar-apis/models"
	"split-udhar-apis/repositories"
	"split-udhar-apis/services/storage"
	"split-udhar-apis/utils"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	DefaultGroupTransactionsLimit = 20
	MaxGroupTransactionsLimit     = 50
)

// InvalidGroupQueryError marks malformed pagination or filter query inputs
// so HTTP handlers can distinguish 400 Bad Request from 404/403.
type InvalidGroupQueryError struct {
	Message string
}

func (e *InvalidGroupQueryError) Error() string {
	return e.Message
}

type GroupService struct {
	db              *gorm.DB
	groupRepo       *repositories.GroupRepository
	transactionRepo *repositories.TransactionRepository
	userRepo        *repositories.UserRepository
	fcmService      *FCMService
	dispatcher      *NotificationDispatcher
	storage         storage.ImageStorageService
}

func NewGroupService(db *gorm.DB) *GroupService {
	return &GroupService{
		db:              db,
		groupRepo:       repositories.NewGroupRepository(db),
		transactionRepo: repositories.NewTransactionRepository(db),
		userRepo:        repositories.NewUserRepository(db),
		fcmService:      NewFCMService(db),
		dispatcher:      NewNotificationDispatcher(db, NewFCMService(db)),
		storage:         storage.NewStorageServiceFromEnv(),
	}
}

// groupWriteRepos bundles the repositories a mutating group operation needs,
// all bound to the same database transaction.
type groupWriteRepos struct {
	groups       *repositories.GroupRepository
	transactions *repositories.TransactionRepository
}

func (s *GroupService) reposFor(tx *gorm.DB) groupWriteRepos {
	return groupWriteRepos{
		groups:       s.groupRepo.WithTx(tx),
		transactions: s.transactionRepo.WithTx(tx),
	}
}

// resolveMemberMobile maps a caller-supplied number onto the exact string stored
// for that member. Members are often added from the phonebook as "+9198...",
// while the JWT carries a bare 10-digit number; balance updates match
// user_mobile exactly, so an unresolved number would silently update no rows.
func resolveMemberMobile(group *models.Group, mobile string) (string, bool) {
	for _, m := range group.Members {
		if utils.SameMobile(m.UserMobile, mobile) {
			return m.UserMobile, true
		}
	}
	return "", false
}

// isGroupMember reports whether mobile belongs to the group, comparing numbers
// in normalized form.
func isGroupMember(group *models.Group, mobile string) bool {
	_, ok := resolveMemberMobile(group, mobile)
	return ok
}

// splitMembersFor returns the member mobiles an expense was divided across.
// Expenses recorded before the split set was persisted fall back to every
// current member, which is the behaviour those rows were created under.
func splitMembersFor(group *models.Group, expense *models.GroupExpense) []string {
	if expense.SplitWith != "" {
		parts := strings.Split(expense.SplitWith, ",")
		mobiles := make([]string, 0, len(parts))
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" {
				mobiles = append(mobiles, p)
			}
		}
		if len(mobiles) > 0 {
			return mobiles
		}
	}

	mobiles := make([]string, 0, len(group.Members))
	for _, m := range group.Members {
		mobiles = append(mobiles, m.UserMobile)
	}
	return mobiles
}

// expenseBalanceDeltas returns the per-member balance change for an expense: the
// payer is credited the full amount, and everyone it was split across is debited
// an equal share. Pass sign -1 to produce the reverting deltas. The returned
// deltas always sum to zero, so applying and then reverting is a no-op.
func expenseBalanceDeltas(
	payerMobile string,
	splitMobiles []string,
	amount float64,
	sign float64,
) map[string]float64 {
	deltas := make(map[string]float64)
	if amount <= 0 || len(splitMobiles) == 0 {
		return deltas
	}

	share := amount / float64(len(splitMobiles))

	deltas[payerMobile] += sign * amount
	for _, memberMobile := range splitMobiles {
		deltas[memberMobile] -= sign * share
	}

	return deltas
}

// createSplitTransactions records one personal-ledger entry per member the
// expense was split across, each tagged with the originating expense so it can
// be cleaned up if that expense is later edited or removed.
func (s *GroupService) createSplitTransactions(
	repos groupWriteRepos,
	group *models.Group,
	expense *models.GroupExpense,
	splitMobiles []string,
	createdBy string,
) error {
	if expense.Amount <= 0 || len(splitMobiles) == 0 {
		return nil
	}

	perPersonShare := expense.Amount / float64(len(splitMobiles))

	// Without an explicit date these rows sort to the epoch, pushing group
	// expenses to the bottom of every transaction_date DESC listing.
	txnDate := time.Now()
	if expense.ExpenseDate != nil {
		txnDate = *expense.ExpenseDate
	}

	for _, memberMobile := range splitMobiles {
		if utils.SameMobile(memberMobile, expense.PayerMobile) {
			continue
		}

		txn := models.Transaction{
			FromMobile:      expense.PayerMobile,
			ToMobile:        memberMobile,
			Type:            models.TransactionGive,
			Amount:          perPersonShare,
			Note:            "Group: " + group.Name + " - " + expense.Description,
			ExpenseType:     models.ExpenseGroup,
			GroupID:         &group.ID,
			GroupExpenseID:  &expense.ID,
			Status:          models.StatusPending,
			TransactionDate: txnDate,
			CreatedBy:       createdBy,
		}
		if err := repos.transactions.Create(&txn); err != nil {
			return err
		}
	}

	return nil
}

// settlementBalanceDeltas returns the balance change for a settlement: the payer
// hands money directly to the receiver, with no split involved.
func settlementBalanceDeltas(payerMobile, receiverMobile string, amount, sign float64) map[string]float64 {
	deltas := make(map[string]float64)
	if amount <= 0 || payerMobile == "" || receiverMobile == "" {
		return deltas
	}

	deltas[payerMobile] += sign * amount
	deltas[receiverMobile] -= sign * amount

	return deltas
}

// balanceDeltasFor computes the balance impact of an already-recorded row,
// dispatching on its kind. ok is false for a legacy settlement with no recorded
// receiver, which cannot be replayed or reverted safely.
func balanceDeltasFor(
	group *models.Group,
	expense *models.GroupExpense,
	sign float64,
) (map[string]float64, bool) {
	if expense.Kind == models.GroupExpenseKindSettlement {
		if expense.ReceiverMobile == "" {
			return nil, false
		}
		return settlementBalanceDeltas(
			expense.PayerMobile, expense.ReceiverMobile, expense.Amount, sign,
		), true
	}

	return expenseBalanceDeltas(
		expense.PayerMobile, splitMembersFor(group, expense), expense.Amount, sign,
	), true
}

// persistDeltas writes a set of balance changes to the group's members. Errors
// are returned rather than swallowed so the surrounding transaction rolls back
// instead of leaving balances half-applied.
func (s *GroupService) persistDeltas(
	repos groupWriteRepos,
	groupID uint,
	deltas map[string]float64,
) error {
	for memberMobile, delta := range deltas {
		if delta == 0 {
			continue
		}
		if err := repos.groups.UpdateMemberBalance(groupID, memberMobile, delta); err != nil {
			return err
		}
	}
	return nil
}

// applyExpenseBalances persists the deltas from expenseBalanceDeltas.
func (s *GroupService) applyExpenseBalances(
	repos groupWriteRepos,
	groupID uint,
	payerMobile string,
	splitMobiles []string,
	amount float64,
	sign float64,
) error {
	return s.persistDeltas(repos, groupID, expenseBalanceDeltas(payerMobile, splitMobiles, amount, sign))
}

func lookupUserFromBatch(regUsers map[string]*models.User, rawMobile string) *models.User {
	if len(regUsers) == 0 || rawMobile == "" {
		return nil
	}
	if clean := utils.NormalizeMobile(rawMobile); clean != "" {
		if u := regUsers[clean]; u != nil {
			return u
		}
	}
	return regUsers[rawMobile]
}

func (s *GroupService) CreateGroup(creatorMobile string, req dto.CreateGroupRequest) (*models.Group, error) {
	normCreator := utils.NormalizeMobile(creatorMobile)
	if normCreator == "" {
		normCreator = creatorMobile
	}

	type parsedMember struct {
		mobile string
		name   string
	}
	seenMembers := map[string]bool{normCreator: true}
	parsedMembers := make([]parsedMember, 0, len(req.Members))
	lookupMobiles := make([]string, 0, len(req.Members)+1)
	if normCreator != "" {
		lookupMobiles = append(lookupMobiles, normCreator)
	}

	for _, m := range req.Members {
		cleanMobile, mErr := utils.NormalizeToE164(m.Mobile, firstRegionHint(m.Region, m.CountryCode))
		if mErr != nil {
			return nil, fmt.Errorf("invalid mobile number for member %q: %w", m.Mobile, mErr)
		}
		if utils.SameMobile(cleanMobile, normCreator) || seenMembers[cleanMobile] {
			continue
		}
		seenMembers[cleanMobile] = true
		parsedMembers = append(parsedMembers, parsedMember{mobile: cleanMobile, name: m.Name})
		lookupMobiles = append(lookupMobiles, cleanMobile)
	}

	// Single batch user lookup for creator + all candidate members (eliminates N+1 queries).
	regUsers, _ := s.userRepo.GetByMobiles(lookupMobiles)

	creatorName := "Creator"
	var creatorID *uint
	if creatorUser := lookupUserFromBatch(regUsers, normCreator); creatorUser != nil {
		creatorID = &creatorUser.ID
		creatorName = creatorUser.FullName
	}

	members := make([]models.GroupMember, 0, len(parsedMembers)+1)
	members = append(members, models.GroupMember{
		UserID:     creatorID,
		UserMobile: normCreator,
		UserName:   creatorName,
		Balance:    0,
	})

	for _, pm := range parsedMembers {
		u := lookupUserFromBatch(regUsers, pm.mobile)
		var memberUserID *uint
		var memberName string
		if u != nil && u.ID > 0 {
			// Rule 1: REGISTERED SPLITUDHAR USER
			// Use user's SplitUdhar user_id and profile/display name from database.
			// Never use the local phone Contact name as the canonical name.
			memberUserID = &u.ID
			memberName = u.FullName
		} else {
			// Rule 2: UNREGISTERED PERSON
			// Use the name from the user's phone Contacts / manual entry.
			// If no name exists, show mobile number.
			// Keep user_id = null until they register.
			memberUserID = nil
			trimmedName := strings.TrimSpace(pm.name)
			if trimmedName != "" && trimmedName != "Member" {
				memberName = trimmedName
			} else {
				memberName = pm.mobile
			}
		}

		members = append(members, models.GroupMember{
			UserID:     memberUserID,
			UserMobile: pm.mobile,
			UserName:   memberName,
			Balance:    0,
		})
	}

	group := models.Group{
		Name:        req.Name,
		Description: req.Description,
		CreatedBy:   normCreator,
		Members:     members,
		Expenses:    []models.GroupExpense{},
	}

	if err := s.groupRepo.Create(&group); err != nil {
		return nil, err
	}
	s.populateGroupImageURLs(&group, regUsers)

	// Dispatch FCM push notifications to all added group members except creator
	go func() {
		var recipientMobiles []string
		for _, m := range members {
			if !utils.SameMobile(m.UserMobile, creatorMobile) {
				recipientMobiles = append(recipientMobiles, m.UserMobile)
			}
		}

		if len(recipientMobiles) > 0 {
			title := "You've been added to a group"
			body := fmt.Sprintf("%s added you to the group %s.", creatorName, group.Name)

			data := map[string]string{
				"type":       "group_added",
				"group_id":   fmt.Sprintf("%d", group.ID),
				"group_name": group.Name,
			}

			idempotencyKey := fmt.Sprintf("grp_%d_create", group.ID)
			_, _ = s.dispatcher.EnqueueNotification(idempotencyKey, "users", recipientMobiles, title, body, data)
		}
	}()

	return &group, nil
}

func (s *GroupService) GetUserGroups(userMobile string) ([]models.Group, error) {
	groups, err := s.groupRepo.GetUserGroups(userMobile)
	if err != nil {
		return nil, err
	}

	// Collect all unique member mobiles once across all groups so linking and
	// avatar hydration execute in a single batch query instead of N+1 scans.
	uniqueMobiles := make([]string, 0)
	seenMobiles := make(map[string]struct{})
	for gIdx := range groups {
		for mIdx := range groups[gIdx].Members {
			rawMob := groups[gIdx].Members[mIdx].UserMobile
			if rawMob == "" {
				continue
			}
			key := utils.NormalizeMobile(rawMob)
			if key == "" {
				key = rawMob
			}
			if _, ok := seenMobiles[key]; !ok {
				seenMobiles[key] = struct{}{}
				uniqueMobiles = append(uniqueMobiles, rawMob)
			}
		}
	}

	var regUsers map[string]*models.User
	if len(uniqueMobiles) > 0 {
		regUsers, _ = s.userRepo.GetByMobiles(uniqueMobiles)
	}

	for gIdx := range groups {
		if len(regUsers) > 0 {
			for mIdx := range groups[gIdx].Members {
				m := &groups[gIdx].Members[mIdx]
				if m.UserID != nil {
					continue
				}
				if regUser := lookupUserFromBatch(regUsers, m.UserMobile); regUser != nil && regUser.ID > 0 {
					m.UserID = &regUser.ID
					m.UserName = regUser.FullName
					_ = s.db.Model(&models.GroupMember{}).
						Where("id = ?", m.ID).
						Updates(map[string]interface{}{
							"user_id":   m.UserID,
							"user_name": m.UserName,
						}).Error
				}
			}
		}
		s.populateGroupImageURLs(&groups[gIdx], regUsers)
	}

	return groups, nil
}

func (s *GroupService) GetGroupDetails(groupID uint, userMobile string) (*models.Group, error) {
	group, err := s.groupRepo.GetByID(groupID)
	if err != nil {
		return nil, err
	}
	return s.finalizeGroupDetails(group, userMobile)
}

func (s *GroupService) finalizeGroupDetails(group *models.Group, userMobile string) (*models.Group, error) {
	if !isGroupMember(group, userMobile) {
		return nil, errors.New("unauthorized access to group")
	}

	if group.DeletedAt.Valid {
		group.IsArchived = true
	}

	// Resolve all group member mobiles in one batch query for both syncing and
	// member avatar URL hydration without triggering per-member queries.
	memberMobiles := make([]string, 0, len(group.Members))
	for i := range group.Members {
		if group.Members[i].UserMobile != "" {
			memberMobiles = append(memberMobiles, group.Members[i].UserMobile)
		}
	}
	regUsers, _ := s.userRepo.GetByMobiles(memberMobiles)

	for i := range group.Members {
		m := &group.Members[i]
		if regUser := lookupUserFromBatch(regUsers, m.UserMobile); regUser != nil && regUser.ID > 0 {
			needsUpdate := false
			if m.UserID == nil || *m.UserID != regUser.ID {
				m.UserID = &regUser.ID
				needsUpdate = true
			}
			if m.UserName != regUser.FullName && regUser.FullName != "" {
				m.UserName = regUser.FullName
				needsUpdate = true
			}
			if needsUpdate {
				_ = s.db.Model(&models.GroupMember{}).
					Where("id = ?", m.ID).
					Updates(map[string]interface{}{
						"user_id":   m.UserID,
						"user_name": m.UserName,
					}).Error
			}
		}
	}

	s.populateGroupImageURLs(group, regUsers)
	if group.Expenses == nil {
		group.Expenses = []models.GroupExpense{}
	}
	return group, nil
}

func (s *GroupService) AddMember(groupID uint, requesterMobile string, memberReq dto.GroupMemberReq) error {
	group, err := s.groupRepo.GetGroupMetaByID(groupID)
	if err != nil {
		return err
	}

	// Only the group owner can add members
	if !utils.SameMobile(group.CreatedBy, requesterMobile) {
		return errors.New("only the group owner can add members to this group")
	}

	cleanMobile, mErr := utils.NormalizeToE164(memberReq.Mobile, firstRegionHint(memberReq.Region, memberReq.CountryCode))
	if mErr != nil {
		return mErr
	}

	// Check if already a member
	for _, m := range group.Members {
		if utils.SameMobile(m.UserMobile, cleanMobile) {
			return errors.New("user is already a member of this group")
		}
	}

	u, err := s.userRepo.GetByMobile(cleanMobile)
	var memberUserID *uint
	var memberName string
	if err == nil && u != nil && u.ID > 0 {
		// Rule 1: REGISTERED SPLITUDHAR USER
		memberUserID = &u.ID
		memberName = u.FullName
	} else {
		// Rule 2: UNREGISTERED PERSON
		memberUserID = nil
		trimmedName := strings.TrimSpace(memberReq.Name)
		if trimmedName != "" && trimmedName != "Member" {
			memberName = trimmedName
		} else {
			memberName = cleanMobile
		}
	}

	member := models.GroupMember{
		GroupID:    groupID,
		UserID:     memberUserID,
		UserMobile: cleanMobile,
		UserName:   memberName,
		Balance:    0,
	}

	if err := s.groupRepo.AddMember(&member); err != nil {
		return err
	}

	// Dispatch FCM push notification to the newly added member asynchronously
	go func() {
		adderName := requesterMobile
		if adderUser, err := s.userRepo.GetByMobile(requesterMobile); err == nil && adderUser != nil && adderUser.FullName != "" {
			adderName = adderUser.FullName
		}

		title := "You've been added to a group"
		body := fmt.Sprintf("%s added you to the group %s.", adderName, group.Name)

		data := map[string]string{
			"type":       "group_added",
			"group_id":   fmt.Sprintf("%d", groupID),
			"group_name": group.Name,
		}

		idempotencyKey := fmt.Sprintf("grp_%d_member_%s", groupID, cleanMobile)
		_, _ = s.dispatcher.EnqueueNotification(idempotencyKey, "user", []string{cleanMobile}, title, body, data)
	}()

	return nil
}

func (s *GroupService) RemoveMember(groupID uint, requesterMobile string, targetMobile string) error {
	group, err := s.groupRepo.GetGroupMetaByID(groupID)
	if err != nil {
		return err
	}

	// Only the group owner can remove members
	if !utils.SameMobile(group.CreatedBy, requesterMobile) {
		return errors.New("only the group owner can remove members from this group")
	}

	// Group owner cannot remove themselves
	if utils.SameMobile(group.CreatedBy, targetMobile) {
		return errors.New("group owner cannot be removed from the group")
	}

	if len(group.Members) <= 1 {
		return errors.New("cannot remove the last member of a group")
	}

	// Delete matches user_mobile exactly, so use the stored form of the number.
	storedMobile, ok := resolveMemberMobile(group, targetMobile)
	if !ok {
		return errors.New("user is not a member of this group")
	}

	return s.groupRepo.RemoveMember(groupID, storedMobile)
}

func (s *GroupService) AddGroupExpense(groupID uint, userMobile string, req dto.AddGroupExpenseRequest) error {
	group, err := s.groupRepo.GetGroupMetaByID(groupID)
	if err != nil {
		return err
	}

	if !isGroupMember(group, userMobile) {
		return errors.New("only group members can add expenses to this group")
	}

	if req.Amount <= 0 {
		return errors.New("expense amount must be greater than 0")
	}

	// Canonicalise to the stored member string so balance updates match a row.
	payerMobile, ok := resolveMemberMobile(group, req.PayerMobile)
	if !ok {
		return errors.New("the payer must be a member of this group")
	}

	payerName := payerMobile
	payerUser, err := s.userRepo.GetByMobile(payerMobile)
	if err == nil && payerUser != nil {
		payerName = payerUser.FullName
	}

	expDate := time.Now()
	if req.ExpenseDate != "" {
		if parsedDate, err := time.Parse("2006-01-02", req.ExpenseDate); err == nil {
			expDate = parsedDate
		} else if parsedDate, err := time.Parse(time.RFC3339, req.ExpenseDate); err == nil {
			expDate = parsedDate
		}
	}

	// Resolve who the expense is split across, rejecting anyone outside the group
	// and normalising each entry to its stored form.
	var splitMobiles []string
	if len(req.SplitWith) == 0 {
		// Split among all group members by default
		for _, m := range group.Members {
			splitMobiles = append(splitMobiles, m.UserMobile)
		}
	} else {
		for _, memberMobile := range req.SplitWith {
			resolved, ok := resolveMemberMobile(group, memberMobile)
			if !ok {
				return errors.New("cannot split an expense with a non-member: " + memberMobile)
			}
			splitMobiles = append(splitMobiles, resolved)
		}
	}

	// Save GroupExpense record, retaining the split set so edits and deletes can
	// revert exactly what was applied.
	expense := models.GroupExpense{
		GroupID:     groupID,
		Description: req.Description,
		Amount:      req.Amount,
		PayerMobile: payerMobile,
		PayerName:   payerName,
		CreatedBy:   userMobile,
		ExpenseDate: &expDate,
		SplitWith:   strings.Join(splitMobiles, ","),
		Kind:        models.GroupExpenseKindExpense,
	}
	// The expense row, every member balance and the generated ledger rows are
	// written together: a partial write here would leave balances that no longer
	// match the recorded expenses.
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		repos := s.reposFor(tx)

		if err := repos.groups.CreateExpense(&expense); err != nil {
			return err
		}
		if err := s.applyExpenseBalances(
			repos, groupID, payerMobile, splitMobiles, req.Amount, 1,
		); err != nil {
			return err
		}
		return s.createSplitTransactions(repos, group, &expense, splitMobiles, userMobile)
	}); err != nil {
		return err
	}

	// Dispatch FCM push notifications to all group members except creator
	go func() {
		creatorName := userMobile
		currencyCode := ""
		if utils.SameMobile(payerMobile, userMobile) && payerUser != nil {
			if payerUser.FullName != "" {
				creatorName = payerUser.FullName
			}
			currencyCode = payerUser.PreferredCurrency
		} else if creatorUser, err := s.userRepo.GetByMobile(userMobile); err == nil && creatorUser != nil {
			if creatorUser.FullName != "" {
				creatorName = creatorUser.FullName
			}
			currencyCode = creatorUser.PreferredCurrency
		}

		var recipientMobiles []string
		for _, m := range group.Members {
			if !utils.SameMobile(m.UserMobile, userMobile) {
				recipientMobiles = append(recipientMobiles, m.UserMobile)
			}
		}

		if len(recipientMobiles) > 0 {
			title := "New Group Expense"
			body := fmt.Sprintf("%s added %s in %s", creatorName, utils.FormatCurrencyAmount(currencyCode, req.Amount), group.Name)

			data := map[string]string{
				"type":        "group",
				"group_id":    fmt.Sprintf("%d", groupID),
				"group_name":  group.Name,
				"description": req.Description,
				"amount":      fmt.Sprintf("%.2f", req.Amount),
			}

			idempotencyKey := fmt.Sprintf("grp_%d_exp_%d", groupID, expense.ID)
			_, _ = s.dispatcher.EnqueueNotification(idempotencyKey, "users", recipientMobiles, title, body, data)
		}
	}()

	return nil
}

func (s *GroupService) DeleteGroup(groupID uint, userMobile string) error {
	group, err := s.groupRepo.GetGroupMetaByID(groupID)
	if err != nil {
		return err
	}

	// Only the group owner can delete group
	if !utils.SameMobile(group.CreatedBy, userMobile) {
		return errors.New("only the group owner can delete this group")
	}

	return s.db.Transaction(func(tx *gorm.DB) error {
		repos := s.reposFor(tx)
		_ = repos.transactions.DB.Model(&models.Transaction{}).
			Where("group_id = ?", groupID).
			Updates(map[string]interface{}{
				"is_deleted": true,
			}).Error
		_ = repos.transactions.DB.Where("group_id = ?", groupID).Delete(&models.Transaction{}).Error
		return repos.groups.Delete(groupID)
	})
}

func (s *GroupService) SettleGroup(groupID uint, userMobile string, req dto.SettleGroupRequest) error {
	group, err := s.groupRepo.GetGroupMetaByID(groupID)
	if err != nil {
		return err
	}

	if !isGroupMember(group, userMobile) {
		return errors.New("only group members can settle up in this group")
	}

	if req.Amount <= 0 {
		return errors.New("settlement amount must be greater than 0")
	}

	payerMobile, payerOK := resolveMemberMobile(group, req.PayerMobile)
	receiverMobile, receiverOK := resolveMemberMobile(group, req.ReceiverMobile)
	if !payerOK || !receiverOK {
		return errors.New("both parties to a settlement must be members of this group")
	}

	if utils.SameMobile(payerMobile, receiverMobile) {
		return errors.New("cannot settle a payment with yourself")
	}

	payerName := payerMobile
	receiverName := receiverMobile

	for _, m := range group.Members {
		if m.UserMobile == payerMobile {
			payerName = m.UserName
		}
		if m.UserMobile == receiverMobile {
			receiverName = m.UserName
		}
	}

	settledAt := time.Now()
	expense := models.GroupExpense{
		GroupID:        groupID,
		Description:    "Settlement: " + payerName + " paid " + receiverName,
		Amount:         req.Amount,
		PayerMobile:    payerMobile,
		PayerName:      payerName,
		CreatedBy:      userMobile,
		ExpenseDate:    &settledAt,
		Kind:           models.GroupExpenseKindSettlement,
		ReceiverMobile: receiverMobile,
	}

	// Both balances, the settlement record and its ledger row are written
	// together, so a failure can't leave one side of the payment applied.
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		repos := s.reposFor(tx)

		// Payer pays receiver: payer balance increases, receiver's decreases.
		if err := s.persistDeltas(repos, groupID, settlementBalanceDeltas(
			payerMobile, receiverMobile, req.Amount, 1,
		)); err != nil {
			return err
		}

		if err := repos.groups.CreateExpense(&expense); err != nil {
			return err
		}

		// Record individual settlement transaction, linked to the settlement so
		// deleting it cleans this row up, and dated so it sorts correctly.
		txn := models.Transaction{
			FromMobile:      payerMobile,
			ToMobile:        receiverMobile,
			Type:            models.TransactionReceive,
			Amount:          req.Amount,
			Note:            "Group Settlement: " + group.Name,
			ExpenseType:     models.ExpenseGroup,
			GroupID:         &groupID,
			GroupExpenseID:  &expense.ID,
			Status:          models.StatusSettled,
			TransactionDate: settledAt,
			CreatedBy:       userMobile,
		}
		return repos.transactions.Create(&txn)
	}); err != nil {
		return err
	}

	// Dispatch FCM notification for Settlement asynchronously
	go func() {
		settlerName := userMobile
		currencyCode := ""
		settlerUser, err := s.userRepo.GetByMobile(userMobile)
		if err == nil && settlerUser != nil {
			if settlerUser.FullName != "" {
				settlerName = settlerUser.FullName
			}
			currencyCode = settlerUser.PreferredCurrency
		}

		targetMobile := receiverMobile
		if utils.SameMobile(targetMobile, userMobile) {
			targetMobile = payerMobile
		}

		if targetMobile != "" && !utils.SameMobile(targetMobile, userMobile) {
			title := "Settlement"
			body := fmt.Sprintf("%s settled %s", settlerName, utils.FormatCurrencyAmount(currencyCode, req.Amount))

			data := map[string]string{
				"type":       "settlement",
				"group_id":   fmt.Sprintf("%d", groupID),
				"group_name": group.Name,
				"amount":     fmt.Sprintf("%.2f", req.Amount),
			}

			idempotencyKey := fmt.Sprintf("grp_%d_settle_%s_%s_%.0f_%d", groupID, utils.NormalizeMobile(userMobile), utils.NormalizeMobile(targetMobile), req.Amount, time.Now().Unix())
			_, _ = s.dispatcher.EnqueueNotification(idempotencyKey, "user", []string{targetMobile}, title, body, data)
		}
	}()

	return nil
}

func (s *GroupService) DeleteGroupExpense(groupID uint, expenseID uint, userMobile string) error {
	group, err := s.groupRepo.GetGroupMetaByID(groupID)
	if err != nil {
		return err
	}

	expense, err := s.groupRepo.GetExpenseByID(expenseID)
	if err != nil {
		return errors.New("expense not found")
	}

	if expense.GroupID != groupID {
		return errors.New("expense does not belong to this group")
	}

	// Only owner/creator of the expense or group creator can delete it
	if !utils.SameMobile(expense.CreatedBy, userMobile) && !utils.SameMobile(expense.PayerMobile, userMobile) && !utils.SameMobile(group.CreatedBy, userMobile) {
		return errors.New("only the owner who added this transaction can delete it")
	}

	// Revert using the row's own semantics: an expense unwinds across its
	// original split set, a settlement unwinds between its two parties.
	deltas, ok := balanceDeltasFor(group, expense, -1)
	if !ok {
		return errors.New("this settlement predates receiver tracking and cannot be reverted automatically")
	}
	// Reverting balances, dropping the generated ledger rows and removing the
	// expense all happen together or not at all.
	return s.db.Transaction(func(tx *gorm.DB) error {
		repos := s.reposFor(tx)

		if err := s.persistDeltas(repos, groupID, deltas); err != nil {
			return err
		}
		if err := repos.transactions.DeleteByGroupExpense(expenseID); err != nil {
			return err
		}
		return repos.groups.DeleteExpense(expenseID, userMobile)
	})
}

func (s *GroupService) UpdateGroupExpense(groupID uint, expenseID uint, userMobile string, req dto.UpdateGroupExpenseRequest) error {
	group, err := s.groupRepo.GetGroupMetaByID(groupID)
	if err != nil {
		return err
	}

	expense, err := s.groupRepo.GetExpenseByID(expenseID)
	if err != nil {
		return errors.New("expense not found")
	}

	if expense.GroupID != groupID {
		return errors.New("expense does not belong to this group")
	}

	if !utils.SameMobile(expense.CreatedBy, userMobile) && !utils.SameMobile(expense.PayerMobile, userMobile) && !utils.SameMobile(group.CreatedBy, userMobile) {
		return errors.New("only the owner who added this transaction can edit it")
	}

	if req.Amount <= 0 {
		return errors.New("expense amount must be greater than 0")
	}

	// A settlement is a payment between two people, not a split, so the expense
	// edit path would apply the wrong balance maths to it.
	if expense.Kind == models.GroupExpenseKindSettlement {
		return errors.New("settlements cannot be edited; delete it and record a new one instead")
	}

	// Resolve and validate the new payer *before* touching any balances, so a
	// rejected edit cannot leave the group half-reverted.
	newPayer := req.PayerMobile
	if newPayer == "" {
		newPayer = expense.PayerMobile
	}
	if !isGroupMember(group, newPayer) {
		return errors.New("the payer must be a member of this group")
	}

	splitMobiles := splitMembersFor(group, expense)

	payerName := newPayer
	payerUser, err := s.userRepo.GetByMobile(newPayer)
	if err == nil && payerUser != nil {
		payerName = payerUser.FullName
	}

	oldPayerMobile := expense.PayerMobile
	oldAmount := expense.Amount
	oldDescription := expense.Description
	now := time.Now()
	descriptionOrAmountChanged := oldAmount != req.Amount || oldDescription != req.Description

	if descriptionOrAmountChanged {
		expense.IsEdited = true
		expense.PreviousAmount = oldAmount
		expense.PreviousDesc = oldDescription
		expense.EditedAt = &now
	}

	expense.Description = req.Description
	expense.Amount = req.Amount
	expense.PayerMobile = newPayer
	expense.PayerName = payerName

	// An edit is a revert plus a re-apply. Splitting that across two commits is
	// what would leave balances reverted but never re-applied, so it all runs in
	// a single transaction.
	return s.db.Transaction(func(tx *gorm.DB) error {
		repos := s.reposFor(tx)

		// 1. Revert the old expense across its original split set
		if err := s.applyExpenseBalances(
			repos, groupID, oldPayerMobile, splitMobiles, oldAmount, -1,
		); err != nil {
			return err
		}

		// 2. Record the edit log
		if descriptionOrAmountChanged {
			editLog := models.GroupExpenseEditLog{
				ExpenseID:      expense.ID,
				GroupID:        groupID,
				OldAmount:      oldAmount,
				NewAmount:      req.Amount,
				OldDescription: oldDescription,
				NewDescription: req.Description,
				EditedBy:       userMobile,
				EditedAt:       now,
			}
			if err := repos.groups.CreateExpenseEditLog(&editLog); err != nil {
				return err
			}
		}

		// 3. Re-apply across the same split set the expense was created with
		if err := s.applyExpenseBalances(
			repos, groupID, newPayer, splitMobiles, req.Amount, 1,
		); err != nil {
			return err
		}

		if err := repos.groups.UpdateExpense(expense); err != nil {
			return err
		}

		// Rebuild the personal-ledger rows so they reflect the new amount and payer.
		if err := repos.transactions.DeleteByGroupExpense(expenseID); err != nil {
			return err
		}
		return s.createSplitTransactions(repos, group, expense, splitMobiles, userMobile)
	})
}

func (s *GroupService) GetGroupExpenseEditHistory(expenseID uint) ([]models.GroupExpenseEditLog, error) {
	return s.groupRepo.GetExpenseEditLogs(expenseID)
}

// -------------------- MAINTENANCE --------------------

// GroupBalanceDrift reports the gap between a member's stored balance and the
// balance implied by replaying the group's recorded expenses and settlements.
type GroupBalanceDrift struct {
	GroupID    uint
	GroupName  string
	UserMobile string
	Stored     float64
	Expected   float64
}

func (d GroupBalanceDrift) Delta() float64 { return d.Expected - d.Stored }

// GroupRecomputeReport summarises a balance recompute run.
type GroupRecomputeReport struct {
	GroupsScanned int
	Drifts        []GroupBalanceDrift
	// Skipped lists groups left untouched because at least one row could not be
	// replayed; correcting part of a group would make its balances worse.
	Skipped []string
	Applied bool
}

// RecomputeGroupBalances rebuilds every member balance by replaying the group's
// expenses and settlements from scratch, and reports where the stored value has
// drifted. Balances are only written when apply is true.
//
// Groups containing a legacy settlement with no recorded receiver are skipped
// rather than partially corrected.
func (s *GroupService) RecomputeGroupBalances(apply bool) (*GroupRecomputeReport, error) {
	groups, err := s.groupRepo.GetAllWithRelations()
	if err != nil {
		return nil, err
	}

	report := &GroupRecomputeReport{GroupsScanned: len(groups), Applied: apply}

	for i := range groups {
		group := &groups[i]

		expected := make(map[string]float64, len(group.Members))
		for _, m := range group.Members {
			expected[m.UserMobile] = 0
		}

		unreplayable := false
		for j := range group.Expenses {
			expense := &group.Expenses[j]

			deltas, ok := balanceDeltasFor(group, expense, 1)
			if !ok {
				unreplayable = true
				break
			}
			for mobile, delta := range deltas {
				// Fold onto the stored member string so a differently formatted
				// payer does not create a phantom entry.
				key := mobile
				if resolved, found := resolveMemberMobile(group, mobile); found {
					key = resolved
				}
				expected[key] += delta
			}
		}

		if unreplayable {
			report.Skipped = append(report.Skipped, fmt.Sprintf(
				"group %d (%s): settlement without a recorded receiver", group.ID, group.Name,
			))
			continue
		}

		corrections := make(map[string]float64)
		for _, m := range group.Members {
			want := expected[m.UserMobile]
			if math.Abs(want-m.Balance) < 0.005 {
				continue
			}

			report.Drifts = append(report.Drifts, GroupBalanceDrift{
				GroupID:    group.ID,
				GroupName:  group.Name,
				UserMobile: m.UserMobile,
				Stored:     m.Balance,
				Expected:   want,
			})
			corrections[m.UserMobile] = want
		}

		if !apply || len(corrections) == 0 {
			continue
		}

		// Correct a group's balances all at once: a partial correction would
		// leave it further from the ledger than before.
		if err := s.db.Transaction(func(tx *gorm.DB) error {
			repo := s.groupRepo.WithTx(tx)
			for mobile, want := range corrections {
				if err := repo.SetMemberBalance(group.ID, mobile, want); err != nil {
					return fmt.Errorf("member %s: %w", mobile, err)
				}
			}
			return nil
		}); err != nil {
			return report, fmt.Errorf("group %d: %w", group.ID, err)
		}
	}

	return report, nil
}

func (s *GroupService) UpdateGroup(groupID uint, userMobile string, req dto.UpdateGroupRequest) error {
	group, err := s.groupRepo.GetGroupMetaByID(groupID)
	if err != nil {
		return errors.New("group not found")
	}

	if !isGroupMember(group, userMobile) {
		return errors.New("unauthorized to update group")
	}

	if req.Name == "" {
		return errors.New("group name cannot be empty")
	}

	return s.groupRepo.UpdateGroupDetails(groupID, req.Name, req.Description)
}


// SetStorage allows injecting a custom storage service (e.g. for testing).
func (s *GroupService) SetStorage(st storage.ImageStorageService) {
	s.storage = st
}

func (s *GroupService) populateGroupImageURLs(group *models.Group, regUsers map[string]*models.User) {
	if group == nil {
		return
	}
	if group.GroupImageKey != "" && s.storage != nil {
		group.GroupImageURL = s.storage.GetURL(group.GroupImageKey)
	}
	if s.storage == nil || len(regUsers) == 0 {
		return
	}
	for i := range group.Members {
		m := &group.Members[i]
		if regUser := lookupUserFromBatch(regUsers, m.UserMobile); regUser != nil && regUser.ProfileImageKey != "" {
			m.ProfileImageKey = regUser.ProfileImageKey
			m.ProfileImageURL = s.storage.GetURL(regUser.ProfileImageKey)
		}
	}
}

func (s *GroupService) GetGroupImage(groupID uint, userMobile string) (*dto.GroupImageResponse, error) {
	group, err := s.groupRepo.GetGroupMetaByID(groupID)
	if err != nil {
		return nil, errors.New("group not found")
	}

	if !isGroupMember(group, userMobile) {
		return nil, errors.New("unauthorized to view group")
	}

	var url string
	if group.GroupImageKey != "" && s.storage != nil {
		url = s.storage.GetURL(group.GroupImageKey)
	}

	return &dto.GroupImageResponse{
		GroupImageKey: group.GroupImageKey,
		GroupImageURL: url,
	}, nil
}

func (s *GroupService) UploadGroupImage(ctx context.Context, groupID uint, userMobile string, fileData []byte) (*dto.GroupImageResponse, error) {
	group, err := s.groupRepo.GetGroupMetaByID(groupID)
	if err != nil {
		return nil, errors.New("group not found")
	}

	// Use existing group permission check (same as UpdateGroup)
	if !isGroupMember(group, userMobile) {
		return nil, errors.New("unauthorized to update group image")
	}

	validated, err := utils.ValidateImage(fileData)
	if err != nil {
		return nil, err
	}

	if s.storage == nil {
		return nil, errors.New("storage service is not configured")
	}

	uniqueID := uuid.New().String()
	newKey := fmt.Sprintf("groups/%d/profile/%s%s", groupID, uniqueID, validated.Extension)

	// 1. Upload new image to R2 storage
	if err := s.storage.Upload(ctx, newKey, fileData, validated.ContentType); err != nil {
		return nil, fmt.Errorf("failed to upload image to storage: %w", err)
	}

	// 2. Persist new key in MySQL
	oldKey := group.GroupImageKey
	if err := s.groupRepo.UpdateGroupImageKey(groupID, newKey); err != nil {
		_ = s.storage.Delete(ctx, newKey)
		return nil, fmt.Errorf("failed to save group image reference to database: %w", err)
	}

	// 3. Delete old R2 object only after new reference is safely stored
	if oldKey != "" && oldKey != newKey {
		_ = s.storage.Delete(ctx, oldKey)
	}

	return &dto.GroupImageResponse{
		GroupImageKey: newKey,
		GroupImageURL: s.storage.GetURL(newKey),
	}, nil
}

func (s *GroupService) RemoveGroupImage(ctx context.Context, groupID uint, userMobile string) error {
	group, err := s.groupRepo.GetGroupMetaByID(groupID)
	if err != nil {
		return errors.New("group not found")
	}

	if !isGroupMember(group, userMobile) {
		return errors.New("unauthorized to update group image")
	}

	if group.GroupImageKey == "" {
		return nil
	}

	oldKey := group.GroupImageKey

	// 1. Clear reference in MySQL first
	if err := s.groupRepo.UpdateGroupImageKey(groupID, ""); err != nil {
		return fmt.Errorf("failed to remove group image reference from database: %w", err)
	}

	// 2. Delete object from storage
	if s.storage != nil && oldKey != "" {
		_ = s.storage.Delete(ctx, oldKey)
	}

	return nil
}

// GetGroupTransactions returns cursor-paginated, server-filtered transactions for a group
// along with authoritative server-computed summary totals and available filter months.
func (s *GroupService) GetGroupTransactions(
	groupID uint,
	userMobile string,
	query dto.GroupTransactionsQuery,
) (*dto.GroupTransactionsResponse, error) {
	group, err := s.groupRepo.GetGroupMetaByID(groupID)
	if err != nil {
		return nil, errors.New("group not found")
	}

	if !isGroupMember(group, userMobile) {
		return nil, errors.New("unauthorized access to group")
	}

	filter, err := buildGroupExpenseFilter(group, query)
	if err != nil {
		return nil, err
	}

	rows, err := s.groupRepo.GetGroupExpensesPaginated(filter)
	if err != nil {
		return nil, err
	}

	hasMore := len(rows) > filter.Limit
	if hasMore {
		rows = rows[:filter.Limit]
	}

	var nextCursor *string
	if hasMore && len(rows) > 0 {
		encoded := encodeGroupExpenseCursor(rows[len(rows)-1], filter.Sort)
		nextCursor = &encoded
	}

	summary, err := s.groupRepo.GetGroupTransactionsSummary(group, userMobile, filter)
	if err != nil {
		return nil, err
	}

	months, err := s.groupRepo.GetGroupAvailableMonths(groupID)
	if err != nil {
		return nil, err
	}

	if rows == nil {
		rows = []models.GroupExpense{}
	}

	return &dto.GroupTransactionsResponse{
		Data:            rows,
		NextCursor:      nextCursor,
		HasMore:         hasMore,
		Summary:         summary,
		AvailableMonths: months,
	}, nil
}

func normalizeTransactionLimit(limit int) int {
	if limit <= 0 {
		return DefaultGroupTransactionsLimit
	}
	if limit > MaxGroupTransactionsLimit {
		return MaxGroupTransactionsLimit
	}
	return limit
}

func buildGroupExpenseFilter(
	group *models.Group,
	query dto.GroupTransactionsQuery,
) (repositories.GroupExpensePageFilter, error) {
	filter := repositories.GroupExpensePageFilter{
		GroupID: group.ID,
		Limit:   normalizeTransactionLimit(query.Limit),
		Sort:    strings.ToLower(strings.TrimSpace(query.Sort)),
		Kind:    strings.ToLower(strings.TrimSpace(query.Kind)),
	}

	if filter.Sort == "" {
		filter.Sort = "newest"
	}
	switch filter.Sort {
	case "newest", "oldest", "highest", "lowest":
	default:
		return filter, &InvalidGroupQueryError{Message: "invalid sort option"}
	}

	switch filter.Kind {
	case "", string(models.GroupExpenseKindExpense), string(models.GroupExpenseKindSettlement):
	default:
		return filter, &InvalidGroupQueryError{Message: "invalid kind filter"}
	}

	if err := applyDateFilters(&filter, query); err != nil {
		return filter, err
	}

	paidBy := strings.TrimSpace(query.PaidBy)
	if paidBy != "" && !strings.EqualFold(paidBy, "ALL") {
		candidates := make([]string, 0, 4)
		seen := make(map[string]bool)
		addCandidate := func(v string) {
			if v != "" && !seen[v] {
				seen[v] = true
				candidates = append(candidates, v)
			}
		}
		for _, m := range group.Members {
			if utils.SameMobile(m.UserMobile, paidBy) {
				addCandidate(m.UserMobile)
			}
		}
		addCandidate(paidBy)
		addCandidate(utils.NormalizeMobile(paidBy))
		filter.PaidByMobiles = candidates
	}

	if strings.TrimSpace(query.Cursor) != "" {
		if err := decodeGroupExpenseCursor(query.Cursor, filter.Sort, &filter); err != nil {
			return filter, err
		}
	}

	return filter, nil
}

func applyDateFilters(
	filter *repositories.GroupExpensePageFilter,
	query dto.GroupTransactionsQuery,
) error {
	monthStr := strings.TrimSpace(query.Month)
	yearStr := strings.TrimSpace(query.Year)

	if monthStr != "" {
		if strings.Contains(monthStr, "-") {
			parsed, err := time.ParseInLocation("2006-01", monthStr, time.Local)
			if err != nil {
				return &InvalidGroupQueryError{Message: "invalid month format; expected 1-12 or YYYY-MM"}
			}
			end := parsed.AddDate(0, 1, 0)
			filter.StartTime = &parsed
			filter.EndTime = &end
			filter.EndInclusive = false
		} else {
			m, err := strconv.Atoi(monthStr)
			if err != nil || m < 1 || m > 12 {
				return &InvalidGroupQueryError{Message: "invalid month; expected integer between 1 and 12"}
			}
			yr := time.Now().In(time.Local).Year()
			if yearStr != "" {
				parsedYr, err := strconv.Atoi(yearStr)
				if err != nil || parsedYr < 1970 || parsedYr > 9999 {
					return &InvalidGroupQueryError{Message: "invalid year"}
				}
				yr = parsedYr
			}
			start := time.Date(yr, time.Month(m), 1, 0, 0, 0, 0, time.Local)
			end := start.AddDate(0, 1, 0)
			filter.StartTime = &start
			filter.EndTime = &end
			filter.EndInclusive = false
		}
	} else if yearStr != "" {
		parsedYr, err := strconv.Atoi(yearStr)
		if err != nil || parsedYr < 1970 || parsedYr > 9999 {
			return &InvalidGroupQueryError{Message: "invalid year"}
		}
		start := time.Date(parsedYr, time.January, 1, 0, 0, 0, 0, time.Local)
		end := start.AddDate(1, 0, 0)
		filter.StartTime = &start
		filter.EndTime = &end
		filter.EndInclusive = false
	}

	if startStr := strings.TrimSpace(query.StartDate); startStr != "" {
		parsed, _, err := parseFlexibleDate(startStr)
		if err != nil {
			return &InvalidGroupQueryError{Message: "invalid start_date; expected YYYY-MM-DD or RFC3339"}
		}
		filter.StartTime = &parsed
	}

	if endStr := strings.TrimSpace(query.EndDate); endStr != "" {
		parsed, isDateOnly, err := parseFlexibleDate(endStr)
		if err != nil {
			return &InvalidGroupQueryError{Message: "invalid end_date; expected YYYY-MM-DD or RFC3339"}
		}
		if isDateOnly {
			nextDay := parsed.AddDate(0, 0, 1)
			filter.EndTime = &nextDay
			filter.EndInclusive = false
		} else {
			filter.EndTime = &parsed
			filter.EndInclusive = true
		}
	}

	return nil
}

func parseFlexibleDate(raw string) (time.Time, bool, error) {
	if t, err := time.ParseInLocation("2006-01-02", raw, time.Local); err == nil {
		return t, true, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, false, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, false, nil
	}
	return time.Time{}, false, errors.New("unparseable date")
}

func encodeGroupExpenseCursor(exp models.GroupExpense, sortMode string) string {
	var raw string
	switch sortMode {
	case "highest", "lowest":
		raw = fmt.Sprintf("%.2f|%d", exp.Amount, exp.ID)
	default:
		raw = fmt.Sprintf("%s|%d", exp.CreatedAt.Format(time.RFC3339Nano), exp.ID)
	}
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeGroupExpenseCursor(
	cursorToken string,
	sortMode string,
	filter *repositories.GroupExpensePageFilter,
) error {
	decodedBytes, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(cursorToken))
	if err != nil {
		return &InvalidGroupQueryError{Message: "invalid cursor encoding"}
	}
	parts := strings.Split(string(decodedBytes), "|")
	if len(parts) != 2 {
		return &InvalidGroupQueryError{Message: "invalid cursor payload"}
	}

	idVal, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil || idVal == 0 {
		return &InvalidGroupQueryError{Message: "invalid cursor id"}
	}
	filter.CursorID = uint(idVal)
	filter.HasCursor = true

	switch sortMode {
	case "highest", "lowest":
		amt, err := strconv.ParseFloat(parts[0], 64)
		if err != nil {
			return &InvalidGroupQueryError{Message: "invalid cursor amount"}
		}
		filter.CursorAmount = &amt
	default:
		ts, err := time.Parse(time.RFC3339Nano, parts[0])
		if err != nil {
			return &InvalidGroupQueryError{Message: "invalid cursor timestamp"}
		}
		filter.CursorCreatedAt = &ts
	}

	return nil
}

// InviteMember creates a pending group invitation for a peer identified by phone number or email.
func (s *GroupService) InviteMember(
	groupID uint,
	requesterMobile string,
	req dto.GroupInviteRequest,
) (*models.GroupInvite, error) {
	group, err := s.groupRepo.GetGroupMetaByID(groupID)
	if err != nil {
		return nil, err
	}
	if !isGroupMember(group, requesterMobile) {
		return nil, errors.New("only group members can send invitations")
	}

	rawMobile := strings.TrimSpace(req.Mobile)
	rawEmail := strings.ToLower(strings.TrimSpace(req.Email))
	var normMobile string
	if rawMobile != "" {
		parsedMobile, mErr := utils.NormalizeToE164(rawMobile, firstRegionHint(req.Region, req.CountryCode))
		if mErr != nil {
			return nil, mErr
		}
		normMobile = parsedMobile
	}
	if normMobile == "" && rawEmail == "" {
		return nil, errors.New("phone number or email is required")
	}

	var targetUser *models.User
	if normMobile != "" {
		if u, uErr := s.userRepo.GetByMobile(normMobile); uErr == nil && u != nil {
			targetUser = u
		}
	} else if rawEmail != "" {
		if u, uErr := s.userRepo.GetByEmail(rawEmail); uErr == nil && u != nil {
			targetUser = u
			if m := utils.NormalizeMobile(u.Mobile); m != "" {
				normMobile = m
			}
		}
	}

	for _, m := range group.Members {
		if normMobile != "" && utils.SameMobile(m.UserMobile, normMobile) {
			return nil, errors.New("user is already a member of this group")
		}
	}

	var existing models.GroupInvite
	dupQuery := s.db.Where("group_id = ? AND status = ?", groupID, models.GroupInviteStatusPending)
	if normMobile != "" && rawEmail != "" {
		dupQuery = dupQuery.Where("invitee_mobile = ? OR LOWER(invitee_email) = ?", normMobile, rawEmail)
	} else if normMobile != "" {
		dupQuery = dupQuery.Where("invitee_mobile = ?", normMobile)
	} else {
		dupQuery = dupQuery.Where("LOWER(invitee_email) = ?", rawEmail)
	}
	if err := dupQuery.First(&existing).Error; err == nil && existing.ID > 0 {
		return &existing, nil
	}

	inviterName := requesterMobile
	if inviter, uErr := s.userRepo.GetByMobile(requesterMobile); uErr == nil && inviter != nil && strings.TrimSpace(inviter.FullName) != "" {
		inviterName = strings.TrimSpace(inviter.FullName)
	}

	invitedVia := "phone"
	if rawMobile == "" {
		invitedVia = "email"
	}

	invite := models.GroupInvite{
		GroupID:       groupID,
		GroupName:     group.Name,
		InviterMobile: utils.NormalizeMobile(requesterMobile),
		InviterName:   inviterName,
		InviteeMobile: normMobile,
		InviteeEmail:  rawEmail,
		InvitedVia:    invitedVia,
		Status:        models.GroupInviteStatusPending,
	}
	if invite.InviterMobile == "" {
		invite.InviterMobile = requesterMobile
	}

	if err := s.db.Create(&invite).Error; err != nil {
		return nil, err
	}

	notifyMobile := normMobile
	if notifyMobile == "" && targetUser != nil {
		notifyMobile = utils.NormalizeMobile(targetUser.Mobile)
	}
	if notifyMobile != "" && s.dispatcher != nil {
		go func() {
			title := "Group Invitation"
			body := fmt.Sprintf("%s invited you to join %s.", inviterName, group.Name)
			data := map[string]string{
				"type":       "group_invite",
				"invite_id":  fmt.Sprintf("%d", invite.ID),
				"group_id":   fmt.Sprintf("%d", groupID),
				"group_name": group.Name,
			}
			key := fmt.Sprintf("grp_%d_invite_%d", groupID, invite.ID)
			_, _ = s.dispatcher.EnqueueNotification(key, "user", []string{notifyMobile}, title, body, data)
		}()
	}

	return &invite, nil
}

// GetPendingInvites returns pending group invites matching the user's mobile or email.
func (s *GroupService) GetPendingInvites(userMobile string) ([]models.GroupInvite, error) {
	normMobile := utils.NormalizeMobile(userMobile)
	userEmail := ""
	if u, err := s.userRepo.GetByMobile(normMobile); err == nil && u != nil {
		userEmail = strings.ToLower(strings.TrimSpace(u.Email))
	}

	if normMobile == "" && userEmail == "" {
		return []models.GroupInvite{}, nil
	}

	query := s.db.Model(&models.GroupInvite{}).Where("status = ?", models.GroupInviteStatusPending)
	if normMobile != "" && userEmail != "" {
		query = query.Where("invitee_mobile = ? OR LOWER(invitee_email) = ?", normMobile, userEmail)
	} else if normMobile != "" {
		query = query.Where("invitee_mobile = ?", normMobile)
	} else {
		query = query.Where("LOWER(invitee_email) = ?", userEmail)
	}

	var invites []models.GroupInvite
	if err := query.Order("created_at DESC").Find(&invites).Error; err != nil {
		return nil, err
	}
	return invites, nil
}

func (s *GroupService) inviteMatchesUser(invite *models.GroupInvite, userMobile string) (bool, *models.User) {
	if invite == nil {
		return false, nil
	}
	if invite.InviteeMobile != "" && utils.SameMobile(invite.InviteeMobile, userMobile) {
		return true, nil
	}
	if invite.InviteeEmail != "" {
		if u, err := s.userRepo.GetByMobile(userMobile); err == nil && u != nil {
			return strings.EqualFold(strings.TrimSpace(u.Email), strings.TrimSpace(invite.InviteeEmail)), u
		}
	}
	return false, nil
}

// AcceptInvite marks a pending invite as accepted and joins the user into the group.
func (s *GroupService) AcceptInvite(inviteID uint, userMobile string) (*models.Group, error) {
	var invite models.GroupInvite
	if err := s.db.First(&invite, inviteID).Error; err != nil {
		return nil, errors.New("invitation not found")
	}
	matched, matchedUser := s.inviteMatchesUser(&invite, userMobile)
	if !matched {
		return nil, errors.New("unauthorized to accept this invitation")
	}
	if invite.Status == models.GroupInviteStatusDeclined {
		return nil, errors.New("invitation has already been declined")
	}

	group, err := s.groupRepo.GetGroupMetaByID(invite.GroupID)
	if err != nil {
		return nil, err
	}

	alreadyMember := isGroupMember(group, userMobile)
	if !alreadyMember {
		cleanMobile := utils.NormalizeMobile(userMobile)
		if cleanMobile == "" {
			cleanMobile = userMobile
		}
		memberName := cleanMobile
		var memberUserID *uint
		u := matchedUser
		if u == nil {
			if fetched, uErr := s.userRepo.GetByMobile(cleanMobile); uErr == nil && fetched != nil {
				u = fetched
			}
		}
		if u != nil && u.ID > 0 {
			memberUserID = &u.ID
			if strings.TrimSpace(u.FullName) != "" {
				memberName = strings.TrimSpace(u.FullName)
			}
		}
		member := models.GroupMember{
			GroupID:    invite.GroupID,
			UserID:     memberUserID,
			UserMobile: cleanMobile,
			UserName:   memberName,
			Balance:    0,
		}
		if err := s.groupRepo.AddMember(&member); err != nil {
			return nil, err
		}
		group.Members = append(group.Members, member)
	}

	if invite.Status != models.GroupInviteStatusAccepted {
		if err := s.db.Model(&invite).Update("status", models.GroupInviteStatusAccepted).Error; err != nil {
			return nil, err
		}
	}

	expenses, err := s.groupRepo.GetRecentExpensesByGroupID(
		invite.GroupID,
		repositories.DefaultGroupDetailsExpenseLimit,
	)
	if err != nil {
		return nil, err
	}
	group.Expenses = expenses
	return s.finalizeGroupDetails(group, userMobile)
}

// DeclineInvite marks a pending invite as declined without adding the user to the group.
func (s *GroupService) DeclineInvite(inviteID uint, userMobile string) error {
	var invite models.GroupInvite
	if err := s.db.First(&invite, inviteID).Error; err != nil {
		return errors.New("invitation not found")
	}
	if matched, _ := s.inviteMatchesUser(&invite, userMobile); !matched {
		return errors.New("unauthorized to decline this invitation")
	}
	return s.db.Model(&invite).Update("status", models.GroupInviteStatusDeclined).Error
}
