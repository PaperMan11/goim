package friend

import (
	"fmt"

	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
)

const (
	KeyFriendInfo   = sredis.KeyPrefix + "mongo:friend:info:%s:%s"
	KeyBlackInfo    = sredis.KeyPrefix + "mongo:friend:black:%s:%s"
	KeyFriendExists = sredis.KeyPrefix + "mongo:friend:exists:%s:%s"
)

func GetFriendInfoKey(ownerUserID, friendUserID string) string {
	return fmt.Sprintf(KeyFriendInfo, ownerUserID, friendUserID)
}

func GetBlackInfoKey(ownerUserID, blackUserID string) string {
	return fmt.Sprintf(KeyBlackInfo, ownerUserID, blackUserID)
}

func GetFriendExistsKey(userA, userB string) string {
	return fmt.Sprintf(KeyFriendExists, userA, userB)
}

const (
	friendDefaultExpireSeconds = 5 * 60
	friendNilExpireSeconds     = 60

	ttlJitterRatioPct = 10
)

var (
	sfKeyPrefixFriend       = "uf:fr:"
	sfKeyPrefixBlack        = "uf:bk:"
	sfKeyPrefixFriendBatch  = "uf:fb:"
	sfKeyPrefixBlackBatch   = "uf:bb:"
	sfKeyPrefixFriendExists = "uf:fe:"
)
