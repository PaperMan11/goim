package conversationservice

import (
	"fmt"

	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
)

const (
	UserConversationKey          = sredis.KeyPrefix + "user:%s:conversation:%s"
	UserConversationIDsKey       = sredis.KeyPrefix + "user:%s:conversationIDs"
	RecvMsgNotNotifyUserIDsKey   = sredis.KeyPrefix + "conversation:%s:notNotifyUserIDs"
	UserPinnedConversationIDsKey = sredis.KeyPrefix + "user:%s:conversation:pinnedIDs"
)

func GetUserConversationKey(userID string, conversationID string) string {
	return fmt.Sprintf(UserConversationKey, userID, conversationID)
}

func GetUserConversationIDsKey(userID string) string {
	return fmt.Sprintf(UserConversationIDsKey, userID)
}

func GetRecvMsgNotNotifyUserIDsKey(conversationID string) string {
	return fmt.Sprintf(RecvMsgNotNotifyUserIDsKey, conversationID)
}

func GetUserPinnedConversationIDsKey(userID string) string {
	return fmt.Sprintf(UserPinnedConversationIDsKey, userID)
}
