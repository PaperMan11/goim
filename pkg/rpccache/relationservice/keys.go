package relationservice

import (
	"fmt"

	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
)

const (
	FriendInfoKey   = sredis.KeyPrefix + "friend_info:%s"    // 好友信息缓存键
	FriendIDListKey = sredis.KeyPrefix + "friend_id_list:%s" // 好友ID列表缓存键
)

func GetFriendInfoKey(userID string) string {
	return fmt.Sprintf(FriendInfoKey, userID)
}

func GetFriendIDListKey(userID string) string {
	return fmt.Sprintf(FriendIDListKey, userID)
}
