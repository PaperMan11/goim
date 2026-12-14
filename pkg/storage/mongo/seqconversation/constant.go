package seqconversation

import (
	"fmt"

	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
)

const (
	KeySeqConv = sredis.KeyPrefix + "mongo:seqconv:%s"
)

func GetSeqConvKey(convID string) string {
	return fmt.Sprintf(KeySeqConv, convID)
}

const (
	seqDefaultExpireSeconds = 60 * 60
	seqNilExpireSeconds     = 30

	ttlJitterRatioPct = 10
)

var (
	sfKeyPrefixSeqConv      = "uq:sc:"
	sfKeyPrefixSeqConvBatch = "uq:cb:"
)
