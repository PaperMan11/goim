package conversation

import (
	"fmt"

	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
)

// 会话缓存 key 必须包含 owner_user_id：同一个 conversationID（si_/sg_）在每个成员
// 名下各有一份 owner 维度的记录，只用 conversationID 会让不同成员互相覆盖缓存，
// 导致 A 写入后 B 读到自己不存在的错误结果。
const (
	KeyConversationInfo   = sredis.KeyPrefix + "mongo:conversation:info:%s:%s"
	KeyConversationLatest = sredis.KeyPrefix + "mongo:conversation:latest:%s:%s"
)

func GetConversationInfoKey(ownerUserID, convID string) string {
	return fmt.Sprintf(KeyConversationInfo, ownerUserID, convID)
}

func GetConversationLatestKey(ownerUserID, convID string) string {
	return fmt.Sprintf(KeyConversationLatest, ownerUserID, convID)
}

const (
	conversationDefaultExpireSeconds = 5 * 60
	conversationNilExpireSeconds     = 60

	ttlJitterRatioPct = 10
)

var (
	sfKeyPrefixConvInfo   = "uf:cv:"
	sfKeyPrefixConvLatest = "uf:cl:"
	sfKeyPrefixBatchConv  = "uf:bc:"
)
