package allocator

import (
	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
)

const (
	MessageSeqPrefix = sredis.KeyPrefix + "msg:seq:"
)

func GetMessageSeqKey(conversationID string) string {
	return MessageSeqPrefix + conversationID
}