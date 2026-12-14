package msg

import (
	"fmt"

	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
)

const (
	KeyMsgBySeq     = sredis.KeyPrefix + "mongo:msg:seq:%s:%d"
	KeyMsgInfoBySeq = sredis.KeyPrefix + "mongo:msg:info:%s:%d"
	KeyMsgLatest    = sredis.KeyPrefix + "mongo:msg:latest:%s"
	KeyMsgMaxSeq    = sredis.KeyPrefix + "mongo:msg:maxseq:%s"
	KeyMsgMinSeq    = sredis.KeyPrefix + "mongo:msg:minseq:%s"
)

func GetMsgBySeqKey(convID string, seq int64) string {
	return fmt.Sprintf(KeyMsgBySeq, convID, seq)
}

// GetMsgInfoBySeqKey 缓存含撤回/删除/已读状态的完整槽位，供引用消息回源与会话列表末条消息使用。
func GetMsgInfoBySeqKey(convID string, seq int64) string {
	return fmt.Sprintf(KeyMsgInfoBySeq, convID, seq)
}

func GetMsgLatestKey(convID string) string {
	return fmt.Sprintf(KeyMsgLatest, convID)
}

func GetMsgMaxSeqKey(convID string) string {
	return fmt.Sprintf(KeyMsgMaxSeq, convID)
}

func GetMsgMinSeqKey(convID string) string {
	return fmt.Sprintf(KeyMsgMinSeq, convID)
}

const (
	msgDefaultExpireSeconds = 10 * 60
	msgNilExpireSeconds     = 60

	ttlJitterRatioPct = 10

	// deleteDocChunkSize 按时间戳物理清理时单次 DeleteMany 的文档数上限，避免 $in 查询过大
	deleteDocChunkSize = 200
)

var (
	sfKeyPrefixMsgSeq    = "uq:ms:"
	sfKeyPrefixMsgLatest = "uq:ml:"
	sfKeyPrefixMsgMax    = "uq:mx:"
	sfKeyPrefixMsgMin    = "uq:mn:"
)
