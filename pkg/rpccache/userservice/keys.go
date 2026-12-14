package userservice

import (
	"fmt"

	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
)

const (
	KeyIMAdmin     = sredis.KeyPrefix + "auth:im_admin:%s"
	KeyValidUser   = sredis.KeyPrefix + "auth:valid_user:%s"
	KeyUserInfo    = sredis.KeyPrefix + "auth:user_info:%s"
	KeyUserRecvOpt = sredis.KeyPrefix + "auth:user_recv_opt:%s"
)

func GetValidUserKey(userID string) string {
	return fmt.Sprintf(KeyValidUser, userID)
}

func GetIMAdminKey(userID string) string {
	return fmt.Sprintf(KeyIMAdmin, userID)
}

func GetUserInfoKey(userID string) string {
	return fmt.Sprintf(KeyUserInfo, userID)
}

func GetUserRecvOptKey(userID string) string {
	return fmt.Sprintf(KeyUserRecvOpt, userID)
}
