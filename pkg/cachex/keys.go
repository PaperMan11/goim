package cachex

import (
	"fmt"

	"github.com/PaperMan11/goim/pkg/localcache"
	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
)

// Entity 表示缓存归属的业务实体，失效广播按实体分主题投递。
// 实体常量统一定义在 localcache 包中，避免 localcache 与 cachex 循环依赖。
type Entity = string

const (
	EntityUser         Entity = localcache.EntityUser
	EntityGroup        Entity = localcache.EntityGroup
	EntityRelation     Entity = localcache.EntityRelation
	EntityConversation Entity = localcache.EntityConversation
	EntityMsg          Entity = localcache.EntityMsg
)

// 方法名用于方法级开关与指标标签，格式为 "<业务域>.<方法名>"。
const (
	MethodUserAccountCheck            = "user.AccountCheck"
	MethodUserIsIMAdmin               = "user.IsIMAdmin"
	MethodUserGetUserInfo             = "user.GetUserInfo"
	MethodUserGetGlobalRecvMessageOpt = "user.GetGlobalRecvMessageOpt"

	MethodAuthGetExistingUserTokens = "auth.GetExistingUserTokens"

	MethodGroupGetGroupInfo           = "group.GetGroupInfo"
	MethodGroupGetGroupMemberFullInfo = "group.GetGroupMemberFullInfo"
	MethodGroupGetGroupMemberUserIDs  = "group.GetGroupMemberUserIDs"

	MethodRelationGetFriendIDs = "relation.GetFriendIDs"

	MethodConversationGetConversation            = "conversation.GetConversation"
	MethodConversationGetConversationIDs         = "conversation.GetConversationIDs"
	MethodConversationGetPinnedConversationIDs   = "conversation.GetPinnedConversationIDs"
	MethodConversationGetRecvMsgNotNotifyUserIDs = "conversation.GetRecvMsgNotNotifyUserIDs"

	MethodMsgGetConversationMaxSeq = "msg.GetConversationMaxSeq"
	MethodMsgGetServerTime         = "msg.GetServerTime"
)

// 统一缓存键定义：所有 key 都带项目前缀，格式与历史版本保持一致，便于滚动发布期间新旧实例共享。
const (
	keyValidUser   = sredis.KeyPrefix + "auth:valid_user:%s"
	keyIMAdmin     = sredis.KeyPrefix + "auth:im_admin:%s"
	keyUserInfo    = sredis.KeyPrefix + "auth:user_info:%s"
	keyUserRecvOpt = sredis.KeyPrefix + "auth:user_recv_opt:%s"
	keyUserTokens  = sredis.KeyPrefix + "user_tokens:%s:%d"

	keyGroupInfo           = sredis.KeyPrefix + "group_info:%s"
	keyGroupMemberFullInfo = sredis.KeyPrefix + "group:%s:member:%s"
	keyGroupMemberIDs      = sredis.KeyPrefix + "group:%s:member_ids"

	keyFriendIDs = sredis.KeyPrefix + "friend_id_list:%s"

	keyUserConversation          = sredis.KeyPrefix + "user:%s:conversation:%s"
	keyUserConversationIDs       = sredis.KeyPrefix + "user:%s:conversationIDs"
	keyUserPinnedConversationIDs = sredis.KeyPrefix + "user:%s:conversation:pinnedIDs"
	keyRecvNotNotifyUserIDs      = sredis.KeyPrefix + "conversation:%s:notNotifyUserIDs"

	keyConversationMaxSeq = sredis.KeyPrefix + "msg:conv_max_seq:%s"
	keyServerTime         = sredis.KeyPrefix + "msg:server_time"
)

func ValidUserKey(userID string) string {
	return fmt.Sprintf(keyValidUser, userID)
}

func IMAdminKey(userID string) string {
	return fmt.Sprintf(keyIMAdmin, userID)
}

func UserInfoKey(userID string) string {
	return fmt.Sprintf(keyUserInfo, userID)
}

func UserRecvOptKey(userID string) string {
	return fmt.Sprintf(keyUserRecvOpt, userID)
}

func UserTokensKey(userID string, platformID int32) string {
	return fmt.Sprintf(keyUserTokens, userID, platformID)
}

func GroupInfoKey(groupID string) string {
	return fmt.Sprintf(keyGroupInfo, groupID)
}

func GroupMemberKey(groupID, userID string) string {
	return fmt.Sprintf(keyGroupMemberFullInfo, groupID, userID)
}

func GroupMemberIDsKey(groupID string) string {
	return fmt.Sprintf(keyGroupMemberIDs, groupID)
}

func FriendIDsKey(userID string) string {
	return fmt.Sprintf(keyFriendIDs, userID)
}

func UserConversationKey(userID, conversationID string) string {
	return fmt.Sprintf(keyUserConversation, userID, conversationID)
}

func UserConversationIDsKey(userID string) string {
	return fmt.Sprintf(keyUserConversationIDs, userID)
}

func UserPinnedConversationIDsKey(userID string) string {
	return fmt.Sprintf(keyUserPinnedConversationIDs, userID)
}

func RecvNotNotifyUserIDsKey(conversationID string) string {
	return fmt.Sprintf(keyRecvNotNotifyUserIDs, conversationID)
}

func ConversationMaxSeqKey(conversationID string) string {
	return fmt.Sprintf(keyConversationMaxSeq, conversationID)
}

func ServerTimeKey() string {
	return keyServerTime
}
