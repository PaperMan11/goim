package notification

import (
	"context"
	"time"

	"github.com/PaperMan11/goim/pkg/mcontext"
	"github.com/PaperMan11/goim/pkg/mconvert"
	"github.com/PaperMan11/goim/pkg/msgdispatcher"
	"github.com/PaperMan11/goim/pkg/protocol/constant"
	"github.com/PaperMan11/goim/pkg/protocol/sdkws"
	pbuser "github.com/PaperMan11/goim/pkg/protocol/user"
	"github.com/PaperMan11/goim/pkg/rpcclient/msgservice"
	"github.com/PaperMan11/goim/pkg/rpcclient/userservice"
	"github.com/PaperMan11/goim/pkg/storage/model"
	groupModel "github.com/PaperMan11/goim/pkg/storage/mongo/group"
	requestModel "github.com/PaperMan11/goim/pkg/storage/mongo/request"
	versionModel "github.com/PaperMan11/goim/pkg/storage/mongo/versionlog"
	"github.com/zeromicro/go-zero/core/logx"
	"google.golang.org/protobuf/proto"
)

type NotificationSender struct {
	MsgDispatcher     msgdispatcher.MsgDispatcher
	MsgService        msgservice.MsgService
	UserService       userservice.UserService
	RequestModel      requestModel.RequestModel
	GroupModel        groupModel.GroupModel
	GroupVersionModel versionModel.VersionLogModel
}

func NewNotificationSender(
	msgService msgservice.MsgService,
	userService userservice.UserService,
	requestModel requestModel.RequestModel,
	groupModel groupModel.GroupModel,
	versionModel versionModel.VersionLogModel,
) *NotificationSender {
	return &NotificationSender{
		MsgDispatcher:     msgdispatcher.NewMsgDispatcher(msgService),
		MsgService:        msgService,
		UserService:       userService,
		RequestModel:      requestModel,
		GroupModel:        groupModel,
		GroupVersionModel: versionModel,
	}
}

func (s *NotificationSender) getGroupAdminIDs(ctx context.Context, groupID string) ([]string, error) {
	resp, err := s.GroupModel.FindMembersByRoleLevels(ctx, groupID, []int32{constant.GroupAdmin, constant.GroupOwner})
	if err != nil {
		logx.Errorf("find group members failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}
	adminIDs := make([]string, 0)
	for _, member := range resp {
		adminIDs = append(adminIDs, member.UserID)
	}
	return adminIDs, nil
}

func (s *NotificationSender) getGroupInfo(ctx context.Context, groupID string) (*sdkws.GroupInfo, error) {
	group, err := s.GroupModel.FindGroup(ctx, groupID)
	if err != nil {
		logx.Errorf("find group failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}
	return mconvert.ModelToPbGroupInfo(group), nil
}

// fillLatestUserInfo 用用户服务的最新资料补全通知载荷里的成员昵称与头像。
// 群成员表保存的是入群时的快照（建群路径甚至把群名写进了 Nickname，其余路径为空），
// 用户改资料后也不会回写群成员表，通知若直接用快照会展示过期/空白信息。
// 查询失败时降级保留快照值，不阻断通知投递；批量接口对 GroupCreated 等大列表友好。
func (s *NotificationSender) fillLatestUserInfo(ctx context.Context, infos ...*sdkws.GroupMemberFullInfo) {
	userIDs := make([]string, 0, len(infos))
	seen := make(map[string]struct{}, len(infos))
	for _, info := range infos {
		if info == nil || info.UserID == "" {
			continue
		}
		if _, ok := seen[info.UserID]; ok {
			continue
		}
		seen[info.UserID] = struct{}{}
		userIDs = append(userIDs, info.UserID)
	}
	if len(userIDs) == 0 {
		return
	}
	resp, err := s.UserService.GetDesignateUsers(ctx, &pbuser.GetDesignateUsersReq{UserIDs: userIDs})
	if err != nil {
		logx.Errorf("get latest users info for notification failed, userCount: %d, err: %v", len(userIDs), err)
		return
	}
	byID := make(map[string]*sdkws.UserInfo, len(resp.UsersInfo))
	for _, u := range resp.UsersInfo {
		byID[u.UserID] = u
	}
	for _, info := range infos {
		if info == nil {
			continue
		}
		if u, ok := byID[info.UserID]; ok {
			info.Nickname = u.Nickname
			info.FaceURL = u.FaceURL
		}
	}
}

func (s *NotificationSender) getGroupApplyRequest(ctx context.Context, groupID string, userID string) (*sdkws.GroupRequest, error) {
	applyReq, err := s.RequestModel.FindGroupRequest(ctx, userID, groupID)
	if err != nil {
		logx.Errorf("find group request failed, groupID: %s, userID: %s, err: %v", groupID, userID, err)
		return nil, err
	}
	resp, err := s.UserService.GetDesignateUsers(ctx, &pbuser.GetDesignateUsersReq{UserIDs: []string{userID}})
	if err != nil {
		logx.Errorf("get designate users failed, userID: %s, err: %v", userID, err)
		return nil, err
	}
	if len(resp.UsersInfo) == 0 {
		logx.Errorf("get designate users failed, userID: %s, err: %v", userID, err)
		return nil, err
	}
	applyMember := resp.UsersInfo[0]
	return mconvert.ModelToPbGroupRequest(applyReq, applyMember, nil), nil
}

// sendNotificationToUser 向单个用户投递通知
func (s *NotificationSender) sendNotificationToUser(ctx context.Context, recvID string, contentType int32, notification proto.Message) error {
	opUserID := mcontext.GetOpUserIDFromContext(ctx)
	return s.MsgDispatcher.SendNotification(ctx, opUserID, recvID, "", contentType, msgdispatcher.SessionTypeMap[contentType], notification)
}

func (s *NotificationSender) sendNotificationToAdmins(ctx context.Context, groupID string, contentType int32, notification proto.Message) error {
	adminIDs, err := s.getGroupAdminIDs(ctx, groupID)
	if err != nil {
		return err
	}
	for _, recvID := range adminIDs {
		if err := s.sendNotificationToUser(ctx, recvID, contentType, notification); err != nil {
			logx.Errorf("send notification failed, contentType: %d, recvID: %s, err: %v", contentType, recvID, err)
			return err
		}
	}
	return nil
}

func (s *NotificationSender) sendNotificationToGroup(ctx context.Context, groupID string, contentType int32, notification proto.Message) error {
	opUserID := mcontext.GetOpUserIDFromContext(ctx)
	return s.MsgDispatcher.SendNotification(ctx, opUserID, groupID, groupID, contentType, msgdispatcher.SessionTypeMap[contentType], notification)
}

// JoinGroupApplyNotification 发送加入群聊申请通知
func (s *NotificationSender) ApplyJoinGroupNotification(ctx context.Context, group *model.Group, joinMember *sdkws.UserInfo, applyReq *model.GroupRequest) error {
	// send notification
	return s.sendNotificationToAdmins(ctx, group.GroupID, int32(constant.JoinGroupApplicationNotification),
		mconvert.ModelToPbGroupRequest(applyReq, joinMember, mconvert.ModelToPbGroupInfo(group)))
}

// GroupCreatedNotification 发送群聊创建通知（携带成员列表与群成员版本，供客户端建群后增量同步）
func (s *NotificationSender) GroupCreatedNotification(ctx context.Context, group *model.Group, owner *model.GroupMember, members []*model.GroupMember, version uint64, versionID string) error {
	memberList := make([]*sdkws.GroupMemberFullInfo, 0, len(members))
	for _, member := range members {
		memberList = append(memberList, mconvert.ModelToPbGroupMemberInfo(member))
	}
	tips := &sdkws.GroupCreatedTips{
		Group:                mconvert.ModelToPbGroupInfo(group),
		OpUser:               mconvert.ModelToPbGroupMemberInfo(owner), // 建群操作人即群主
		MemberList:           memberList,
		OperationTime:        time.Now().UnixMilli(),
		GroupOwnerUser:       mconvert.ModelToPbGroupMemberInfo(owner),
		GroupMemberVersion:   version,
		GroupMemberVersionID: versionID,
	}
	s.fillLatestUserInfo(ctx, tips.OpUser, tips.GroupOwnerUser)
	s.fillLatestUserInfo(ctx, tips.MemberList...)
	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.GroupCreatedNotification), tips)
}

// GroupInfoSetNotification 发送群资料变更通知（1502），载荷携带变更后的完整群信息
func (s *NotificationSender) GroupInfoSetNotification(ctx context.Context, group *model.Group, opUser *model.GroupMember, version uint64, versionID string) error {
	tips := &sdkws.GroupInfoSetTips{
		Group:                mconvert.ModelToPbGroupInfo(group),
		OpUser:               mconvert.ModelToPbGroupMemberInfo(opUser),
		GroupMemberVersion:   version,
		GroupMemberVersionID: versionID,
	}
	s.fillLatestUserInfo(ctx, tips.OpUser)
	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.GroupInfoSetNotification), tips)
}

// MemberQuitNotification 发送成员退出群聊通知。
// 只广播给群内剩余成员；退群者本人的多端同步由会话 group_status 标记 + 1300
// 会话变更通知承担（见 group_logic.markGroupConversationGone），不再向 sn_ 自投递。
func (s *NotificationSender) MemberQuitNotification(ctx context.Context, group *model.Group, quitMember *model.GroupMember, version uint64, versionID string) error {
	tips := &sdkws.MemberQuitTips{
		Group:                mconvert.ModelToPbGroupInfo(group),
		QuitUser:             mconvert.ModelToPbGroupMemberInfo(quitMember),
		OperationTime:        time.Now().UnixMilli(),
		GroupMemberVersion:   version,
		GroupMemberVersionID: versionID,
	}
	s.fillLatestUserInfo(ctx, tips.QuitUser)

	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.MemberQuitNotification), tips)
}

// MemberEnterNotification 发送成员加入群聊通知
func (s *NotificationSender) MemberEnterNotification(ctx context.Context, group *model.Group, enterMember *model.GroupMember, version uint64, versionID string) error {
	tips := &sdkws.MemberEnterTips{
		Group:                mconvert.ModelToPbGroupInfo(group),
		EntrantUser:          mconvert.ModelToPbGroupMemberInfo(enterMember),
		OperationTime:        time.Now().UnixMilli(),
		GroupMemberVersion:   version,
		GroupMemberVersionID: versionID,
	}
	s.fillLatestUserInfo(ctx, tips.EntrantUser)
	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.MemberEnterNotification), tips)
}

// MemberKickedNotification 发送成员被踢出群聊通知。
// 群维度广播给剩余成员；被踢者的多端同步由会话 group_status 标记 + 1300 承担，
// 不再向 sn_ 收件箱自投递。
func (s *NotificationSender) MemberKickedNotification(ctx context.Context, group *model.Group, kickedMember []*model.GroupMember, version uint64, versionID string) error {
	kickedUserList := make([]*sdkws.GroupMemberFullInfo, 0, len(kickedMember))
	for _, member := range kickedMember {
		kickedUserList = append(kickedUserList, mconvert.ModelToPbGroupMemberInfo(member))
	}
	tips := &sdkws.MemberKickedTips{
		Group:                mconvert.ModelToPbGroupInfo(group),
		KickedUserList:       kickedUserList,
		OperationTime:        time.Now().UnixMilli(),
		GroupMemberVersion:   version,
		GroupMemberVersionID: versionID,
	}
	if opUserID := mcontext.GetOpUserIDFromContext(ctx); opUserID != "" {
		if opMember, err := s.GroupModel.FindMember(ctx, group.GroupID, opUserID); err != nil {
			logx.Errorf("find kick operator failed, groupID: %s, opUserID: %s, err: %v", group.GroupID, opUserID, err)
		} else {
			tips.OpUser = mconvert.ModelToPbGroupMemberInfo(opMember)
		}
	}
	s.fillLatestUserInfo(ctx, tips.OpUser)
	s.fillLatestUserInfo(ctx, tips.KickedUserList...)

	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.MemberKickedNotification), tips)
}

// AcceptGroupApplicationNotification 发送群聊申请接受通知。
// receiverAs: 1-管理员视角，0-申请人视角。两类接收者都必须通知：
// 申请人此时还不是群成员，收不到群维度通知，若只发管理员则申请人无法得知申请结果。
func (s *NotificationSender) AcceptGroupApplicationNotification(ctx context.Context, group *model.Group, opMember *model.GroupMember, userID, handleMsg string) error {
	applyReq, err := s.getGroupApplyRequest(ctx, group.GroupID, userID)
	if err != nil {
		return err
	}
	groupInfo := mconvert.ModelToPbGroupInfo(group)
	applyReq.GroupInfo = groupInfo

	adminIDs, err := s.getGroupAdminIDs(ctx, group.GroupID)
	if err != nil {
		return err
	}

	// 同一用户既是管理员又是申请人时，以申请人视角为准，避免重复投递
	receivers := make(map[string]int32, len(adminIDs)+1)
	for _, adminID := range adminIDs {
		receivers[adminID] = 1
	}
	receivers[userID] = 0
	opUserInfo := mconvert.ModelToPbGroupMemberInfo(opMember)
	s.fillLatestUserInfo(ctx, opUserInfo)

	for recvID, receiverAs := range receivers {
		tips := &sdkws.GroupApplicationAcceptedTips{
			Group:      groupInfo,
			OpUser:     opUserInfo,
			HandleMsg:  handleMsg,
			ReceiverAs: receiverAs,
			Uuid:       group.GroupID,
			Request:    applyReq, // 申请详情
		}
		if err := s.sendNotificationToUser(ctx, recvID, int32(constant.GroupApplicationAcceptedNotification), tips); err != nil {
			return err
		}
	}
	return nil
}

// RejectGroupApplicationNotification 发送群聊申请拒绝通知。
// receiverAs 语义同 AcceptGroupApplicationNotification：管理员=1、申请人=0，两类接收者都要通知。
func (s *NotificationSender) RejectGroupApplicationNotification(ctx context.Context, group *model.Group, opMember *model.GroupMember, userID, handleMsg string) error {
	applyReq, err := s.getGroupApplyRequest(ctx, group.GroupID, userID)
	if err != nil {
		return err
	}

	groupInfo := mconvert.ModelToPbGroupInfo(group)
	applyReq.GroupInfo = groupInfo

	adminIDs, err := s.getGroupAdminIDs(ctx, group.GroupID)
	if err != nil {
		return err
	}

	receivers := make(map[string]int32, len(adminIDs)+1)
	for _, adminID := range adminIDs {
		receivers[adminID] = 1
	}
	receivers[userID] = 0
	opUserInfo := mconvert.ModelToPbGroupMemberInfo(opMember)
	s.fillLatestUserInfo(ctx, opUserInfo)

	for recvID, receiverAs := range receivers {
		tips := &sdkws.GroupApplicationRejectedTips{
			Group:      groupInfo,
			OpUser:     opUserInfo,
			HandleMsg:  handleMsg,
			ReceiverAs: receiverAs,    // 接收者身份(1-管理员, 0-申请人)
			Uuid:       group.GroupID, // 申请唯一标识
			Request:    applyReq,      // 申请详情
		}
		if err := s.sendNotificationToUser(ctx, recvID, int32(constant.GroupApplicationRejectedNotification), tips); err != nil {
			return err
		}
	}
	return nil
}

// GroupOwnerTransferredNotification 发送群聊主转让通知
func (s *NotificationSender) GroupOwnerTransferredNotification(ctx context.Context, group *model.Group, oldGroupOwner, newGroupOwner *model.GroupMember, version uint64, versionID string) error {
	tips := &sdkws.GroupOwnerTransferredTips{
		Group:                mconvert.ModelToPbGroupInfo(group),
		OpUser:               mconvert.ModelToPbGroupMemberInfo(oldGroupOwner),
		NewGroupOwner:        mconvert.ModelToPbGroupMemberInfo(newGroupOwner),
		OldGroupOwnerInfo:    mconvert.ModelToPbGroupMemberInfo(oldGroupOwner),
		OldGroupOwner:        oldGroupOwner.UserID,
		OperationTime:        time.Now().UnixMilli(),
		GroupMemberVersion:   version,
		GroupMemberVersionID: versionID,
	}
	s.fillLatestUserInfo(ctx, tips.OpUser, tips.NewGroupOwner, tips.OldGroupOwnerInfo)
	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.GroupOwnerTransferredNotification), tips)
}

// GroupDismissedNotification 发送群聊解散通知（广播给群成员）。
// 成员记录是否已物理删除不影响本次投递语义：各成员会话已由
// markGroupConversationGone 打上 group_status 并推 1300，多端据此收敛。
func (s *NotificationSender) GroupDismissedNotification(ctx context.Context, group *model.Group, groupOwner *model.GroupMember) error {
	tips := &sdkws.GroupDismissedTips{
		Group:         mconvert.ModelToPbGroupInfo(group),
		OpUser:        mconvert.ModelToPbGroupMemberInfo(groupOwner),
		OperationTime: time.Now().UnixMilli(),
	}
	s.fillLatestUserInfo(ctx, tips.OpUser)
	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.GroupDismissedNotification), tips)
}

// GroupMutedNotification 发送群聊禁言通知
func (s *NotificationSender) GroupMutedNotification(ctx context.Context, group *model.Group, opUser *model.GroupMember, version uint64, versionID string) error {
	tips := &sdkws.GroupMutedTips{
		Group:                mconvert.ModelToPbGroupInfo(group),
		OpUser:               mconvert.ModelToPbGroupMemberInfo(opUser),
		OperationTime:        time.Now().UnixMilli(),
		GroupMemberVersion:   version,
		GroupMemberVersionID: versionID,
	}
	s.fillLatestUserInfo(ctx, tips.OpUser)
	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.GroupMutedNotification), tips)
}

// GroupCancelMutedNotification 发送群聊取消禁言通知
func (s *NotificationSender) GroupCancelMutedNotification(ctx context.Context, group *model.Group, opUser *model.GroupMember, version uint64, versionID string) error {
	tips := &sdkws.GroupCancelMutedTips{
		Group:                mconvert.ModelToPbGroupInfo(group),
		OpUser:               mconvert.ModelToPbGroupMemberInfo(opUser),
		OperationTime:        time.Now().UnixMilli(),
		GroupMemberVersion:   version,
		GroupMemberVersionID: versionID,
	}
	s.fillLatestUserInfo(ctx, tips.OpUser)
	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.GroupCancelMutedNotification), tips)
}

// GroupMemberMutedNotification 发送群组成员禁言通知
func (s *NotificationSender) GroupMemberMutedNotification(ctx context.Context, group *model.Group, opUser, mutedUser *model.GroupMember, mutedSeconds uint32, version uint64, versionID string) error {
	tips := &sdkws.GroupMemberMutedTips{
		Group:                mconvert.ModelToPbGroupInfo(group),
		OpUser:               mconvert.ModelToPbGroupMemberInfo(opUser),
		MutedUser:            mconvert.ModelToPbGroupMemberInfo(mutedUser),
		OperationTime:        time.Now().UnixMilli(),
		MutedSeconds:         mutedSeconds,
		GroupMemberVersion:   version,
		GroupMemberVersionID: versionID,
	}
	s.fillLatestUserInfo(ctx, tips.OpUser, tips.MutedUser)
	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.GroupMemberMutedNotification), tips)
}

// GroupMemberCancelMutedNotification 发送群组成员取消禁言通知
func (s *NotificationSender) GroupMemberCancelMutedNotification(ctx context.Context, group *model.Group, opUser, mutedUser *model.GroupMember, version uint64, versionID string) error {
	tips := &sdkws.GroupMemberCancelMutedTips{
		Group:                mconvert.ModelToPbGroupInfo(group),
		OpUser:               mconvert.ModelToPbGroupMemberInfo(opUser),
		MutedUser:            mconvert.ModelToPbGroupMemberInfo(mutedUser),
		OperationTime:        time.Now().UnixMilli(),
		GroupMemberVersion:   version,
		GroupMemberVersionID: versionID,
	}
	s.fillLatestUserInfo(ctx, tips.OpUser, tips.MutedUser)
	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.GroupMemberCancelMutedNotification), tips)
}

// SetGroupAdminNotification 发送群聊设置管理员通知
func (s *NotificationSender) SetGroupAdminNotification(ctx context.Context, group *model.Group, opUser, user *model.GroupMember, sortVersion, version uint64, versionID string) error {
	tips := &sdkws.GroupMemberInfoSetTips{
		Group:                mconvert.ModelToPbGroupInfo(group),
		OpUser:               mconvert.ModelToPbGroupMemberInfo(opUser),
		ChangedUser:          mconvert.ModelToPbGroupMemberInfo(user),
		OperationTime:        time.Now().UnixMilli(),
		GroupSortVersion:     sortVersion,
		GroupMemberVersion:   version,
		GroupMemberVersionID: versionID,
	}
	s.fillLatestUserInfo(ctx, tips.OpUser, tips.ChangedUser)
	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.GroupMemberSetToAdminNotification), tips)
}

// SetToOrdinaryUserNotification 发送群聊设置为普通用户通知
func (s *NotificationSender) SetToOrdinaryUserNotification(ctx context.Context, group *model.Group, opUser, user *model.GroupMember, sortVersion, version uint64, versionID string) error {
	tips := &sdkws.GroupMemberInfoSetTips{
		Group:                mconvert.ModelToPbGroupInfo(group),
		OpUser:               mconvert.ModelToPbGroupMemberInfo(opUser),
		ChangedUser:          mconvert.ModelToPbGroupMemberInfo(user),
		OperationTime:        time.Now().UnixMilli(),
		GroupSortVersion:     sortVersion,
		GroupMemberVersion:   version,
		GroupMemberVersionID: versionID,
	}
	s.fillLatestUserInfo(ctx, tips.OpUser, tips.ChangedUser)
	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.GroupMemberSetToOrdinaryUserNotification), tips)
}

// UpdateGroupMemberInfoNotification 发送群聊更新成员信息通知
func (s *NotificationSender) UpdateGroupMemberInfoNotification(ctx context.Context, group *model.Group, opUser, user *model.GroupMember, sortVersion, version uint64, versionID string) error {
	tips := &sdkws.GroupMemberInfoSetTips{
		Group:                mconvert.ModelToPbGroupInfo(group),
		OpUser:               mconvert.ModelToPbGroupMemberInfo(opUser),
		ChangedUser:          mconvert.ModelToPbGroupMemberInfo(user),
		OperationTime:        time.Now().UnixMilli(),
		GroupSortVersion:     sortVersion,
		GroupMemberVersion:   version,
		GroupMemberVersionID: versionID,
	}
	s.fillLatestUserInfo(ctx, tips.OpUser, tips.ChangedUser)
	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.GroupMemberInfoSetNotification), tips)
}

// InviteGroupMemberNotification 发送群聊邀请成员通知
func (s *NotificationSender) InviteGroupMemberNotification(ctx context.Context, group *model.Group, inviterUser *model.GroupMember, invitedUserList []*model.GroupMember, version uint64, versionID string) error {
	invitedUserListPb := make([]*sdkws.GroupMemberFullInfo, 0, len(invitedUserList))
	for _, user := range invitedUserList {
		invitedUserListPb = append(invitedUserListPb, mconvert.ModelToPbGroupMemberInfo(user))
	}
	tips := &sdkws.MemberInvitedTips{
		Group:                mconvert.ModelToPbGroupInfo(group),
		OpUser:               mconvert.ModelToPbGroupMemberInfo(inviterUser),
		InviterUser:          mconvert.ModelToPbGroupMemberInfo(inviterUser),
		InvitedUserList:      invitedUserListPb,
		OperationTime:        time.Now().UnixMilli(),
		GroupMemberVersion:   version,
		GroupMemberVersionID: versionID,
	}
	s.fillLatestUserInfo(ctx, tips.OpUser, tips.InviterUser)
	s.fillLatestUserInfo(ctx, tips.InvitedUserList...)
	return s.sendNotificationToGroup(ctx, group.GroupID, int32(constant.MemberInvitedNotification), tips)
}
