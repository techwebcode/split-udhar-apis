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
	idCache     map[uint]cachedUserLookup
}

func NewUserRepository(db *gorm.DB) *UserRepository {
	return &UserRepository{
		DB:          db,
		mobileCache: make(map[string]cachedUserLookup),
		idCache:     make(map[uint]cachedUserLookup),
	}
}

func (r *UserRepository) invalidateIDCache(userID uint) {
	if r == nil || userID == 0 {
		return
	}
	r.cacheMu.Lock()
	if r.idCache != nil {
		delete(r.idCache, userID)
	}
	r.cacheMu.Unlock()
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
	norm := utils.NormalizeMobile(mobile)
	if norm == "" {
		return nil, nil
	}

	var users []models.User
	err := r.DB.Where("mobile = ?", norm).Limit(1).Find(&users).Error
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
					copied := *entry.user
					if norm := utils.NormalizeMobile(copied.Mobile); norm != "" {
						result[norm] = &copied
					}
					result[copied.Mobile] = &copied
					result[trimmed] = &copied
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

	canonicalTargets := make([]string, 0, len(uncachedMobiles))
	seenCanonical := make(map[string]struct{}, len(uncachedMobiles))
	for _, m := range uncachedMobiles {
		norm := utils.NormalizeMobile(m)
		if norm == "" {
			norm = strings.TrimSpace(m)
		}
		if norm != "" {
			if _, ok := seenCanonical[norm]; !ok {
				seenCanonical[norm] = struct{}{}
				canonicalTargets = append(canonicalTargets, norm)
			}
		}
	}
	if len(canonicalTargets) == 0 {
		return result, nil
	}

	fetchedByKey := make(map[string]*models.User, len(canonicalTargets))
	const batchSize = 500
	for start := 0; start < len(canonicalTargets); start += batchSize {
		end := start + batchSize
		if end > len(canonicalTargets) {
			end = len(canonicalTargets)
		}
		var users []models.User
		if err := r.DB.Select("id, mobile, full_name, profile_image_key").Where("mobile IN ?", canonicalTargets[start:end]).Find(&users).Error; err != nil {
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
		if u != nil {
			if _, exists := result[raw]; !exists {
				uCopy := *u
				result[raw] = &uCopy
			}
			cacheCopy := *u
			r.mobileCache[key] = cachedUserLookup{
				user:      &cacheCopy,
				expiresAt: expiry,
			}
		} else {
			r.mobileCache[key] = cachedUserLookup{
				user:      nil,
				expiresAt: expiry,
			}
		}
	}
	r.cacheMu.Unlock()

	return result, nil
}

func (r *UserRepository) Create(user *models.User) error {
	if user != nil {
		if norm := utils.NormalizeMobile(user.Mobile); norm != "" {
			user.Mobile = norm
		}
	}
	if err := r.DB.Create(user).Error; err != nil {
		return err
	}
	r.invalidateMobileCache(user.Mobile)
	r.invalidateIDCache(user.ID)
	return nil
}

func (r *UserRepository) GetByID(id uint) (*models.User, error) {
	if id == 0 {
		return nil, gorm.ErrRecordNotFound
	}

	now := time.Now()
	r.cacheMu.RLock()
	if r.idCache != nil {
		if entry, ok := r.idCache[id]; ok && now.Before(entry.expiresAt) && entry.user != nil {
			copied := *entry.user
			r.cacheMu.RUnlock()
			return &copied, nil
		}
	}
	r.cacheMu.RUnlock()

	var user models.User

	err := r.DB.First(&user, id).Error
	if err != nil {
		return nil, err
	}

	cachedCopy := user
	r.cacheMu.Lock()
	if r.idCache == nil {
		r.idCache = make(map[uint]cachedUserLookup)
	} else if len(r.idCache) > maxMobileLookupCacheEntries {
		pruneNow := time.Now()
		for k, v := range r.idCache {
			if !pruneNow.Before(v.expiresAt) {
				delete(r.idCache, k)
			}
		}
	}
	r.idCache[id] = cachedUserLookup{
		user:      &cachedCopy,
		expiresAt: time.Now().Add(mobileLookupCacheTTL),
	}
	r.cacheMu.Unlock()

	return &user, nil
}

func (r *UserRepository) Update(user *models.User) error {
	if user != nil {
		if norm := utils.NormalizeMobile(user.Mobile); norm != "" {
			user.Mobile = norm
		}
	}
	var oldMobile string
	if user != nil && user.ID != 0 {
		r.cacheMu.RLock()
		if r.idCache != nil {
			if entry, ok := r.idCache[user.ID]; ok && entry.user != nil {
				oldMobile = entry.user.Mobile
			}
		}
		r.cacheMu.RUnlock()
		if oldMobile == "" {
			var prev models.User
			if err := r.DB.Select("mobile").Where("id = ?", user.ID).First(&prev).Error; err == nil {
				oldMobile = prev.Mobile
			}
		}
	}
	if err := r.DB.Save(user).Error; err != nil {
		return err
	}
	r.invalidateMobileCache(oldMobile, user.Mobile)
	r.invalidateIDCache(user.ID)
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
	r.invalidateIDCache(user.ID)
	return nil
}

func (r *UserRepository) UpdateProfileImageKey(userID uint, key string) error {
	if err := r.DB.Model(&models.User{}).Where("id = ?", userID).Update("profile_image_key", key).Error; err != nil {
		return err
	}
	r.invalidateIDCache(userID)
	return nil
}
