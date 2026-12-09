package repositories

import (
	"split-udhar-apis/models"
	"split-udhar-apis/utils"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
)

const mobileLookupCacheTTL = 60 * time.Second
const maxMobileLookupCacheEntries = 5000

type cachedUserLookup struct {
	user      *models.User
	expiresAt time.Time
}

type UserRepository struct {
	DB          *gorm.DB
	cacheMu     sync.RWMutex
	mobileCache map[string]cachedUserLookup
}

func NewUserRepository(db *gorm.DB) *UserRepository {
	return &UserRepository{
		DB:          db,
		mobileCache: make(map[string]cachedUserLookup),
	}
}

func (r *UserRepository) invalidateMobileCache(mobiles ...string) {
	if r == nil {
		return
	}
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if r.mobileCache == nil {
		return
	}
	for _, m := range mobiles {
		trimmed := strings.TrimSpace(m)
		if trimmed != "" {
			delete(r.mobileCache, trimmed)
		}
		if norm := utils.NormalizeMobile(trimmed); norm != "" {
			delete(r.mobileCache, norm)
		}
	}
}

func (r *UserRepository) GetByEmail(email string) (*models.User, error) {
	if email == "" {
		return nil, nil
	}
	var users []models.User
	err := r.DB.Where("email = ?", email).Limit(1).Find(&users).Error
	if err != nil {
		return nil, err
	}
	if len(users) == 0 {
		return nil, nil
	}
	return &users[0], nil
}

func (r *UserRepository) GetByGoogleID(googleID string) (*models.User, error) {
	if googleID == "" {
		return nil, nil
	}
	var users []models.User
	err := r.DB.Where("google_id = ?", googleID).Limit(1).Find(&users).Error
	if err != nil {
		return nil, err
	}
	if len(users) == 0 {
		return nil, nil
	}
	return &users[0], nil
}

func (r *UserRepository) GetByMobile(mobile string) (*models.User, error) {
	variants := utils.MobileLookupVariants(mobile)
	if len(variants) == 0 {
		return nil, nil
	}

	var users []models.User
	err := r.DB.Where("mobile IN ?", variants).Limit(1).Find(&users).Error
	if err != nil {
		return nil, err
	}
	if len(users) == 0 {
		return nil, nil
	}

	return &users[0], nil
}

// GetByMobiles fetches registered users (id, mobile, full_name only) matching
// any of the supplied mobile numbers in a single indexed batch query, using a
// short-lived in-memory TTL cache to avoid repeated SQL IN (...) lookups across
// rapid dashboard/group refreshes.
func (r *UserRepository) GetByMobiles(mobiles []string) (map[string]*models.User, error) {
	result := make(map[string]*models.User)
	if len(mobiles) == 0 {
		return result, nil
	}

	now := time.Now()
	uncachedMobiles := make([]string, 0, len(mobiles))
	uncachedKeys := make(map[string]string)

	r.cacheMu.RLock()
	for _, m := range mobiles {
		trimmed := strings.TrimSpace(m)
		if trimmed == "" {
			continue
		}
		key := utils.NormalizeMobile(trimmed)
		if key == "" {
			key = trimmed
		}
		if r.mobileCache != nil {
			if entry, ok := r.mobileCache[key]; ok && now.Before(entry.expiresAt) {
				if entry.user != nil {
					if norm := utils.NormalizeMobile(entry.user.Mobile); norm != "" {
						result[norm] = entry.user
					}
					result[entry.user.Mobile] = entry.user
					result[trimmed] = entry.user
				}
				continue
			}
		}
		if _, queued := uncachedKeys[key]; !queued {
			uncachedKeys[key] = trimmed
			uncachedMobiles = append(uncachedMobiles, trimmed)
		}
	}
	r.cacheMu.RUnlock()

	if len(uncachedMobiles) == 0 {
		return result, nil
	}

	variantSet := make(map[string]struct{}, len(uncachedMobiles)*4)
	allVariants := make([]string, 0, len(uncachedMobiles)*4)
	for _, m := range uncachedMobiles {
		for _, v := range utils.MobileLookupVariants(m) {
			if _, ok := variantSet[v]; !ok {
				variantSet[v] = struct{}{}
				allVariants = append(allVariants, v)
			}
		}
	}
	if len(allVariants) == 0 {
		return result, nil
	}

	fetchedByKey := make(map[string]*models.User, len(uncachedMobiles))
	const batchSize = 500
	for start := 0; start < len(allVariants); start += batchSize {
		end := start + batchSize
		if end > len(allVariants) {
			end = len(allVariants)
		}
		var users []models.User
		if err := r.DB.Select("id, mobile, full_name").Where("mobile IN ?", allVariants[start:end]).Find(&users).Error; err != nil {
			return nil, err
		}
		for i := range users {
			u := &users[i]
			if norm := utils.NormalizeMobile(u.Mobile); norm != "" {
				if _, exists := result[norm]; !exists {
					result[norm] = u
				}
				if _, exists := fetchedByKey[norm]; !exists {
					fetchedByKey[norm] = u
				}
			}
			if _, exists := result[u.Mobile]; !exists {
				result[u.Mobile] = u
			}
			if _, exists := fetchedByKey[u.Mobile]; !exists {
				fetchedByKey[u.Mobile] = u
			}
		}
	}

	expiry := time.Now().Add(mobileLookupCacheTTL)
	r.cacheMu.Lock()
	if r.mobileCache == nil {
		r.mobileCache = make(map[string]cachedUserLookup)
	} else if len(r.mobileCache) > maxMobileLookupCacheEntries {
		pruneNow := time.Now()
		for k, v := range r.mobileCache {
			if !pruneNow.Before(v.expiresAt) {
				delete(r.mobileCache, k)
			}
		}
	}
	for key, raw := range uncachedKeys {
		u := fetchedByKey[key]
		if u == nil {
			u = fetchedByKey[raw]
		}
		r.mobileCache[key] = cachedUserLookup{
			user:      u,
			expiresAt: expiry,
		}
	}
	r.cacheMu.Unlock()

	return result, nil
}

func (r *UserRepository) Create(user *models.User) error {
	if err := r.DB.Create(user).Error; err != nil {
		return err
	}
	r.invalidateMobileCache(user.Mobile)
	return nil
}

func (r *UserRepository) GetByID(id uint) (*models.User, error) {

	var user models.User

	err := r.DB.First(&user, id).Error
	if err != nil {
		return nil, err
	}

	return &user, nil
}

func (r *UserRepository) Update(user *models.User) error {
	if err := r.DB.Save(user).Error; err != nil {
		return err
	}
	r.invalidateMobileCache(user.Mobile)
	return nil
}

func (r *UserRepository) DeleteAccount(userID uint) error {
	var user models.User
	if err := r.DB.First(&user, userID).Error; err != nil {
		return err
	}

	// 1. Delete user device tokens
	r.DB.Where("user_id = ? OR mobile = ?", user.ID, user.Mobile).Delete(&models.UserDevice{})

	// 2. Delete OTP verifications associated with email/mobile
	if user.Email != "" || user.Mobile != "" {
		r.DB.Where("email = ? OR mobile = ?", user.Email, user.Mobile).Delete(&models.OTPVerification{})
	}

	// 3. Delete pending user registration records if any
	if user.Email != "" || user.Mobile != "" {
		r.DB.Where("email = ? OR mobile = ?", user.Email, user.Mobile).Delete(&models.PendingUser{})
	}

	// 4. Delete user profile & credentials completely (unscoped hard delete)
	if err := r.DB.Unscoped().Delete(&user).Error; err != nil {
		return err
	}
	r.invalidateMobileCache(user.Mobile)
	return nil
}

func (r *UserRepository) UpdateProfileImageKey(userID uint, key string) error {
	return r.DB.Model(&models.User{}).Where("id = ?", userID).Update("profile_image_key", key).Error
}
