package sequser

import (
	"fmt"

	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
)

const (
	KeySeqUser = sredis.KeyPrefix + "mongo:sequser:%s:%s"
)

func GetSeqUserKey(userID string, conversationID string) string {
	return fmt.Sprintf(KeySeqUser, userID, conversationID)
}

const (
	userSeqDefaultExpireSeconds = 60 * 60
	userSeqNilExpireSeconds     = 30

	ttlJitterRatioPct = 10
)

var (
	sfKeyPrefixSeqUser      = "uq:su:"
	sfKeyPrefixSeqUserBatch = "uq:sb:"
)
