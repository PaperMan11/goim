package authservice

import (
	"fmt"

	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
)

const (
	UserTokensKey = sredis.KeyPrefix + "user_tokens:"
)

func GetUserTokensKey(userID string, platformID int32) string {
	return fmt.Sprintf("%s%s:%d", UserTokensKey, userID, platformID)
}
