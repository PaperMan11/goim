package msgprocessor

import (
	"slices"
	"strings"

	"github.com/PaperMan11/goim/pkg/protocol/constant"
	"github.com/PaperMan11/goim/pkg/protocol/sdkws"
	"google.golang.org/protobuf/proto"
)

// ========== 会话 ID 前缀约定 ==========
// 单聊/通知会话由参与双方 userID 字典序拼接，避免同一对用户产生两个会话 ID。
// 群聊会话直接用 groupID，读写扩散加区分前缀。
//
// 前缀   场景
// si_    单聊（Single, Individual）
// g_     写扩散群聊（WriteGroup）
// sg_    读扩散群聊（ReadGroup, SingleGroup 取单成员收件箱）
// sn_    通知会话（NotificationChatType 系统通知），消息推送归入 NotificationMsgs
// n_     历史遗留的通知视角前缀；仅用于通知会话/通知语义判定，
//        不再作为推送信封 key 或落库 key
//
// 注意：通知"消息"不等于通知"会话"。si_/sg_ 会话里的 tips（1204/1205、typing、
// 已读回执等）仍属于该聊天会话，推送时与普通消息一起放进 PushMessages.Msgs。

const (
	prefixSingleChat   = "si_"
	prefixWriteGroup   = "g_"
	prefixReadGroup    = "sg_"
	prefixNotification = "sn_"
	prefixNotifyView   = "n_"
)

// conversationTarget 指定"这次要哪种会话视角"
type conversationTarget int

const (
	targetChat conversationTarget = iota
	targetNotify
)

// isSortedSingleIDPrefix 单聊类前缀需要 id1、id2 字典序排列
var isSortedSingleIDPrefix = map[string]bool{
	prefixSingleChat:   true,
	prefixNotification: true,
	prefixNotifyView:   true,
}

func buildConversation(prefix string, ids ...string) string {
	if n := len(ids); n < 1 || n > 2 {
		return ""
	}
	if isSortedSingleIDPrefix[prefix] {
		arr := []string{ids[0], ids[1]}
		slices.Sort(arr)
		return prefix + strings.Join(arr, "_")
	}
	return prefix + ids[0]
}

// prefixBySessionType 直接返回该 SessionType 对应的"聊天视角"前缀。
func prefixBySessionType(sessionType int) string {
	switch sessionType {
	case constant.SingleChatType:
		return prefixSingleChat
	case constant.WriteGroupChatType:
		return prefixWriteGroup
	case constant.ReadGroupChatType:
		return prefixReadGroup
	case constant.NotificationChatType:
		return prefixNotification
	}
	return ""
}

// chatConvByMsg 返回消息的聊天视角会话 ID（忽略 Options）。
func chatConvByMsg(msg *sdkws.MsgData) string {
	prefix := prefixBySessionType(int(msg.SessionType))
	if prefix == "" {
		return ""
	}
	switch int(msg.SessionType) {
	case constant.SingleChatType:
		return buildConversation(prefix, msg.SendID, msg.RecvID)
	case constant.WriteGroupChatType, constant.ReadGroupChatType:
		return buildConversation(prefix, msg.GroupID)
	case constant.NotificationChatType:
		// 每用户一个通知收件箱：sn_<recvID>，所有发给他的系统通知（加群申请、退群自通知、
		// 踢人自通知、好友申请/审批等）都落这里，与聊天会话彻底隔离。
		return prefixNotification + msg.RecvID
	}
	return ""
}

// notifyConvByMsg 返回消息的通知视角会话 ID（忽略 Options）。
// 所有 SessionType 的通知视角都统一落到 n_ 前缀。
func notifyConvByMsg(msg *sdkws.MsgData) string {
	switch int(msg.SessionType) {
	case constant.SingleChatType, constant.NotificationChatType:
		return buildConversation(prefixNotifyView, msg.SendID, msg.RecvID)
	case constant.WriteGroupChatType, constant.ReadGroupChatType:
		return buildConversation(prefixNotifyView, msg.GroupID)
	}
	return ""
}

// buildConversationBySessionType 根据 SessionType 和目标 ids 生成会话 ID。
// 走"聊天视角"——与 GetChatConversationIDByMsg 输出一致，只是不传 msg。
func buildConversationBySessionType(sessionType int, ids ...string) string {
	prefix := prefixBySessionType(sessionType)
	if prefix == "" {
		return ""
	}
	return buildConversation(prefix, ids...)
}

// ========== 对外 API ==========

// GetNotificationConversationIDByMsg 返回消息的通知会话 ID：
// 忽略 Options，强制 n_ 前缀。用于 NotificationChatType 等系统通知的落点。
func GetNotificationConversationIDByMsg(msg *sdkws.MsgData) string {
	return notifyConvByMsg(msg)
}

// GetChatConversationIDByMsg 返回消息的聊天视角会话 ID：
// 不关心 Options，强制聊天前缀（si_/g_/sg_/sn_）。
// 用于推送目标定位、消息落库时确定"这条消息属于哪个聊天会话"。
func GetChatConversationIDByMsg(msg *sdkws.MsgData) string {
	return chatConvByMsg(msg)
}

// GetConversationIDByMsg 根据消息 Options 决定会话视角：
// Options.IsNotNotification=false 视为通知视角（走 n_），否则走聊天视角。
// 仅用于通知语义相关的判断/展示，禁止用于推送信封 key 或消息落库：
// 落库、推送、拉取必须统一使用 GetChatConversationIDByMsg，否则会出现
// "落库在 si_、推送信封却是 n_" 的会话错位。
func GetConversationIDByMsg(msg *sdkws.MsgData) string {
	if !Options(msg.Options).IsNotNotification() {
		return notifyConvByMsg(msg)
	}
	return chatConvByMsg(msg)
}

// GetConversationIDBySessionType 从 SessionType + ids 生成聊天视角会话 ID。
// 是 GetChatConversationIDByMsg 的"无 msg 版本"，外部需显式传入 ids。
// 单聊需传 (sendID, recvID)，群聊传 (groupID)。
func GetConversationIDBySessionType(sessionType int, ids ...string) string {
	return buildConversationBySessionType(sessionType, ids...)
}

// IsGroupConversationID 判断会话 ID 是否为群聊（g_ / sg_ 前缀）。
func IsGroupConversationID(conversationID string) bool {
	return strings.HasPrefix(conversationID, prefixWriteGroup) ||
		strings.HasPrefix(conversationID, prefixReadGroup)
}

// IsNotification 判断会话 ID 是否为"通知会话"：sn_（NotificationChatType 系统通知会话）
// 或历史遗留的 n_ 通知视角。
// 注意：这与"消息是不是通知类型"无关——单聊/群聊会话里同样可以有通知类消息（tips、
// typing、已读回执），这些消息属于聊天会话，推送时应与普通消息一起放进 msgs。
func IsNotification(conversationID string) bool {
	return strings.HasPrefix(conversationID, prefixNotification) ||
		strings.HasPrefix(conversationID, prefixNotifyView)
}

// IsNotificationByMsg 根据消息 Options 判断"这条消息在当前上下文里是不是通知视角"。
func IsNotificationByMsg(msg *sdkws.MsgData) bool {
	return !Options(msg.Options).IsNotNotification()
}

// ========== 协议辅助 ==========

type MsgBySeq []*sdkws.MsgData

func (s MsgBySeq) Len() int           { return len(s) }
func (s MsgBySeq) Less(i, j int) bool { return s[i].Seq < s[j].Seq }
func (s MsgBySeq) Swap(i, j int)      { s[i], s[j] = s[j], s[i] }

func Pb2String(pb proto.Message) (string, error) {
	s, err := proto.Marshal(pb)
	if err != nil {
		return "", err
	}
	return string(s), nil
}

func String2Pb(s string, pb proto.Message) error {
	return proto.Unmarshal([]byte(s), pb)
}
