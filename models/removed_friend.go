package models

import "time"

// RemovedFriend tracks settled contacts that a specific user (UserMobile) chose
// to hide from their active dashboard/friends list. Removals are strictly
// one-directional so the peer (FriendMobile) still sees the relationship and
// transaction history stays intact for both parties.
type RemovedFriend struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	UserMobile   string    `gorm:"size:20;not null;uniqueIndex:idx_user_removed_friend" json:"user_mobile"`
	FriendMobile string    `gorm:"size:20;not null;uniqueIndex:idx_user_removed_friend" json:"friend_mobile"`
	RemovedAt    time.Time `gorm:"not null" json:"removed_at"`
}
