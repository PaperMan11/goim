package logic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/PaperMan11/goim/pkg/apiresp/errx"
	"github.com/PaperMan11/goim/pkg/mcontext"
	"github.com/PaperMan11/goim/pkg/mconvert"
	"github.com/PaperMan11/goim/pkg/msgcontent"
	"github.com/PaperMan11/goim/pkg/msgprocessor"
	"github.com/PaperMan11/goim/pkg/protocol/constant"
	"github.com/PaperMan11/goim/pkg/protocol/conversation"
	pbconv "github.com/PaperMan11/goim/pkg/protocol/conversation"
	"github.com/PaperMan11/goim/pkg/protocol/group"
	pbgroup "github.com/PaperMan11/goim/pkg/protocol/group"
	pbmsg "github.com/PaperMan11/goim/pkg/protocol/msg"
	pbrelation "github.com/PaperMan11/goim/pkg/protocol/relation"
	"github.com/PaperMan11/goim/pkg/protocol/sdkws"
	pbuser "github.com/PaperMan11/goim/pkg/protocol/user"
	"github.com/PaperMan11/goim/pkg/storage/model"
	msgModel "github.com/PaperMan11/goim/pkg/storage/mongo/msg"
	seqUserModel "github.com/PaperMan11/goim/pkg/storage/mongo/sequser"
	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
	"github.com/PaperMan11/goim/pkg/utils/convert"
	"github.com/PaperMan11/goim/pkg/utils/timex"
	"google.golang.org/protobuf/proto"
)

// sendMsgStatusKey 发送消息状态缓存 key（统一带项目前缀）。
const sendMsgStatusKey = sredis.KeyPrefix + "send_msg_status:%s"

// 处理消息选项
func (l *Logic) processMsgOptions(msgData *sdkws.MsgData) {
	msgData.ServerMsgID = generateServerMsgID()
	// 能进入发送流程的消息视为发送成功：状态由服务端统一置为 2，
	// 避免沿用客户端传入的 1（发送中）/3（发送失败）/4（已删除）/5（已过滤）等本地瞬时状态，
	// 也防止客户端传入 status>=4 后落库，导致消息被 FindLatestMsg 的 status<4 条件过滤掉。
	msgData.Status = constant.MsgStatusSendSuccess
	if msgData.SendTime == 0 {
		msgData.SendTime = timex.UnixMilli()
	}
	if msgData.ContentType >= constant.NotificationBegin && msgData.ContentType <= constant.NotificationEnd {
		msgprocessor.SetOrSwitchOption(msgData.Options, constant.IsNotNotification, false)
	}
	switch msgData.ContentType {
	case constant.Text, constant.Picture, constant.Voice, constant.Video,
		constant.File, constant.AtText, constant.Merger, constant.Card,
		constant.Location, constant.Custom, constant.Quote, constant.AdvancedText, constant.MarkdownText:
	case constant.Revoke:
		msgprocessor.SetOrSwitchOption(msgData.Options, constant.IsUnreadCount, true)
		msgprocessor.SetOrSwitchOption(msgData.Options, constant.IsOfflinePush, false)
	case constant.HasReadReceipt:
		msgprocessor.SetOrSwitchOption(msgData.Options, constant.IsConversationUpdate, false)
		msgprocessor.SetOrSwitchOption(msgData.Options, constant.IsSenderConversationUpdate, false)
		msgprocessor.SetOrSwitchOption(msgData.Options, constant.IsUnreadCount, true)
		msgprocessor.SetOrSwitchOption(msgData.Options, constant.IsOfflinePush, false)
	case constant.Typing:
		msgprocessor.SetOrSwitchOption(msgData.Options, constant.IsConversationUpdate, false)
		msgprocessor.SetOrSwitchOption(msgData.Options, constant.IsSenderConversationUpdate, false)
		msgprocessor.SetOrSwitchOption(msgData.Options, constant.IsUnreadCount, true)
		msgprocessor.SetOrSwitchOption(msgData.Options, constant.IsOfflinePush, false)
		msgprocessor.SetOrSwitchOption(msgData.Options, constant.IsHistory, false)
		msgprocessor.SetOrSwitchOption(msgData.Options, constant.IsPersistent, false)
		msgprocessor.SetOrSwitchOption(msgData.Options, constant.IsSenderSync, true)
	}
}

func (l *Logic) sendMsg(ctx context.Context, msgData *sdkws.MsgData) error {
	l.processMsgOptions(msgData)
	switch msgData.SessionType {
	case constant.SingleChatType:
		return l.sendSingleChatMsg(ctx, msgData)
	case constant.ReadGroupChatType:
		return l.sendReadGroupChatMsg(ctx, msgData)
	case constant.NotificationChatType:
		return l.sendNotificationMsg(ctx, msgData)
	}
	return fmt.Errorf("session type %d not supported", msgData.SessionType)
}

func (l *Logic) sendSingleChatMsg(ctx context.Context, msgData *sdkws.MsgData) error {
	if err := l.validateSendMsg(ctx, msgData); err != nil {
		return err
	}

	conversationID := msgprocessor.GetChatConversationIDByMsg(msgData)
	isAllowed, err := l.isRecvMsgAllowed(ctx, msgData.RecvID, conversationID, msgData)
	if err != nil {
		return err
	}
	if !isAllowed {
		return fmt.Errorf("user %s is not allowed to send message to user %s", msgData.SendID, msgData.RecvID)
	}

	return l.dispatchUserMsg(ctx, conversationID, msgData)
}

func (l *Logic) sendReadGroupChatMsg(ctx context.Context, msgData *sdkws.MsgData) error {
	if err := l.validateSendMsg(ctx, msgData); err != nil {
		return err
	}

	conversationID := msgprocessor.GetChatConversationIDByMsg(msgData)
	return l.dispatchUserMsg(ctx, conversationID, msgData)
}

// sendNotificationMsg 系统通知路由：与 sendSingleChatMsg / sendReadGroupChatMsg 同构，
// 可靠通知（ReliableNotificationMsg/NoMsg，IsHistory=true）走 commitUserMsgSync：分配 seq、
// 落库、推进游标，离线端可通过 PullMessageBySeqs 补齐；
// 不可靠通知（IsHistory=false，如好友申请、typing 信号）维持 transfer-only 旁路。
// 聊天会话由 chatConvByMsg 按 NotificationChatType → sn_<recvID>（每用户一个通知收件箱）。
func (l *Logic) sendNotificationMsg(ctx context.Context, msgData *sdkws.MsgData) error {
	conversationID := msgprocessor.GetChatConversationIDByMsg(msgData)
	return l.dispatchUserMsg(ctx, conversationID, msgData)
}

// dispatchUserMsg 用户消息路由：持久化消息（IsHistory）走同步提交路径，在 ack 返回前
// 完成 seq 分配、落库、会话创建与游标推进（G1~G4）；typing 等非持久化消息不占 seq、
// 不落库，维持原异步管道（D5）。
func (l *Logic) dispatchUserMsg(ctx context.Context, conversationID string, msgData *sdkws.MsgData) error {
	if !msgprocessor.Options(msgData.Options).IsHistory() {
		return l.pushToTransferTopic(ctx, conversationID, msgData)
	}
	return l.commitUserMsgSync(ctx, conversationID, msgData)
}

// pushToTransferTopic 非持久化用户消息（typing 等）维持原异步管道：
// 投递 msg-transfer-topic，由 msgtransfer 扇出推送。
func (l *Logic) pushToTransferTopic(ctx context.Context, conversationID string, msgData *sdkws.MsgData) error {
	msgDataBytes, err := proto.Marshal(msgData)
	if err != nil {
		return err
	}
	return l.svcCtx.MsgTransferProducer.PushWithKey(ctx, conversationID, string(msgDataBytes))
}

// commitUserMsgSync 同步提交（写通）：seq 幂等分配 → 落库（唯一索引冲突读回）→
// 建会话（首条，幂等）→ 游标推进 → sender ReadSeq → 落库成功后投递推送（携带 seq）。
// 任一持久化步骤失败都向发送方显式报错，发送方可携带原 clientMsgID 重发，幂等键保证不重复落库（G2）。
func (l *Logic) commitUserMsgSync(ctx context.Context, conversationID string, msgData *sdkws.MsgData) error {
	seq, err := l.svcCtx.SeqAllocator.Allocate(ctx, conversationID)
	if err != nil {
		l.Errorf("allocate seq failed, err: %v, conversationID: %s, clientMsgID: %s", err, conversationID, msgData.ClientMsgID)
		return errx.DatabaseError.WrapWithError(err)
	}
	msgData.Seq = seq

	if err := l.insertMsgIdempotent(ctx, conversationID, msgData); err != nil {
		return err
	}
	// 通知会话（sn_ 每用户收件箱 / n_ 通知视角）只承载状态变更，不写入用户会话列表，
	// 否则 GetConversationIDs 会把它带进客户端同步集，形成可见的"污染会话"。
	if !msgprocessor.IsNotification(conversationID) {
		if err := l.ensureConversationsForMsgs(ctx, conversationID, []*sdkws.MsgData{msgData}); err != nil {
			return err
		}
	}
	if err := l.advanceConversationCursor(ctx, conversationID, []*sdkws.MsgData{msgData}); err != nil {
		return errx.DatabaseError.WrapWithError(err)
	}
	l.Infof("commit user msg sync success, conversationID: %s, seq: %d, clientMsgID: %s", conversationID, msgData.Seq, msgData.ClientMsgID)

	// 推送在落库之后（G3）；投递失败时返回错误触发 SDK 携带原 clientMsgID 重发，
	// 幂等读回后仅重试推送，不会重复落库
	if err := l.pushToPushTopic(ctx, conversationID, msgData); err != nil {
		return errx.NetworkError.WrapWithError(err)
	}
	return nil
}

// insertMsgIdempotent 同步落库单条消息：命中幂等唯一索引（E11000）时按
// (conversationID, clientMsgID) 读回已有消息，复用其 seq 与 serverMsgID 按成功返回。
func (l *Logic) insertMsgIdempotent(ctx context.Context, conversationID string, msgData *sdkws.MsgData) error {
	err := l.svcCtx.MsgModel.Insert(ctx, conversationID, mconvert.PbToModelMsgData(msgData))
	if err == nil {
		return nil
	}
	if !msgModel.IsDuplicateKey(err) {
		l.Errorf("insert msg failed, err: %v, conversationID: %s, clientMsgID: %s", err, conversationID, msgData.ClientMsgID)
		return errx.DatabaseError.WrapWithError(err)
	}

	existing, findErr := l.svcCtx.MsgModel.FindByClientMsgID(ctx, conversationID, msgData.ClientMsgID)
	if findErr != nil {
		l.Errorf("find msg by client msg id after duplicate key failed, err: %v, conversationID: %s, clientMsgID: %s",
			findErr, conversationID, msgData.ClientMsgID)
		return errx.DatabaseError.WrapWithError(findErr)
	}
	l.Infof("msg already persisted, reuse existing seq, conversationID: %s, clientMsgID: %s, allocatedSeq: %d, existingSeq: %d",
		conversationID, msgData.ClientMsgID, msgData.Seq, existing.Seq)
	msgData.Seq = existing.Seq
	msgData.ServerMsgID = existing.ServerMsgID
	return nil
}

// pushToPushTopic 落库成功后把推送消息（携带已分配 seq）投递 push topic，
// im-push 消费后经网关下发 2001。按会话 key 投递，保证同会话推送顺序与 seq 一致。
func (l *Logic) pushToPushTopic(ctx context.Context, conversationID string, msgData *sdkws.MsgData) error {
	pbMsg, err := proto.Marshal(&pbmsg.PushMsgDataToMQ{
		ConversationID: conversationID,
		MsgData:        msgData,
	})
	if err != nil {
		return err
	}
	return l.svcCtx.MsgPushProducer.PushWithKey(ctx, conversationID, string(pbMsg))
}

// ensureConversationsForMsgs 首条消息（seq==1）触发会话创建；会话创建幂等，
// 同步路径失败重试（重发命中 seq==1 读回）时重复触发由下游兜底。
func (l *Logic) ensureConversationsForMsgs(ctx context.Context, conversationID string, msgs []*sdkws.MsgData) error {
	if len(msgs) == 0 || msgs[0].Seq != 1 {
		return nil
	}

	switch msgs[0].SessionType {
	case constant.SingleChatType, constant.NotificationChatType:
		_, err := l.svcCtx.ConvService.CreateSingleChatConversations(ctx, &conversation.CreateSingleChatConversationsReq{
			RecvID:           msgs[0].RecvID,
			SendID:           msgs[0].SendID,
			ConversationID:   conversationID,
			ConversationType: msgs[0].SessionType,
		})
		if err != nil {
			l.Errorf("create single chat conversations failed, err: %v, conversationID: %s", err, conversationID)
			return err
		}
	case constant.ReadGroupChatType:
		groupInfoResp, err := l.svcCtx.GroupService.GetGroupMemberUserIDs(ctx, &group.GetGroupMemberUserIDsReq{
			GroupID: msgs[0].GroupID,
		})
		if err != nil {
			l.Errorf("get group member user ids failed, err: %v, groupID: %s", err, msgs[0].GroupID)
			return err
		}
		memberUserIDs := groupInfoResp.GetUserIDs()
		_, err = l.svcCtx.ConvService.CreateGroupChatConversations(ctx, &conversation.CreateGroupChatConversationsReq{
			GroupID:        msgs[0].GroupID,
			UserIDs:        memberUserIDs,
			ConversationID: conversationID,
		})
		if err != nil {
			l.Errorf("create group chat conversations failed, err: %v, groupID: %s", err, msgs[0].GroupID)
			return err
		}
	default:
		return errors.New("unknown conversation session type")
	}
	return nil
}

// advanceConversationCursor 推进会话游标（$max 单调，乱序并发不会回退），
// 并把发送者对自己消息的已读水位推进到其在本批的最大 seq。
// maxSeq 推进失败返回错误：同步路径据此向发送方显式报错，保证 ack ⇒ 游标已推进；
// sender ReadSeq 失败仅影响发送者本地已读展示，记录日志不阻断。
func (l *Logic) advanceConversationCursor(ctx context.Context, conversationID string, msgs []*sdkws.MsgData) error {
	var maxSeq int64
	for _, msg := range msgs {
		if msg.Seq > maxSeq {
			maxSeq = msg.Seq
		}
	}
	if maxSeq <= 0 {
		return nil
	}

	if err := l.svcCtx.SeqConversationModel.SetConversationMaxSeq(ctx, conversationID, maxSeq); err != nil {
		l.Errorf("set conversation max seq failed, err: %v, conversationID: %s, maxSeq: %d", err, conversationID, maxSeq)
		return err
	}

	senderReadSeq := make(map[string]int64)
	for _, msg := range msgs {
		if msg.MsgFrom != constant.UserMsgType {
			continue
		}
		if msg.Seq > senderReadSeq[msg.SendID] {
			senderReadSeq[msg.SendID] = msg.Seq
		}
	}
	for senderID, readSeq := range senderReadSeq {
		if err := l.svcCtx.SeqUserModel.SetUserReadSeq(ctx, senderID, conversationID, readSeq); err != nil {
			l.Errorf("set sender read seq failed, err: %v, conversationID: %s, senderID: %s, readSeq: %d",
				err, conversationID, senderID, readSeq)
		}
	}
	return nil
}

// 验证消息是否符合可发送条件
func (l *Logic) validateSendMsg(ctx context.Context, msgData *sdkws.MsgData) error {
	if msgprocessor.IsNotificationByMsg(msgData) {
		// 通知消息直接放行
		return nil
	}

	switch msgData.SessionType {
	case constant.SingleChatType:
		senderUid, receiverUid := msgData.SendID, msgData.RecvID
		if !l.svcCtx.Config.SendMsgNeedRelationVerify {
			return nil
		}

		// 管理员直接放行
		isAdminResp, _ := l.svcCtx.UserService.IsIMAdmin(ctx, &pbuser.IsIMAdminReq{UserID: senderUid})
		if isAdminResp.GetIsIMAdmin() {
			return nil
		}

		isBlackResp, _ := l.svcCtx.RelationService.IsBlack(ctx, &pbrelation.IsBlackReq{
			UserID1: senderUid,
			UserID2: receiverUid,
		})
		if isBlackResp.GetInUser1Blacks() || isBlackResp.GetInUser2Blacks() {
			return errx.BlackByPeer.Wrap(fmt.Sprintf("user %s is black to user %s", senderUid, receiverUid))
		}
		isFriendResp, _ := l.svcCtx.RelationService.IsFriend(ctx, &pbrelation.IsFriendReq{
			UserID1: senderUid,
			UserID2: receiverUid,
		})
		if !isFriendResp.GetInUser1Friends() {
			return errx.NotPeersFriend.Wrap(fmt.Sprintf("user %s is not friend to user %s", senderUid, receiverUid))
		}

	case constant.ReadGroupChatType:
		groupInfoResp, _ := l.svcCtx.GroupService.GetGroupInfoCache(ctx, &pbgroup.GetGroupInfoCacheReq{GroupID: msgData.GroupID})
		groupInfo := groupInfoResp.GetGroupInfo()
		if groupInfo == nil {
			return errx.GroupNotFoundError
		}
		if groupInfo.Status == constant.GroupStatusDismissed && msgData.ContentType != constant.GroupDismissedNotification {
			return errx.GroupDismissedError
		}
		if groupInfo.Status == constant.SuperGroup {
			return nil
		}
		groupMemberCacheResp, _ := l.svcCtx.GroupService.GetGroupMemberCache(ctx, &pbgroup.GetGroupMemberCacheReq{
			GroupID:       msgData.GroupID,
			GroupMemberID: msgData.SendID,
		})
		memberInfo := groupMemberCacheResp.GetMember()
		if memberInfo == nil {
			return errx.NotInGroupYetError.Wrap(fmt.Sprintf("user %s is not member of group %s", msgData.SendID, msgData.GroupID))
		}
		if memberInfo.RoleLevel == constant.GroupOwner {
			return nil
		} else {
			if memberInfo.MuteEndTime >= timex.UnixMilli() {
				return errx.GroupMemberMutedError.Wrap(fmt.Sprintf("member %s is muted", memberInfo.UserID))
			}
			if groupInfo.Status == constant.GroupStatusMuted && memberInfo.RoleLevel < constant.GroupAdmin {
				return errx.GroupMutedError
			}
		}
	}
	return nil
}

// 判断接受者是否接收消息
func (l *Logic) isRecvMsgAllowed(ctx context.Context, userID, conversationID string, msg *sdkws.MsgData) (bool, error) {
	if msgprocessor.IsNotificationByMsg(msg) {
		return true, nil
	}
	recvOptResp, err := l.svcCtx.UserService.GetGlobalRecvMessageOpt(ctx, &pbuser.GetGlobalRecvMessageOptReq{UserID: userID})
	if err != nil {
		l.Errorf("get global recv message opt failed, userID: %s, err: %v", userID, err)
		return false, err
	}
	switch recvOptResp.GetGlobalRecvMsgOpt() {
	case constant.ReceiveMessage:
	case constant.NotReceiveMessage:
		return false, nil
	case constant.ReceiveNotNotifyMessage:
		if msg.Options == nil {
			msg.Options = make(map[string]bool, 10)
		}
		msgprocessor.SetOrSwitchOption(msg.Options, constant.IsOfflinePush, false)
		return true, nil
	}

	conversationResp, err := l.svcCtx.ConvService.GetConversation(ctx, &pbconv.GetConversationReq{
		ConversationID: conversationID,
		OwnerUserID:    userID,
	})
	if err != nil {
		status, ok := status.FromError(err)
		if ok && status.Code() == codes.NotFound {
			// 会话不存在 → 没有会话级 recvMsgOpt 覆盖
			// 全局已校验过（走到这里说明全局是 ReceiveMessage=0 默认值）
			// 直接放行，首次发消息后 msgtransfer 会自动建会话
			return true, nil
		}
		l.Errorf("get conversation failed, userID: %s, conversationID: %s, err: %v", userID, conversationID, err)
		return false, err
	}
	switch conversationResp.GetConversation().GetRecvMsgOpt() {
	case constant.ReceiveMessage:
	case constant.NotReceiveMessage:
		return false, nil
	case constant.ReceiveNotNotifyMessage:
		if msg.Options == nil {
			msg.Options = make(map[string]bool, 10)
		}
		msgprocessor.SetOrSwitchOption(msg.Options, constant.IsOfflinePush, false)
		return true, nil
	}

	return true, nil
}

func (l *Logic) SendMsg(ctx context.Context, req *pbmsg.SendMsgReq) (*pbmsg.SendMsgResp, error) {
	msgData := req.GetMsgData()
	if err := l.requireSelfOrAdmin(msgData.SendID); err != nil {
		l.Errorf("require self or admin failed, err: %v, senderID: %s, receiverID: %s, groupID: %s, sessionType: %d, contentType: %d",
			err, msgData.SendID, msgData.RecvID, msgData.GroupID, msgData.SessionType, msgData.ContentType)
		return nil, err
	}
	if err := l.sendMsg(ctx, msgData); err != nil {
		l.Errorf("send msg failed, err: %v, senderID: %s, receiverID: %s, groupID: %s, sessionType: %d",
			err, msgData.SendID, msgData.RecvID, msgData.GroupID, msgData.SessionType)
		return nil, err
	}

	// 同步提交路径下 msgData.Seq 已在 ack 前分配并落库；通知消息不占 seq，Seq 为 0
	// ConversationID 必须与 seq 分配、落库使用的会话一致（聊天视角），
	// 不能用按 Options 区分通知视角的 GetConversationIDByMsg，否则同响应内 seq 与会话对不上
	return &pbmsg.SendMsgResp{
		ServerMsgID:    msgData.ServerMsgID,
		ClientMsgID:    msgData.ClientMsgID,
		SendTime:       msgData.SendTime,
		Modify:         msgData,
		Seq:            msgData.Seq,
		ConversationID: msgprocessor.GetChatConversationIDByMsg(msgData),
	}, nil
}

func (l *Logic) SendSimpleMsg(ctx context.Context, req *pbmsg.SendSimpleMsgReq) (*pbmsg.SendSimpleMsgResp, error) {
	msgData := req.GetMsgData()
	if msgData == nil {
		return nil, errx.ArgsError.Wrap("msgData is nil")
	}

	userResp, err := l.svcCtx.UserService.GetDesignateUsers(ctx, &pbuser.GetDesignateUsersReq{UserIDs: []string{msgData.SendID}})
	if err != nil {
		return nil, err
	}
	users := userResp.GetUsersInfo()
	if len(users) == 0 {
		l.Errorf("user %s %s not found", msgData.SendID, msgData.SendID)
		return nil, err
	}
	user := users[0]
	msgData.SenderFaceURL = user.GetFaceURL()
	msgData.SenderNickname = user.GetNickname()
	resp, err := l.SendMsg(ctx, &pbmsg.SendMsgReq{MsgData: msgData})
	if err != nil {
		return nil, err
	}
	return &pbmsg.SendSimpleMsgResp{
		ServerMsgID:    resp.ServerMsgID,
		ClientMsgID:    resp.ClientMsgID,
		SendTime:       resp.SendTime,
		Modify:         resp.Modify,
		Seq:            resp.Seq,
		ConversationID: resp.ConversationID,
	}, nil
}

func (l *Logic) PullMessageBySeqs(ctx context.Context, req *sdkws.PullMessageBySeqsReq) (*sdkws.PullMessageBySeqsResp, error) {
	msgs := make(map[string]*sdkws.PullMsgs)
	notificationMsgs := make(map[string]*sdkws.PullMsgs)
	userID := req.UserID

	for _, seqRange := range req.SeqRanges {
		pullMsgs, isNotification, err := l.pullMessage(ctx, userID, seqRange.ConversationID, seqRange.Begin, seqRange.End, int(seqRange.Num), req.Order)
		if err != nil {
			return nil, err
		}
		if !isNotification {
			msgs[seqRange.ConversationID] = pullMsgs
		} else {
			notificationMsgs[seqRange.ConversationID] = pullMsgs
		}
	}

	return &sdkws.PullMessageBySeqsResp{
		Msgs:             msgs,
		NotificationMsgs: notificationMsgs,
	}, nil
}

func (l *Logic) pullMessage(ctx context.Context, userID string, conversationID string, seqStart, seqEnd int64, limit int, order sdkws.PullOrder) (pullMsg *sdkws.PullMsgs, isNotification bool, err error) {
	seqUser, err := l.svcCtx.SeqUserModel.GetUserSeq(ctx, userID, conversationID)
	if errors.Is(err, seqUserModel.ErrSeqUserNotFound) {
		seqUser = &model.SeqUser{
			UserID:         userID,
			ConversationID: conversationID,
			MinSeq:         0,
			MaxSeq:         0,
			ReadSeq:        0,
		}
	} else if err != nil {
		l.Errorf("get user seq failed, err: %v, userID: %s, conversationID: %s", err, userID, conversationID)
		return nil, false, err
	}
	seqConversation, err := l.svcCtx.SeqConversationModel.GetSeqConversation(ctx, conversationID)
	if err != nil {
		l.Errorf("get seq conversation failed, err: %v, conversationID: %s", err, conversationID)
		return nil, false, err
	}
	// 有效边界（未按本次请求区间裁剪）：用于判定本批之后是否真的没有更多数据。
	// 裁剪后的 min/max 必然包含于请求区间，若直接与请求端点比较会导致 IsEnd 恒真，
	// 客户端同步/翻页在第一批就认为"已拉完"（表现为每次登录只多拉 100 条）。
	effMinSeq := seqUserModel.EffectiveMinSeq(seqUser.MinSeq, seqConversation.MinSeq)
	effMaxSeq := seqUserModel.EffectiveMaxSeq(seqUser.MaxSeq, seqConversation.MaxSeq)
	minSeq := max(effMinSeq, seqStart)
	maxSeq := min(effMaxSeq, seqEnd)
	if minSeq > maxSeq {
		return &sdkws.PullMsgs{
			IsEnd:  true,
			EndSeq: minSeq,
			Msgs:   make([]*sdkws.MsgData, 0),
		}, msgprocessor.IsNotification(conversationID), nil
	}

	dbMsgs, err := l.svcCtx.MsgModel.FindByConversationID(ctx, conversationID, minSeq, maxSeq, limit, order == sdkws.PullOrder_PullOrderDesc)
	if err != nil {
		l.Errorf("find msg by conversation id failed, err: %v, conversationID: %s", err, conversationID)
		return nil, false, err
	}
	if len(dbMsgs) == 0 {
		return nil, false, nil
	}
	l.handleDeletedAndRevoked(userID, dbMsgs)
	l.handleQuote(ctx, conversationID, userID, dbMsgs)

	var (
		isEnd  bool
		endSeq int64
	)
	switch order {
	case sdkws.PullOrder_PullOrderAsc:
		isEnd = seqEnd >= effMaxSeq
		endSeq = seqConversation.MaxSeq
	case sdkws.PullOrder_PullOrderDesc:
		isEnd = seqStart <= effMinSeq
		endSeq = seqConversation.MinSeq
	}

	pullMsgs := &sdkws.PullMsgs{
		IsEnd:  isEnd,
		EndSeq: endSeq,
	}
	for _, dbMsg := range dbMsgs {
		sdkMsg := mconvert.ModelToPbMsgData(dbMsg.Msg)
		pullMsgs.Msgs = append(pullMsgs.Msgs, sdkMsg)
	}

	return pullMsgs, msgprocessor.IsNotification(conversationID), nil
}

func (l *Logic) handleDeletedAndRevoked(userID string, msgs []*model.MsgInfoModel) {
	for _, msg := range msgs {
		if msg == nil || msg.Msg == nil {
			continue
		}
		msg.Msg.IsRead = msg.IsRead
		if msg.Deleted || slices.Contains(msg.DelList, userID) {
			msg.Msg.Content = ""
			msg.Msg.Status = constant.MsgStatusHasDeleted
			continue
		}
		if msg.Revoke != nil {
			msg.Msg.ContentType = constant.Revoke
			msg.Msg.Status = constant.MsgStatusHasDeleted
			content, err := buildRevokeNotificationContent(msg)
			if err != nil {
				l.Errorf("marshal revoke notification failed, err: %v, seq: %d", err, msg.Msg.Seq)
				continue
			}
			msg.Msg.Content = content
		}
	}
}

// buildRevokeNotificationContent 把撤回信息组装为 2101 通知内容（NotificationElem.detail）。
// 拉取历史与会话摘要共用同一结构，客户端只需一套解析逻辑。
func buildRevokeNotificationContent(msg *model.MsgInfoModel) (string, error) {
	revokeContent := &sdkws.MessageRevokedContent{
		RevokerID:                   msg.Revoke.UserID,
		RevokerRole:                 msg.Revoke.Role,
		ClientMsgID:                 msg.Msg.ClientMsgID,
		RevokerNickname:             msg.Revoke.Nickname,
		RevokeTime:                  msg.Revoke.Time,
		SourceMessageSendTime:       msg.Msg.SendTime,
		SourceMessageSendID:         msg.Msg.SendID,
		SourceMessageSenderNickname: msg.Msg.SenderNickname,
		SessionType:                 msg.Msg.SessionType,
		Seq:                         msg.Msg.Seq,
		Ex:                          msg.Msg.Ex,
	}
	detail, err := json.Marshal(revokeContent)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(&sdkws.NotificationElem{Detail: string(detail)})
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// handleQuote 处理引用消息：若被引用消息已被撤回，把引用体改写为撤回通知，
// 使客户端展示"原消息已撤回"而非原始内容。cache 在批量消息间复用回源结果，避免同一 seq 重复回源。
func (l *Logic) handleQuote(ctx context.Context, conversationID, userID string, msgs []*model.MsgInfoModel) {
	quoteCache := make(map[int64]*model.MsgInfoModel)
	for _, msg := range msgs {
		if msg == nil || msg.Msg == nil {
			continue
		}
		msg.Msg.IsRead = msg.IsRead
		if msg.Deleted || slices.Contains(msg.DelList, userID) {
			msg.Msg.Content = ""
			msg.Msg.Status = constant.MsgStatusHasDeleted
		}
		if msg.Msg.ContentType != constant.Quote || msg.Msg.Content == "" {
			continue
		}

		quote, err := msgcontent.ParseQuote(msg.Msg.Content)
		if err != nil {
			l.Errorf("handleQuote ParseQuote failed, err=%v, conversationID=%s", err, conversationID)
			continue
		}
		if quote.QuoteMessage == nil {
			continue
		}

		// 兼容部分客户端把空对象 {} 以 base64("e30=") 编码
		if quote.FixQuoteEmptyObjectEncoding() {
			if fixed, err := quote.Marshal(); err == nil {
				msg.Msg.Content = fixed
			}
		}

		// 无 seq 且已是撤回通知：无法回源，跳过
		if quote.QuoteMessage.Seq <= 0 {
			continue
		}

		// 回源取被引用消息（带 Revoke）：撤回信息独立存于 MsgInfoModel.Revoke，
		// 正常路径下消息本体不保证已被改写，故以 Revoke 是否存在为准
		quoted, ok := quoteCache[quote.QuoteMessage.Seq]
		if !ok {
			info, ferr := l.svcCtx.MsgModel.FindInfoBySeq(ctx, conversationID, quote.QuoteMessage.Seq)
			if ferr != nil && !errors.Is(ferr, msgModel.ErrMsgNotFound) {
				l.Errorf("handleQuote FindInfoBySeq failed, err=%v, conversationID=%s, seq=%d",
					ferr, conversationID, quote.QuoteMessage.Seq)
				continue
			}
			quoted = info
			quoteCache[quote.QuoteMessage.Seq] = quoted // nil 也缓存，避免重复回源
		}

		// 被引用消息未撤回：不改写（查不到时保持原样，不误标为撤回）
		if quoted == nil || quoted.Msg == nil || quoted.Revoke == nil {
			continue
		}

		revokeContent, cerr := buildRevokeNotificationContent(quoted)
		if cerr != nil {
			l.Errorf("handleQuote build revoke content failed, err=%v, conversationID=%s, seq=%d",
				cerr, conversationID, quote.QuoteMessage.Seq)
			continue
		}
		rewritten, changed, merr := markQuoteRevokedContent(msg.Msg.Content, revokeContent)
		if merr != nil {
			l.Errorf("handleQuote rewrite quote failed, err=%v, conversationID=%s, seq=%d",
				merr, conversationID, quote.QuoteMessage.Seq)
			continue
		}
		if changed {
			msg.Msg.Content = rewritten
		}
	}
}

// markQuoteRevokedContent 就地改写引用体的 quoteMessage 为撤回形态（contentType=111 + 撤回通知内容）。
// 不用 msgcontent.QuoteContent 反序列化后重新 Marshal：该结构只声明协议字段，重排会丢掉客户端
// 扩展字段（senderNickname / elmType / text 等），导致引用预览丢失发送者昵称。
func markQuoteRevokedContent(content, revokeContent string) (string, bool, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &root); err != nil {
		return "", false, err
	}
	rawQuote, ok := root["quoteMessage"]
	if !ok {
		return "", false, nil
	}
	var quoteMessage map[string]json.RawMessage
	if err := json.Unmarshal(rawQuote, &quoteMessage); err != nil {
		return "", false, err
	}
	quotedType, err := json.Marshal(constant.Revoke)
	if err != nil {
		return "", false, err
	}
	quotedContent, err := json.Marshal(revokeContent)
	if err != nil {
		return "", false, err
	}
	quoteMessage["contentType"] = quotedType
	quoteMessage["content"] = quotedContent
	encodedQuote, err := json.Marshal(quoteMessage)
	if err != nil {
		return "", false, err
	}
	root["quoteMessage"] = encodedQuote
	encoded, err := json.Marshal(root)
	if err != nil {
		return "", false, err
	}
	return string(encoded), true, nil
}

func (l *Logic) GetSeqMessage(ctx context.Context, req *pbmsg.GetSeqMessageReq) (*pbmsg.GetSeqMessageResp, error) {
	msgs := make(map[string]*sdkws.PullMsgs)
	notificationMsgs := make(map[string]*sdkws.PullMsgs)

	for _, convSeqs := range req.Conversations {
		if len(convSeqs.Seqs) == 0 {
			continue
		}
		slices.Sort(convSeqs.Seqs)
		minSeq := convSeqs.Seqs[0]
		maxSeq := convSeqs.Seqs[len(convSeqs.Seqs)-1]
		limit := int(maxSeq - minSeq + 1)
		pullMsgs, isNotification, err := l.pullMessage(ctx, req.UserID, convSeqs.ConversationID, minSeq, maxSeq, limit, req.Order)
		if err != nil {
			continue
		}
		if !isNotification {
			msgs[convSeqs.ConversationID] = pullMsgs
		} else {
			notificationMsgs[convSeqs.ConversationID] = pullMsgs
		}
	}

	return &pbmsg.GetSeqMessageResp{
		Msgs:             msgs,
		NotificationMsgs: notificationMsgs,
	}, nil
}

func (l *Logic) GetMsgByConversationIDs(ctx context.Context, req *pbmsg.GetMsgByConversationIDsReq) (*pbmsg.GetMsgByConversationIDsResp, error) {
	msgDatas := make(map[string]*sdkws.MsgData)

	for _, convID := range req.ConversationIDs {
		maxSeq := req.MaxSeqs[convID]
		if maxSeq == 0 {
			dbMsg, err := l.svcCtx.MsgModel.FindLatestMsg(ctx, convID)
			if err != nil {
				l.Errorf("find latest msg failed, err: %v, conversationID: %s", err, convID)
				continue
			}

			if dbMsg != nil {
				sdkMsg := mconvert.ModelToPbMsgData(dbMsg)
				msgDatas[convID] = sdkMsg
			}
		} else {
			dbMsg, err := l.svcCtx.MsgModel.FindInfoBySeq(ctx, convID, maxSeq)
			if err != nil {
				l.Errorf("find msg by seq failed, err: %v, conversationID: %s, seq: %d", err, convID, maxSeq)
				continue
			}
			if dbMsg != nil {
				sdkMsg := mconvert.ModelToPbMsgData(dbMsg.Msg)
				switch {
				case dbMsg.Deleted:
					sdkMsg.Content = ""
					sdkMsg.Status = constant.MsgStatusHasDeleted
				case dbMsg.Revoke != nil:
					// 末条消息被撤回时，摘要同步改写为撤回提示，避免会话列表继续展示原内容。
					sdkMsg.ContentType = constant.MsgRevokeNotification
					if content, err := buildRevokeNotificationContent(dbMsg); err != nil {
						l.Errorf("marshal revoke notification failed, err: %v, seq: %d", err, maxSeq)
					} else {
						sdkMsg.Content = content
					}
				}
				msgDatas[convID] = sdkMsg
			}
		}
	}

	return &pbmsg.GetMsgByConversationIDsResp{
		MsgDatas: msgDatas,
	}, nil
}

func (l *Logic) GetLastMessage(ctx context.Context, req *pbmsg.GetLastMessageReq) (*pbmsg.GetLastMessageResp, error) {
	msgDatas := make(map[string]*sdkws.MsgData)

	for _, convID := range req.ConversationIDs {
		dbMsg, err := l.svcCtx.MsgModel.FindLatestMsg(ctx, convID)
		if err != nil {
			l.Errorf("find latest msg failed, err: %v, conversationID: %s", err, convID)
			continue
		}
		if dbMsg != nil {
			sdkMsg := mconvert.ModelToPbMsgData(dbMsg)
			msgDatas[convID] = sdkMsg
		}
	}

	return &pbmsg.GetLastMessageResp{
		Msgs: msgDatas,
	}, nil
}

// revokeWindow 本人撤回自己消息的时间窗口（微信同款 2 分钟）。
// 管理员/群主代撤他人消息不受此限制，由 RevokeMsg 的角色校验单独把关。
const revokeWindow = 2 * time.Minute

// checkRevokeWindow 校验本人撤回时限；sendTime 缺失（历史数据）时不拦截。
func checkRevokeWindow(sendTime, now int64) error {
	if sendTime <= 0 || now-sendTime <= revokeWindow.Milliseconds() {
		return nil
	}
	return errx.MessageRevokeExpired.Wrap("only messages sent within 2 minutes can be revoked")
}

func (l *Logic) RevokeMsg(ctx context.Context, req *pbmsg.RevokeMsgReq) (*pbmsg.RevokeMsgResp, error) {
	if err := l.requireSelfOrAdmin(req.UserID); err != nil {
		l.Errorf("require self or admin failed, err: %v, userID: %s, conversationID: %s",
			err, req.UserID, req.ConversationID)
		return nil, err
	}

	designateUsers, err := l.svcCtx.UserService.GetDesignateUsers(ctx, &pbuser.GetDesignateUsersReq{
		UserIDs: []string{req.UserID},
	})
	if err != nil || len(designateUsers.GetUsersInfo()) == 0 {
		l.Errorf("get designate users failed, err: %v, userID: %s", err, req.UserID)
		return nil, err
	}
	userInfo := designateUsers.GetUsersInfo()[0]

	dbMsg, err := l.svcCtx.MsgModel.FindBySeq(ctx, req.ConversationID, req.Seq)
	if err != nil {
		l.Errorf("find msg by seq failed, err: %v, conversationID: %s, seq: %d", err, req.ConversationID, req.Seq)
		return nil, err
	}

	// 本人撤回自己的消息需在 2 分钟内；管理员/群主代撤他人消息豁免时限
	if req.UserID == dbMsg.SendID {
		if err := checkRevokeWindow(dbMsg.SendTime, timex.UnixMilli()); err != nil {
			l.Errorf("revoke window exceeded, err: %v, userID: %s, conversationID: %s, seq: %d, sendTime: %d",
				err, req.UserID, req.ConversationID, req.Seq, dbMsg.SendTime)
			return nil, err
		}
	}

	var role int32
	switch dbMsg.SessionType {
	case constant.SingleChatType:
		role = userInfo.AppMangerLevel
	case constant.ReadGroupChatType:
		opMember, err := l.svcCtx.GroupService.GetGroupMemberCache(ctx, &pbgroup.GetGroupMemberCacheReq{
			GroupID:       dbMsg.GroupID,
			GroupMemberID: userInfo.UserID,
		})
		if err != nil {
			l.Errorf("get group member cache failed, err: %v, groupID: %s, userID: %s", err, dbMsg.GroupID, userInfo.UserID)
			return nil, err
		}
		if req.UserID == dbMsg.SendID {
			role = opMember.GetMember().RoleLevel
		} else {
			senderMember, err := l.svcCtx.GroupService.GetGroupMemberCache(ctx, &pbgroup.GetGroupMemberCacheReq{
				GroupID:       dbMsg.GroupID,
				GroupMemberID: dbMsg.SendID,
			})
			if err != nil {
				l.Errorf("get group member cache failed, err: %v, groupID: %s, userID: %s", err, dbMsg.GroupID, dbMsg.SendID)
				return nil, err
			}
			switch opMember.GetMember().RoleLevel {
			case constant.GroupOwner:
				role = constant.GroupOwner
			case constant.GroupAdmin:
				if senderMember.GetMember().RoleLevel >= constant.GroupAdmin {
					return nil, errx.NoPermissionError.Wrap("only owner or admin can revoke msg")
				}
				role = constant.GroupAdmin
			default:
				return nil, errx.NoPermissionError.Wrap("only owner or admin can revoke msg")
			}
		}
	default:
		return nil, errx.InternalError.Wrap(fmt.Sprintf("session type %d not support", dbMsg.SessionType))
	}

	err = l.svcCtx.MsgModel.UpdateRevoke(ctx, req.ConversationID, req.Seq, &model.RevokeModel{
		Role:     role,
		UserID:   userInfo.UserID,
		Nickname: userInfo.Nickname,
		Time:     timex.UnixMilli(),
	})
	if err != nil {
		return nil, err
	}

	// notify user that msg is revoked
	l.sendRevokeNotification(ctx, userInfo.UserID, dbMsg, role, req.ConversationID, req.Seq)

	return &pbmsg.RevokeMsgResp{}, nil
}

func (l *Logic) MarkMsgsAsRead(ctx context.Context, req *pbmsg.MarkMsgsAsReadReq) (*pbmsg.MarkMsgsAsReadResp, error) {
	var maxReadSeq int64
	for _, seq := range req.Seqs {
		if seq > maxReadSeq {
			maxReadSeq = seq
		}
	}

	conv, err := l.svcCtx.ConvService.GetConversation(ctx, &pbconv.GetConversationReq{
		ConversationID: req.ConversationID,
		OwnerUserID:    req.UserID,
	})
	if err != nil {
		l.Errorf("get conversation failed, err: %v, conversationID: %s", err, req.ConversationID)
		return nil, err
	}
	conversation := conv.GetConversation()

	maxSeq, err := l.svcCtx.SeqConversationModel.GetConversationMaxSeq(ctx, req.ConversationID)
	if err != nil {
		l.Errorf("get conversation max seq failed, err: %v, conversationID: %s", err, req.ConversationID)
		return nil, err
	}
	if maxReadSeq > maxSeq {
		maxReadSeq = maxSeq
	}

	if maxReadSeq > 0 {
		err := l.svcCtx.SeqUserModel.SetUserReadSeq(ctx, req.UserID, req.ConversationID, maxReadSeq)
		if err != nil {
			l.Errorf("set user read seq failed, err: %v, userID: %s, conversationID: %s, readSeq: %d", err, req.UserID, req.ConversationID, maxReadSeq)
			return nil, err
		}

		if conversation.ConversationType == constant.SingleChatType && len(req.Seqs) > 0 {
			err = l.svcCtx.MsgModel.MarkReadBySeqs(ctx, req.UserID, req.ConversationID, req.Seqs)
			if err != nil {
				return nil, err
			}
		}
	}

	// notify user that msgs are read
	l.sendMarkAsReadNotification(ctx, req.UserID, conversation, req.Seqs, maxReadSeq)

	return &pbmsg.MarkMsgsAsReadResp{}, nil
}

func (l *Logic) MarkConversationAsRead(ctx context.Context, req *pbmsg.MarkConversationAsReadReq) (*pbmsg.MarkConversationAsReadResp, error) {
	maxReadSeq := req.HasReadSeq
	for _, seq := range req.Seqs {
		if seq > maxReadSeq {
			maxReadSeq = seq
		}
	}

	conv, err := l.svcCtx.ConvService.GetConversation(ctx, &pbconv.GetConversationReq{
		ConversationID: req.ConversationID,
		OwnerUserID:    req.UserID,
	})
	if err != nil {
		l.Errorf("get conversation failed, err: %v, conversationID: %s", err, req.ConversationID)
		return nil, err
	}
	conversation := conv.GetConversation()

	maxSeq, err := l.svcCtx.SeqConversationModel.GetConversationMaxSeq(ctx, req.ConversationID)
	if err != nil {
		l.Errorf("get conversation max seq failed, err: %v, conversationID: %s", err, req.ConversationID)
		return nil, err
	}
	if maxReadSeq > maxSeq {
		maxReadSeq = maxSeq
	}

	if maxReadSeq > 0 {
		err := l.svcCtx.SeqUserModel.SetUserReadSeq(ctx, req.UserID, req.ConversationID, maxReadSeq)
		if err != nil {
			return nil, err
		}

		if conversation.ConversationType == constant.SingleChatType && len(req.Seqs) > 0 {
			err = l.svcCtx.MsgModel.MarkReadBySeqs(ctx, req.UserID, req.ConversationID, req.Seqs)
			if err != nil {
				return nil, err
			}
		}
	}

	// notify user that msgs are read
	l.sendMarkAsReadNotification(ctx, req.UserID, conversation, req.Seqs, maxReadSeq)

	return &pbmsg.MarkConversationAsReadResp{}, nil
}

func (l *Logic) DeleteMsgs(ctx context.Context, req *pbmsg.DeleteMsgsReq) (*pbmsg.DeleteMsgsResp, error) {
	err := l.requireSelfOrAdmin(req.UserID)
	if err != nil {
		l.Errorf("require self or admin failed, err: %v, userID: %s, conversationID: %s",
			err, req.UserID, req.ConversationID)
		return nil, err
	}

	isSyncSelf := req.GetDeleteSyncOpt().GetIsSyncSelf()
	isSyncOther := req.GetDeleteSyncOpt().GetIsSyncOther()

	err = l.deleteMsgs(ctx, req.UserID, req.ConversationID, req.Seqs, isSyncOther, isSyncSelf)
	if err != nil {
		return nil, err
	}

	return &pbmsg.DeleteMsgsResp{}, nil
}

func (l *Logic) deleteMsgs(ctx context.Context, userID, conversationID string, seqs []int64, isSyncOther, isSyncSelf bool) (err error) {
	if isSyncOther {
		// 对所有人删除走槽位级逻辑删除（标记 deleted），不再物理 $unset：
		// 槽位与 seq 保持连续，也不会产生缺失 client_msg_id 的 null 索引键。
		err = l.svcCtx.MsgModel.MarkDeleteForAll(ctx, conversationID, seqs)
		if err != nil {
			l.Errorf("mark delete msg for all failed, err: %v, conversationID: %s, seqs: %v", err, conversationID, seqs)
			return err
		}

		convResp, _ := l.svcCtx.ConvService.GetConversation(ctx, &pbconv.GetConversationReq{
			ConversationID: conversationID,
			OwnerUserID:    userID,
		})
		conv := convResp.GetConversation()
		if conv != nil {
			// notify group members that msg is deleted
			l.sendDeleteMsgsNotification(ctx, userID, conversationID, seqs, conv)
		}
		if isSyncSelf {
			// notify user that msg is deleted
			l.sendDeleteMsgsSelfNotification(ctx, userID, conversationID, seqs)
		}
	} else {
		err = l.svcCtx.MsgModel.MarkDeleteBySeqs(ctx, userID, conversationID, seqs)
		if err != nil {
			l.Errorf("mark delete msg by seq failed, err: %v, userID: %s, conversationID: %s, seqs: %v", err, userID, conversationID, seqs)
			return err
		}
		if isSyncSelf {
			// notify user that msg is deleted
			l.sendDeleteMsgsSelfNotification(ctx, userID, conversationID, seqs)
		}
	}
	return nil
}

func (l *Logic) DeleteMsgPhysicalBySeq(ctx context.Context, req *pbmsg.DeleteMsgPhysicalBySeqReq) (*pbmsg.DeleteMsgPhysicalBySeqResp, error) {
	err := l.requireAdmin()
	if err != nil {
		return nil, err
	}
	err = l.svcCtx.MsgModel.DeleteBySeq(ctx, req.ConversationID, req.Seqs)
	if err != nil {
		l.Errorf("delete msg by seq failed, err: %v, conversationID: %s, seqs: %v", err, req.ConversationID, req.Seqs)
		return nil, err
	}

	return &pbmsg.DeleteMsgPhysicalBySeqResp{}, nil
}

func (l *Logic) DeleteMsgPhysical(ctx context.Context, req *pbmsg.DeleteMsgPhysicalReq) (*pbmsg.DeleteMsgPhysicalResp, error) {
	err := l.requireAdmin()
	if err != nil {
		return nil, err
	}
	if _, err = l.svcCtx.MsgModel.DeleteByTimestamp(ctx, req.ConversationIDs, req.Timestamp); err != nil {
		l.Errorf("delete msg by timestamp failed, err: %v, conversationIDs: %s, timestamp: %v", err, req.ConversationIDs, req.Timestamp)
		return nil, err
	}

	return &pbmsg.DeleteMsgPhysicalResp{}, nil
}

func (l *Logic) ClearConversationsMsg(ctx context.Context, req *pbmsg.ClearConversationsMsgReq) (*pbmsg.ClearConversationsMsgResp, error) {
	err := l.requireSelfOrAdmin(req.UserID)
	if err != nil {
		l.Errorf("require self or admin failed, err: %v, userID: %s, conversationIDs: %s",
			err, req.UserID, req.ConversationIDs)
		return nil, err
	}

	isSyncSelf := req.GetDeleteSyncOpt().GetIsSyncSelf()
	isSyncOther := req.GetDeleteSyncOpt().GetIsSyncOther()
	err = l.clearConversationsMsg(ctx, req.UserID, req.ConversationIDs, isSyncSelf, isSyncOther)
	if err != nil {
		return nil, err
	}

	return &pbmsg.ClearConversationsMsgResp{}, nil
}

func (l *Logic) UserClearAllMsg(ctx context.Context, req *pbmsg.UserClearAllMsgReq) (*pbmsg.UserClearAllMsgResp, error) {
	err := l.requireSelfOrAdmin(req.UserID)
	if err != nil {
		l.Errorf("require self or admin failed, err: %v, userID: %s", err, req.UserID)
		return nil, err
	}

	convsResp, err := l.svcCtx.ConvService.GetConversationIDs(ctx, &pbconv.GetConversationIDsReq{
		UserID: req.UserID,
	})
	if err != nil {
		l.Errorf("get conversation ids failed, err: %v, userID: %s", err, req.UserID)
		return nil, err
	}

	isSyncSelf := req.GetDeleteSyncOpt().GetIsSyncSelf()
	isSyncOther := req.GetDeleteSyncOpt().GetIsSyncOther()
	err = l.clearConversationsMsg(ctx, req.UserID, convsResp.GetConversationIDs(), isSyncSelf, isSyncOther)
	if err != nil {
		return nil, err
	}
	return &pbmsg.UserClearAllMsgResp{}, nil
}

func (l *Logic) clearConversationsMsg(ctx context.Context, userID string, conversationIDs []string, isSyncSelf, isSyncOther bool) error {
	convResp, err := l.svcCtx.ConvService.GetConversations(ctx, &pbconv.GetConversationsReq{
		ConversationIDs: conversationIDs,
		OwnerUserID:     userID,
	})
	if err != nil {
		l.Errorf("get conversations failed, err: %v, conversationIDs: %s, userID: %s", err, conversationIDs, userID)
		return err
	}
	convs := convResp.GetConversations()
	existingConvs := make([]string, 0, len(convs))
	for _, conv := range convs {
		existingConvs = append(existingConvs, conv.GetConversationID())
	}
	convSeqsMap, err := l.svcCtx.SeqConversationModel.BatchGetConversationSeqs(ctx, existingConvs)
	if err != nil {
		l.Errorf("batch get conversation seqs failed, err: %v, conversationIDs: %s", err, existingConvs)
		return err
	}

	if !isSyncOther {
		for _, convID := range existingConvs {
			convSeq := convSeqsMap[convID]
			if convSeq == nil {
				continue
			}
			err = l.svcCtx.SeqUserModel.SetUserMinSeq(ctx, userID, convID, convSeq.MaxSeq+1)
			if err != nil {
				l.Errorf("set user min seq failed, err: %v, userID: %s, conversationID: %s", err, userID, convID)
			}
		}
		if isSyncSelf {
			l.sendClearConversationsMsgNotification(ctx, userID, userID, existingConvs, constant.SingleChatType)
		}
	} else {
		for _, conv := range convs {
			convSeq := convSeqsMap[conv.GetConversationID()]
			if convSeq == nil {
				continue
			}
			err = l.svcCtx.SeqConversationModel.SetConversationMinSeq(ctx, conv.GetConversationID(), convSeq.MaxSeq+1)
			if err != nil {
				l.Errorf("set conversation min seq failed, err: %v, conversationID: %s", err, conv.GetConversationID())
				continue
			}

			// notify group members that conversation is cleared
			recvID := userID
			if conv.ConversationType == constant.SingleChatType || conv.ConversationType == constant.NotificationChatType {
				if userID == conv.OwnerUserID {
					recvID = conv.UserID
				} else {
					recvID = conv.OwnerUserID
				}
			} else {
				recvID = conv.GroupID
			}
			l.sendClearConversationsMsgNotification(ctx, userID, recvID, []string{conv.GetConversationID()}, conv.ConversationType)
		}
	}
	return nil
}

func (l *Logic) GetLastMessageSeqByTime(ctx context.Context, req *pbmsg.GetLastMessageSeqByTimeReq) (*pbmsg.GetLastMessageSeqByTimeResp, error) {
	lastSeq, err := l.svcCtx.MsgModel.GetLastMessageSeqByTimestamp(ctx, req.ConversationID, req.Time)
	if err != nil {
		l.Errorf("get last message seq by timestamp failed, err: %v, conversationID: %s, timestamp: %d", err, req.ConversationID, req.Time)
		return nil, err
	}
	return &pbmsg.GetLastMessageSeqByTimeResp{
		Seq: lastSeq,
	}, nil
}

func (l *Logic) SearchMessage(ctx context.Context, req *pbmsg.SearchMessageReq) (*pbmsg.SearchMessageResp, error) {
	searchReq := &model.SearchMessageReq{
		SendID:      req.SendID,
		SessionType: req.SessionType,
		ContentType: req.ContentType,
		SendTime:    req.SendTime,
		Pagination: model.Pagination{
			Page:     req.Pagination.PageNumber,
			PageSize: req.Pagination.ShowNumber,
		},
	}
	// 群消息的 recv_id 为空，群标识存在 group_id 字段；客户端搜索群消息时 recvID 传的是 groupID
	//（与返回的 ChatLog.RecvID=GroupID 行为对称），按会话类型路由到对应过滤字段。
	switch req.SessionType {
	case constant.WriteGroupChatType, constant.ReadGroupChatType:
		searchReq.GroupID = req.RecvID
	default:
		searchReq.RecvID = req.RecvID
	}
	msgs, err := l.svcCtx.MsgModel.SearchMessage(ctx, searchReq)
	if err != nil {
		l.Errorf("search message failed, err: %v, req: %v", err, req)
		return nil, err
	}

	var (
		chatLogs        []*pbmsg.SearchChatLog
		sendIDs         []string
		recvIDs         []string
		groupIDs        []string
		sendNicknameMap = make(map[string]string)
		recvNicknameMap = make(map[string]string)
		groupMap        = make(map[string]*sdkws.GroupInfo)
	)
	for _, msg := range msgs {
		if msg.Msg.SenderNickname == "" {
			sendIDs = append(sendIDs, msg.Msg.SendID)
		}
		switch msg.Msg.SessionType {
		case constant.SingleChatType, constant.NotificationChatType:
			recvIDs = append(recvIDs, msg.Msg.RecvID)
		case constant.WriteGroupChatType, constant.ReadGroupChatType:
			groupIDs = append(groupIDs, msg.Msg.GroupID)
		}
	}
	if len(sendIDs) > 0 {
		sendResp, err := l.svcCtx.UserService.GetDesignateUsers(ctx, &pbuser.GetDesignateUsersReq{UserIDs: sendIDs})
		if err != nil {
			l.Errorf("get designate users failed, err: %v, sendIDs: %s", err, sendIDs)
			return nil, err
		}
		for _, user := range sendResp.GetUsersInfo() {
			sendNicknameMap[user.GetUserID()] = user.GetNickname()
		}
	}
	if len(recvIDs) > 0 {
		recvResp, err := l.svcCtx.UserService.GetDesignateUsers(ctx, &pbuser.GetDesignateUsersReq{UserIDs: recvIDs})
		if err != nil {
			l.Errorf("get designate users failed, err: %v, recvIDs: %s", err, recvIDs)
			return nil, err
		}
		for _, user := range recvResp.GetUsersInfo() {
			recvNicknameMap[user.GetUserID()] = user.GetNickname()
		}
	}
	if len(groupIDs) > 0 {
		for _, groupID := range groupIDs {
			groupResp, err := l.svcCtx.GroupService.GetGroupInfoCache(ctx, &pbgroup.GetGroupInfoCacheReq{GroupID: groupID})
			if err != nil {
				l.Errorf("get group info cache failed, err: %v, groupIDs: %s", err, groupIDs)
				return nil, err
			}
			if groupResp.GetGroupInfo() != nil {
				groupMap[groupResp.GetGroupInfo().GetGroupID()] = groupResp.GetGroupInfo()
			}
		}
	}

	for _, msg := range msgs {
		if msg.Deleted {
			// 全员逻辑删除的消息不参与搜索结果
			continue
		}
		pbchatLog := mconvert.ModelToPbChatLog(msg)
		if msg.Msg.SenderNickname == "" {
			pbchatLog.SenderNickname = sendNicknameMap[msg.Msg.SendID]
		}
		switch msg.Msg.SessionType {
		case constant.SingleChatType, constant.NotificationChatType:
			pbchatLog.RecvNickname = recvNicknameMap[msg.Msg.RecvID]
		case constant.ReadGroupChatType:
			groupInfo := groupMap[msg.Msg.GroupID]
			pbchatLog.SenderFaceURL = groupInfo.FaceURL
			pbchatLog.GroupMemberCount = groupInfo.MemberCount // Reflects actual member count
			pbchatLog.RecvID = groupInfo.GroupID
			pbchatLog.GroupName = groupInfo.GroupName
			pbchatLog.GroupOwner = groupInfo.OwnerUserID
			pbchatLog.GroupType = groupInfo.GroupType
		}
		searchChatLog := &pbmsg.SearchChatLog{ChatLog: pbchatLog, IsRevoked: msg.Revoke != nil}

		chatLogs = append(chatLogs, searchChatLog)
	}

	return &pbmsg.SearchMessageResp{
		ChatLogs:    chatLogs,
		ChatLogsNum: int32(len(chatLogs)),
	}, nil
}

func (l *Logic) GetActiveUser(ctx context.Context, req *pbmsg.GetActiveUserReq) (*pbmsg.GetActiveUserResp, error) {
	return &pbmsg.GetActiveUserResp{
		MsgCount:  0,
		UserCount: 0,
		DateCount: make(map[string]int64),
		Users:     []*pbmsg.ActiveUser{},
	}, nil
}

func (l *Logic) GetActiveGroup(ctx context.Context, req *pbmsg.GetActiveGroupReq) (*pbmsg.GetActiveGroupResp, error) {
	return &pbmsg.GetActiveGroupResp{
		MsgCount:   0,
		GroupCount: 0,
		DateCount:  make(map[string]int64),
		Groups:     []*pbmsg.ActiveGroup{},
	}, nil
}

func (l *Logic) GetServerTime(ctx context.Context, req *pbmsg.GetServerTimeReq) (*pbmsg.GetServerTimeResp, error) {
	return &pbmsg.GetServerTimeResp{
		ServerTime: timex.UnixMilli(),
	}, nil
}

// clearMsgDefaultBatch 单次按会话清理的最大会话数，避免单次请求扫描过多历史文档
const clearMsgDefaultBatch = 200

// ClearMsg 清理自毁会话的历史消息。
// 对每个会话按 msg_destruct_time 物理删除过期消息（整文档删除），
// 删除后的 seq 缓存失效由 cachedMsgModel.DeleteByTimestamp 统一处理。
func (l *Logic) ClearMsg(ctx context.Context, req *pbmsg.ClearMsgReq) (*pbmsg.ClearMsgResp, error) {
	convs := req.GetConversations()
	if len(convs) == 0 {
		return &pbmsg.ClearMsgResp{}, nil
	}

	for _, conv := range convs {
		convID := conv.GetConversationID()
		if convID == "" {
			continue
		}
		timestamp := conv.GetMsgDestructTime()
		if timestamp <= 0 {
			// 未设置销毁时间的会话不清理，避免误删全量历史
			continue
		}
		if _, err := l.svcCtx.MsgModel.DeleteByTimestamp(ctx, []string{convID}, timestamp); err != nil {
			l.Errorf("clear msg by timestamp failed, conversationID: %s, timestamp: %d, err: %v", convID, timestamp, err)
			return nil, err
		}
	}

	return &pbmsg.ClearMsgResp{}, nil
}

// DestructMsgs 按时间戳销毁过期消息（消息保留策略）。
// 分批取出"整文档消息都已过期"的会话，再对这批会话执行整文档删除，返回被删除的消息条数。
func (l *Logic) DestructMsgs(ctx context.Context, req *pbmsg.DestructMsgsReq) (*pbmsg.DestructMsgsResp, error) {
	timestamp := req.GetTimestamp()
	if timestamp <= 0 {
		return &pbmsg.DestructMsgsResp{}, nil
	}

	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = clearMsgDefaultBatch
	}

	convIDs, err := l.svcCtx.MsgModel.FindExpiredConversationIDs(ctx, timestamp, limit)
	if err != nil {
		l.Errorf("find expired conversation ids failed, timestamp: %d, limit: %d, err: %v", timestamp, limit, err)
		return nil, err
	}
	if len(convIDs) == 0 {
		return &pbmsg.DestructMsgsResp{}, nil
	}

	deleted, err := l.svcCtx.MsgModel.DeleteByTimestamp(ctx, convIDs, timestamp)
	if err != nil {
		l.Errorf("destruct msgs failed, timestamp: %d, convIDs: %v, err: %v", timestamp, convIDs, err)
		return nil, err
	}

	count := 0
	for _, seqs := range deleted {
		count += len(seqs)
	}
	l.Infof("destruct msgs done, convCount: %d, msgCount: %d, timestamp: %d", len(convIDs), count, timestamp)
	return &pbmsg.DestructMsgsResp{Count: int32(count)}, nil
}

func (l *Logic) GetActiveConversation(ctx context.Context, req *pbmsg.GetActiveConversationReq) (*pbmsg.GetActiveConversationResp, error) {
	return &pbmsg.GetActiveConversationResp{
		Conversations: []*pbmsg.ActiveConversation{},
	}, nil
}

// SetSendMsgStatus 设置发送消息状态
func (l *Logic) SetSendMsgStatus(ctx context.Context, req *pbmsg.SetSendMsgStatusReq) (*pbmsg.SetSendMsgStatusResp, error) {
	opUserID := mcontext.GetOpUserIDFromContext(ctx)
	err := l.svcCtx.RedisClient.Set(ctx, fmt.Sprintf(sendMsgStatusKey, opUserID), convert.ToString(req.Status), time.Hour*24).Err()
	if err != nil {
		l.Errorf("set send msg status failed, err: %v, userID: %s, status: %d", err, opUserID, req.Status)
		return nil, err
	}
	return &pbmsg.SetSendMsgStatusResp{}, nil
}

// GetSendMsgStatus 获取发送消息状态
func (l *Logic) GetSendMsgStatus(ctx context.Context, req *pbmsg.GetSendMsgStatusReq) (*pbmsg.GetSendMsgStatusResp, error) {
	opUserID := mcontext.GetOpUserIDFromContext(ctx)
	status, err := l.svcCtx.RedisClient.Get(ctx, fmt.Sprintf(sendMsgStatusKey, opUserID)).Result()
	if err != nil {
		l.Errorf("get send msg status failed, err: %v, userID: %s", err, opUserID)
		return nil, err
	}
	return &pbmsg.GetSendMsgStatusResp{
		Status: convert.ToInt32(status),
	}, nil
}

func (l *Logic) AddMsg(ctx context.Context, req *pbmsg.AddMsgReq) (*pbmsg.AddMsgResp, error) {
	msg := req.GetMsgData()
	conversationID := req.GetConversationID()

	// seq 由 msgtransfer 在推送前统一分配并随消息携带；仅在调用方未携带 seq 时兜底分配
	var err error
	seq := msg.Seq
	if seq <= 0 {
		seq, err = l.svcCtx.SeqAllocator.Allocate(ctx, conversationID)
		if err != nil {
			l.Errorf("allocate seq failed, err: %v, conversationID: %s", err, conversationID)
			return nil, err
		}
		msg.Seq = seq
	}
	isNewConversation := seq == 1
	if isNewConversation {
		switch msg.SessionType {
		case constant.SingleChatType, constant.NotificationChatType:
			_, err = l.svcCtx.ConvService.CreateSingleChatConversations(ctx, &conversation.CreateSingleChatConversationsReq{
				RecvID:           msg.RecvID,
				SendID:           msg.SendID,
				ConversationID:   conversationID,
				ConversationType: msg.SessionType,
			})
			if err != nil {
				l.Errorf("create single chat conversations failed, err: %v, conversationID: %s", err, conversationID)
				return nil, err
			}
		case constant.ReadGroupChatType:
			groupInfoResp, err := l.svcCtx.GroupService.GetGroupMemberUserIDs(ctx, &group.GetGroupMemberUserIDsReq{
				GroupID: msg.GroupID,
			})
			if err != nil {
				l.Errorf("get group member user ids failed, err: %v, groupID: %s", err, msg.GroupID)
				return nil, err
			}
			memberUserIDs := groupInfoResp.GetUserIDs()
			_, err = l.svcCtx.ConvService.CreateGroupChatConversations(ctx, &conversation.CreateGroupChatConversationsReq{
				GroupID:        msg.GroupID,
				UserIDs:        memberUserIDs,
				ConversationID: conversationID,
			})
			if err != nil {
				l.Errorf("create group chat conversations failed, err: %v, groupID: %s", err, msg.GroupID)
				return nil, err
			}
		default:
			// 未知会话类型，创建会话
			return nil, errors.New("unknown conversation session type")
		}
	}

	err = l.svcCtx.MsgModel.Insert(ctx, conversationID, mconvert.PbToModelMsgData(msg))
	if err != nil {
		l.Errorf("insert msg failed, err: %v, conversationID: %s", err, conversationID)
		return nil, err
	}

	err = l.svcCtx.SeqConversationModel.SetConversationMaxSeq(ctx, conversationID, seq)
	if err != nil {
		l.Errorf("set conversation max seq failed, err: %v, conversationID: %s", err, conversationID)
	}
	return &pbmsg.AddMsgResp{
		LastSeq: seq,
	}, nil
}

func (l *Logic) AddMsgs(ctx context.Context, req *pbmsg.AddMsgsReq) (*pbmsg.AddMsgsResp, error) {
	msgs := req.GetMsgs()
	conversationID := req.GetConversationID()

	if len(msgs) == 0 {
		return &pbmsg.AddMsgsResp{}, nil
	}

	// seq 由 msgtransfer 在推送前统一分配并随消息携带；仅在调用方未携带 seq 时兜底分配。
	// 分配顺序 = 推送顺序 = 落库顺序（同会话消息按 Kafka key 串行）。
	var err error
	var seqEnd int64
	if msgs[0].Seq <= 0 {
		var seqStart int64
		seqStart, seqEnd, err = l.svcCtx.SeqAllocator.AllocateBatch(ctx, conversationID, len(msgs))
		if err != nil {
			l.Errorf("allocate seq failed, err: %v, conversationID: %s", err, conversationID)
			return nil, err
		}
		for _, msg := range msgs {
			if seqStart > seqEnd {
				break
			}
			msg.Seq = seqStart
			seqStart++
		}
	} else {
		for _, msg := range msgs {
			if msg.Seq > seqEnd {
				seqEnd = msg.Seq
			}
		}
	}
	// 消费侧兜底路径同理跳过通知会话，避免 sn_ 被写入用户会话列表。
	if !msgprocessor.IsNotification(conversationID) {
		if err := l.ensureConversationsForMsgs(ctx, conversationID, msgs); err != nil {
			return nil, err
		}
	}

	modelMsgs := make([]*model.MsgDataModel, 0, len(msgs))
	for _, msg := range msgs {
		modelMsgs = append(modelMsgs, mconvert.PbToModelMsgData(msg))
	}
	err = l.svcCtx.MsgModel.BatchInsert(ctx, conversationID, modelMsgs)
	if err != nil {
		l.Errorf("insert msg failed, err: %v, conversationID: %s", err, conversationID)
		return nil, err
	}

	// 兜底路径保持原有容错语义：maxSeq 推进失败仅记录日志，不阻断返回
	_ = l.advanceConversationCursor(ctx, conversationID, msgs)

	l.Infof("add msgs success, conversationID: %s, seqEnd: %d", conversationID, seqEnd)
	return &pbmsg.AddMsgsResp{
		LastSeq: seqEnd,
	}, nil
}
