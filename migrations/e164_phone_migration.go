package migrations

import (
	"fmt"
	"log"
	"sort"
	"strings"

	"split-udhar-apis/models"
	"split-udhar-apis/utils"

	"gorm.io/gorm"
)

// PhoneConflict describes rows that map to the same canonical E.164 number and
// would collide under a unique index if blindly normalized in place.
type PhoneConflict struct {
	Table           string   `json:"table"`
	CanonicalMobile string   `json:"canonical_mobile"`
	PrimaryID       uint     `json:"primary_id"`
	ConflictingIDs  []uint   `json:"conflicting_ids"`
	RawValues       []string `json:"raw_values"`
	Resolution      string   `json:"resolution"`
}

// E164MigrationOptions controls dry-run vs apply behavior and duplicate handling.
type E164MigrationOptions struct {
	Apply             bool
	ResolveDuplicates bool
	FailOnConflict    bool
}

// E164MigrationReport summarizes what changed (or would change in dry-run)
// across all tables containing phone numbers.
type E164MigrationReport struct {
	DryRun      bool             `json:"dry_run"`
	RowsUpdated map[string]int64 `json:"rows_updated"`
	Conflicts   []PhoneConflict  `json:"conflicts"`
	TotalUpdated int64           `json:"total_updated"`
}

func normalizeLegacyPhone(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.Contains(trimmed, "@") {
		return "", false
	}
	e164, err := utils.NormalizeToE164(trimmed, utils.DefaultPhoneRegion)
	if err != nil || e164 == "" {
		return "", false
	}
	return e164, e164 != raw
}

func normalizeCommaSeparatedPhones(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw, false
	}
	parts := strings.Split(raw, ",")
	changed := false
	out := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))

	for _, p := range parts {
		token := strings.TrimSpace(p)
		if token == "" {
			continue
		}
		if e164, err := utils.NormalizeToE164(token, utils.DefaultPhoneRegion); err == nil && e164 != "" {
			if e164 != token {
				changed = true
			}
			if !seen[e164] {
				seen[e164] = true
				out = append(out, e164)
			} else {
				changed = true
			}
		} else {
			if !seen[token] {
				seen[token] = true
				out = append(out, token)
			}
		}
	}

	joined := strings.Join(out, ",")
	if joined != raw {
		changed = true
	}
	return joined, changed
}

// MigratePhonesToE164 safely and idempotently converts stored legacy phone
// numbers to canonical E.164 (defaulting bare 10-digit numbers to +91...)
// while logging any duplicate account conflicts without crashing startup.
func MigratePhonesToE164(db *gorm.DB) error {
	report, err := MigratePhonesToE164WithOptions(db, E164MigrationOptions{
		Apply:             true,
		ResolveDuplicates: false,
		FailOnConflict:    false,
	})
	if err != nil {
		return err
	}
	for _, c := range report.Conflicts {
		log.Printf("[E164 MIGRATION CONFLICT] table=%s canonical=%s primary_id=%d conflicting_ids=%v raw=%v resolution=%s",
			c.Table, c.CanonicalMobile, c.PrimaryID, c.ConflictingIDs, c.RawValues, c.Resolution)
	}
	return nil
}

// MigratePhonesToE164WithOptions inspects and optionally converts all phone
// columns across users, transactions, group_members, group_expenses,
// removed_friends, group_invites, pending_users, otp_verifications, and user_devices.
func MigratePhonesToE164WithOptions(db *gorm.DB, opts E164MigrationOptions) (*E164MigrationReport, error) {
	report := &E164MigrationReport{
		DryRun:      !opts.Apply,
		RowsUpdated: make(map[string]int64),
	}
	if db == nil {
		return report, nil
	}

	addUpdate := func(table string, n int64) {
		if n > 0 {
			report.RowsUpdated[table] += n
			report.TotalUpdated += n
		}
	}

	// 1. Users table (check for duplicate canonical E.164 accounts first)
	if db.Migrator().HasTable(&models.User{}) {
		type userRow struct {
			ID         uint
			Mobile     string
			IsVerified bool
		}
		var rows []userRow
		if err := db.Unscoped().Table("users").
			Select("id, mobile, is_verified").
			Order("id ASC").
			Scan(&rows).Error; err != nil {
			return report, fmt.Errorf("e164 migration failed reading users: %w", err)
		}

		byCanonical := make(map[string][]userRow)
		for _, r := range rows {
			e164, _ := utils.NormalizeToE164(r.Mobile, utils.DefaultPhoneRegion)
			if e164 == "" {
				continue
			}
			byCanonical[e164] = append(byCanonical[e164], r)
		}

		for canonical, group := range byCanonical {
			// Sort so primary account comes first: already canonical > verified > lowest ID.
			sort.SliceStable(group, func(i, j int) bool {
				iCan := group[i].Mobile == canonical
				jCan := group[j].Mobile == canonical
				if iCan != jCan {
					return iCan
				}
				if group[i].IsVerified != group[j].IsVerified {
					return group[i].IsVerified
				}
				return group[i].ID < group[j].ID
			})

			primary := group[0]
			if len(group) > 1 {
				conflict := PhoneConflict{
					Table:           "users",
					CanonicalMobile: canonical,
					PrimaryID:       primary.ID,
				}
				for _, r := range group {
					conflict.RawValues = append(conflict.RawValues, r.Mobile)
					if r.ID != primary.ID {
						conflict.ConflictingIDs = append(conflict.ConflictingIDs, r.ID)
					}
				}
				if opts.ResolveDuplicates {
					conflict.Resolution = "kept primary user and deleted conflicting duplicate user row(s)"
				} else {
					conflict.Resolution = "flagged: skipped conflicting duplicate row(s) to preserve unique index"
				}
				report.Conflicts = append(report.Conflicts, conflict)

				if opts.Apply && opts.ResolveDuplicates {
					// If primary itself needs upgrading and another duplicate holds canonical, free canonical first.
					if primary.Mobile != canonical {
						for _, dup := range group[1:] {
							if dup.Mobile == canonical {
								if err := db.Unscoped().Table("users").Where("id = ?", dup.ID).Delete(nil).Error; err != nil {
									return report, fmt.Errorf("e164 migration failed deleting duplicate user %d: %w", dup.ID, err)
								}
								addUpdate("users_duplicates_removed", 1)
							}
						}
					}
					for _, dup := range group[1:] {
						if dup.Mobile != canonical {
							if err := db.Unscoped().Table("users").Where("id = ?", dup.ID).Delete(nil).Error; err != nil {
								return report, fmt.Errorf("e164 migration failed deleting duplicate user %d: %w", dup.ID, err)
							}
							addUpdate("users_duplicates_removed", 1)
						}
					}
				}
			}

			// Safely upgrade primary row only if no conflicting un-deleted duplicate occupies canonical.
			occupiedByOther := false
			for _, other := range group[1:] {
				if other.Mobile == canonical && !opts.ResolveDuplicates {
					occupiedByOther = true
					break
				}
			}
			if primary.Mobile != canonical && !occupiedByOther {
				if opts.Apply {
					if err := db.Unscoped().Table("users").Where("id = ?", primary.ID).
						Update("mobile", canonical).Error; err != nil {
						return report, fmt.Errorf("e164 migration failed updating user %d: %w", primary.ID, err)
					}
				}
				addUpdate("users", 1)
			}
		}
	}

	if opts.FailOnConflict && len(report.Conflicts) > 0 && !opts.ResolveDuplicates {
		return report, fmt.Errorf("e164 migration aborted: detected %d duplicate user phone conflict(s)", len(report.Conflicts))
	}

	// 2. Transactions table (from_mobile, to_mobile, created_by/updated_by if mobile)
	if db.Migrator().HasTable(&models.Transaction{}) {
		type txRow struct {
			ID         uint
			FromMobile string
			ToMobile   string
			CreatedBy  string
			UpdatedBy  string
		}
		var rows []txRow
		if err := db.Unscoped().Table("transactions").
			Select("id, from_mobile, to_mobile, created_by, updated_by").
			Scan(&rows).Error; err != nil {
			return report, fmt.Errorf("e164 migration failed reading transactions: %w", err)
		}
		for _, r := range rows {
			updates := map[string]interface{}{}
			if n, changed := normalizeLegacyPhone(r.FromMobile); changed {
				updates["from_mobile"] = n
			}
			if n, changed := normalizeLegacyPhone(r.ToMobile); changed {
				updates["to_mobile"] = n
			}
			if n, changed := normalizeLegacyPhone(r.CreatedBy); changed {
				updates["created_by"] = n
			}
			if n, changed := normalizeLegacyPhone(r.UpdatedBy); changed {
				updates["updated_by"] = n
			}
			if len(updates) > 0 {
				if opts.Apply {
					if err := db.Unscoped().Table("transactions").Where("id = ?", r.ID).Updates(updates).Error; err != nil {
						return report, fmt.Errorf("e164 migration failed updating transaction %d: %w", r.ID, err)
					}
				}
				addUpdate("transactions", 1)
			}
		}
	}

	// 3. Groups table (created_by)
	if db.Migrator().HasTable(&models.Group{}) {
		type groupRow struct {
			ID        uint
			CreatedBy string
		}
		var rows []groupRow
		if err := db.Unscoped().Table("groups").Select("id, created_by").Scan(&rows).Error; err != nil {
			return report, fmt.Errorf("e164 migration failed reading groups: %w", err)
		}
		for _, r := range rows {
			if n, changed := normalizeLegacyPhone(r.CreatedBy); changed {
				if opts.Apply {
					if err := db.Unscoped().Table("groups").Where("id = ?", r.ID).Update("created_by", n).Error; err != nil {
						return report, fmt.Errorf("e164 migration failed updating group %d: %w", r.ID, err)
					}
				}
				addUpdate("groups", 1)
			}
		}
	}

	// 4. GroupMembers table (user_mobile)
	if db.Migrator().HasTable(&models.GroupMember{}) {
		type memberRow struct {
			ID         uint
			UserMobile string
		}
		var rows []memberRow
		if err := db.Unscoped().Table("group_members").Select("id, user_mobile").Scan(&rows).Error; err != nil {
			return report, fmt.Errorf("e164 migration failed reading group_members: %w", err)
		}
		for _, r := range rows {
			if n, changed := normalizeLegacyPhone(r.UserMobile); changed {
				if opts.Apply {
					if err := db.Unscoped().Table("group_members").Where("id = ?", r.ID).Update("user_mobile", n).Error; err != nil {
						return report, fmt.Errorf("e164 migration failed updating group_member %d: %w", r.ID, err)
					}
				}
				addUpdate("group_members", 1)
			}
		}
	}

	// 5. GroupExpenses table (payer_mobile, receiver_mobile, created_by, deleted_by, split_with)
	if db.Migrator().HasTable(&models.GroupExpense{}) {
		type expRow struct {
			ID             uint
			PayerMobile    string
			ReceiverMobile string
			CreatedBy      string
			DeletedBy      string
			SplitWith      string
		}
		var rows []expRow
		if err := db.Unscoped().Table("group_expenses").
			Select("id, payer_mobile, receiver_mobile, created_by, deleted_by, split_with").
			Scan(&rows).Error; err != nil {
			return report, fmt.Errorf("e164 migration failed reading group_expenses: %w", err)
		}
		for _, r := range rows {
			updates := map[string]interface{}{}
			if n, changed := normalizeLegacyPhone(r.PayerMobile); changed {
				updates["payer_mobile"] = n
			}
			if n, changed := normalizeLegacyPhone(r.ReceiverMobile); changed {
				updates["receiver_mobile"] = n
			}
			if n, changed := normalizeLegacyPhone(r.CreatedBy); changed {
				updates["created_by"] = n
			}
			if n, changed := normalizeLegacyPhone(r.DeletedBy); changed {
				updates["deleted_by"] = n
			}
			if split, changed := normalizeCommaSeparatedPhones(r.SplitWith); changed {
				updates["split_with"] = split
			}
			if len(updates) > 0 {
				if opts.Apply {
					if err := db.Unscoped().Table("group_expenses").Where("id = ?", r.ID).Updates(updates).Error; err != nil {
						return report, fmt.Errorf("e164 migration failed updating group_expense %d: %w", r.ID, err)
					}
				}
				addUpdate("group_expenses", 1)
			}
		}
	}

	// 5b. Edit logs tables (edited_by when mobile stored)
	for _, tableName := range []string{"group_expense_edit_logs", "transaction_edit_logs"} {
		if !db.Migrator().HasTable(tableName) {
			continue
		}
		type logRow struct {
			ID       uint
			EditedBy string
		}
		var rows []logRow
		if err := db.Table(tableName).Select("id, edited_by").Scan(&rows).Error; err != nil {
			return report, fmt.Errorf("e164 migration failed reading %s: %w", tableName, err)
		}
		for _, r := range rows {
			if n, changed := normalizeLegacyPhone(r.EditedBy); changed {
				if opts.Apply {
					if err := db.Table(tableName).Where("id = ?", r.ID).Update("edited_by", n).Error; err != nil {
						return report, fmt.Errorf("e164 migration failed updating %s %d: %w", tableName, r.ID, err)
					}
				}
				addUpdate(tableName, 1)
			}
		}
	}

	// 6. RemovedFriends table (user_mobile, friend_mobile; deduplicate composite unique index pairs safely)
	if db.Migrator().HasTable(&models.RemovedFriend{}) {
		type rfRow struct {
			ID           uint
			UserMobile   string
			FriendMobile string
		}
		var rows []rfRow
		if err := db.Table("removed_friends").Select("id, user_mobile, friend_mobile").Order("id ASC").Scan(&rows).Error; err != nil {
			return report, fmt.Errorf("e164 migration failed reading removed_friends: %w", err)
		}
		seenPairs := make(map[string]uint, len(rows))
		for _, r := range rows {
			normU, uChanged := normalizeLegacyPhone(r.UserMobile)
			if normU == "" {
				normU = strings.TrimSpace(r.UserMobile)
			}
			normF, fChanged := normalizeLegacyPhone(r.FriendMobile)
			if normF == "" {
				normF = strings.TrimSpace(r.FriendMobile)
			}
			pairKey := normU + "|" + normF
			if _, exists := seenPairs[pairKey]; exists {
				if opts.Apply {
					if err := db.Table("removed_friends").Where("id = ?", r.ID).Delete(nil).Error; err != nil {
						return report, fmt.Errorf("e164 migration failed deduplicating removed_friend %d: %w", r.ID, err)
					}
				}
				addUpdate("removed_friends", 1)
				continue
			}
			seenPairs[pairKey] = r.ID
			if uChanged || fChanged {
				if opts.Apply {
					if err := db.Table("removed_friends").Where("id = ?", r.ID).Updates(map[string]interface{}{
						"user_mobile":   normU,
						"friend_mobile": normF,
					}).Error; err != nil {
						return report, fmt.Errorf("e164 migration failed updating removed_friend %d: %w", r.ID, err)
					}
				}
				addUpdate("removed_friends", 1)
			}
		}
	}

	// 7. GroupInvites table (inviter_mobile, invitee_mobile)
	if db.Migrator().HasTable(&models.GroupInvite{}) {
		type invRow struct {
			ID            uint
			InviterMobile string
			InviteeMobile string
		}
		var rows []invRow
		if err := db.Unscoped().Table("group_invites").Select("id, inviter_mobile, invitee_mobile").Scan(&rows).Error; err != nil {
			return report, fmt.Errorf("e164 migration failed reading group_invites: %w", err)
		}
		for _, r := range rows {
			updates := map[string]interface{}{}
			if n, changed := normalizeLegacyPhone(r.InviterMobile); changed {
				updates["inviter_mobile"] = n
			}
			if n, changed := normalizeLegacyPhone(r.InviteeMobile); changed {
				updates["invitee_mobile"] = n
			}
			if len(updates) > 0 {
				if opts.Apply {
					if err := db.Unscoped().Table("group_invites").Where("id = ?", r.ID).Updates(updates).Error; err != nil {
						return report, fmt.Errorf("e164 migration failed updating group_invite %d: %w", r.ID, err)
					}
				}
				addUpdate("group_invites", 1)
			}
		}
	}

	// 8. PendingUsers table (deduplicate by canonical mobile before converting)
	if db.Migrator().HasTable(&models.PendingUser{}) {
		type pRow struct {
			ID     uint
			Mobile string
		}
		var rows []pRow
		if err := db.Table("pending_users").Select("id, mobile").Order("id DESC").Scan(&rows).Error; err != nil {
			return report, fmt.Errorf("e164 migration failed reading pending_users: %w", err)
		}
		seenPending := make(map[string]bool, len(rows))
		for _, r := range rows {
			norm, changed := normalizeLegacyPhone(r.Mobile)
			if norm == "" {
				norm = strings.TrimSpace(r.Mobile)
			}
			if seenPending[norm] {
				if opts.Apply {
					if err := db.Table("pending_users").Where("id = ?", r.ID).Delete(nil).Error; err != nil {
						return report, fmt.Errorf("e164 migration failed deduplicating pending_user %d: %w", r.ID, err)
					}
				}
				addUpdate("pending_users", 1)
				continue
			}
			seenPending[norm] = true
			if changed {
				if opts.Apply {
					if err := db.Table("pending_users").Where("id = ?", r.ID).Update("mobile", norm).Error; err != nil {
						return report, fmt.Errorf("e164 migration failed updating pending_user %d: %w", r.ID, err)
					}
				}
				addUpdate("pending_users", 1)
			}
		}
	}

	// 9. OTPVerifications table
	if db.Migrator().HasTable(&models.OTPVerification{}) {
		type otpRow struct {
			ID     uint
			Mobile string
		}
		var rows []otpRow
		if err := db.Table("otp_verifications").Select("id, mobile").Scan(&rows).Error; err != nil {
			return report, fmt.Errorf("e164 migration failed reading otp_verifications: %w", err)
		}
		for _, r := range rows {
			if n, changed := normalizeLegacyPhone(r.Mobile); changed {
				if opts.Apply {
					if err := db.Table("otp_verifications").Where("id = ?", r.ID).Update("mobile", n).Error; err != nil {
						return report, fmt.Errorf("e164 migration failed updating otp_verification %d: %w", r.ID, err)
					}
				}
				addUpdate("otp_verifications", 1)
			}
		}
	}

	// 10. UserDevices table
	if db.Migrator().HasTable(&models.UserDevice{}) {
		type devRow struct {
			ID     uint
			Mobile string
		}
		var rows []devRow
		if err := db.Unscoped().Table("user_devices").Select("id, mobile").Scan(&rows).Error; err != nil {
			return report, fmt.Errorf("e164 migration failed reading user_devices: %w", err)
		}
		for _, r := range rows {
			if n, changed := normalizeLegacyPhone(r.Mobile); changed {
				if opts.Apply {
					if err := db.Unscoped().Table("user_devices").Where("id = ?", r.ID).Update("mobile", n).Error; err != nil {
						return report, fmt.Errorf("e164 migration failed updating user_device %d: %w", r.ID, err)
					}
				}
				addUpdate("user_devices", 1)
			}
		}
	}

	return report, nil
}
