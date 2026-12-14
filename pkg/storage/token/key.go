package token

import (
	"github.com/PaperMan11/goim/pkg/protocol/constant"
	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
)

const (
	TokenPrefix      = sredis.KeyPrefix + "token:"
	UserTokensPrefix = sredis.KeyPrefix + "token:user:"
	PlatformSuffix   = ":platform:"

	TokenDeleteChannel = sredis.KeyPrefix + "token:delete"

	// cleanScanBatchSize 全局清理时 SCAN 的单批条数
	cleanScanBatchSize = 200
)

func GetTokenKey(token string) string {
	return TokenPrefix + token
}

func GetUserTokensKey(userID string) string {
	return UserTokensPrefix + userID + ":tokens"
}

func GetPlatformTokenKey(userID string, platformID int32) string {
	return UserTokensPrefix + userID + PlatformSuffix + constant.PlatformID2Name[int(platformID)] + ":tokens"
}
