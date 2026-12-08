package logic

import (
	"context"
	"errors"
	"time"

	"github.com/PaperMan11/goim/pkg/apiresp/errx"
	"github.com/PaperMan11/goim/pkg/mcontext"
	"github.com/PaperMan11/goim/pkg/mconvert"
	"github.com/PaperMan11/goim/pkg/msgprocessor"
	"github.com/PaperMan11/goim/pkg/protocol/constant"
	pbconv "github.com/PaperMan11/goim/pkg/protocol/conversation"
	pbgroup "github.com/PaperMan11/goim/pkg/protocol/group"
	pbmsg "github.com/PaperMan11/goim/pkg/protocol/msg"
	sdkws "github.com/PaperMan11/goim/pkg/protocol/sdkws"
	pbuser "github.com/PaperMan11/goim/pkg/protocol/user"
	"github.com/PaperMan11/goim/pkg/storage/model"
	groupModel "github.com/PaperMan11/goim/pkg/storage/mongo/group"
	reqModel "github.com/PaperMan11/goim/pkg/storage/mongo/request"
	"github.com/zeromicro/go-zero/core/logx"

	"github.com/PaperMan11/goim/pkg/utils/hash"
	"github.com/PaperMan11/goim/pkg/utils/timex"
)

// ==================== 群组管理 ====================

func (l *Logic) checkGroupExists(ctx context.Context, groupID string) (bool, error) {
	exists, err := l.svcCtx.GroupModel.CheckGroupExists(ctx, []string{groupID})
	if err != nil {
		l.Errorf("check group exists failed, groupID: %s, err: %v", groupID, err)
		return false, err
	}
	return exists[groupID], nil
}

func (l *Logic) CreateGroup(ctx context.Context, req *pbgroup.CreateGroupReq) (*pbgroup.CreateGroupResp, error) {
	if err := l.requireSelfOrAdmin(req.OwnerUserID); err != nil {
		return nil, err
	}

	groupInfo := req.GetGroupInfo()
	if groupInfo == nil {
		return nil, errx.ArgsError.Wrap("group info is required")
	}
	// if groupInfo.GetGroupType() != constant.WorkingGroup {
	// 	return nil, errx.ArgsError.Wrap("group type must be working group")
	// }

	groupID := groupInfo.GetGroupID()
	if groupID == "" {
		groupID = l.generateGroupID()
	}
	exists, err := l.checkGroupExists(ctx, groupID)
	if err != nil {
		return nil, err
	}
	if exists {
		l.Errorf("groupID %s already exists", groupID)
		return nil, errx.ArgsError.Wrap("groupID already exists")
	}

	memberUserIDs := req.GetMemberUserIDs()
	adminUserIDs := req.GetAdminUserIDs()
	ownerUserID := req.GetOwnerUserID()
	now := timex.Now()
	group := &model.Group{
		GroupID:                groupID,
		GroupName:              groupInfo.GetGroupName(),
		Notification:           groupInfo.GetNotification(),
		Introduction:           groupInfo.GetIntroduction(),
		FaceURL:                groupInfo.GetFaceURL(),
		OwnerUserID:            ownerUserID,
		MemberCount:            len(memberUserIDs) + len(adminUserIDs) + 1,
		Extra:                  groupInfo.GetEx(),
		Status:                 int(groupInfo.GetStatus()),
		GroupType:              int(groupInfo.GetGroupType()),
		NeedVerification:       int(groupInfo.GetNeedVerification()),
		LookMemberInfo:         int(groupInfo.GetLookMemberInfo()),
		ApplyMemberFriend:      int(groupInfo.GetApplyMemberFriend()),
		CreatorUserID:          ownerUserID,
		CreateTime:             now,
		UpdatedAt:              now,
		NotificationUpdateTime: now,
		NotificationUserID:     ownerUserID,
	}

	if err := l.svcCtx.GroupModel.InsertGroup(ctx, group); err != nil {
		l.Errorf("insert group failed, groupID: %s, err: %v", group.GroupID, err)
		return nil, err
	}

	var members []*model.GroupMember
	members = append(members, &model.GroupMember{
		GroupID:        group.GroupID,
		UserID:         ownerUserID,
		RoleLevel:      constant.GroupOwner,
		JoinTime:       now,
		JoinSource:     constant.JoinByAdmin,
		OperatorUserID: ownerUserID,
		UpdatedAt:      now,
	})
	for _, userID := range adminUserIDs {
		members = append(members, &model.GroupMember{
			GroupID:        group.GroupID,
			UserID:         userID,
			RoleLevel:      constant.GroupAdmin,
			JoinTime:       now,
			JoinSource:     constant.JoinByAdmin,
			OperatorUserID: ownerUserID,
			UpdatedAt:      now,
		})
	}
	for _, userID := range memberUserIDs {
		members = append(members, &model.GroupMember{
			GroupID:        group.GroupID,
			UserID:         userID,
			RoleLevel:      constant.GroupOrdinaryUsers,
			JoinTime:       now,
			JoinSource:     constant.JoinByAdmin,
			OperatorUserID: ownerUserID,
			UpdatedAt:      now,
		})
	}
	// 昵称/头像取用户最新资料，而不是群名称
	l.fillMemberUserInfo(ctx, members)

	if err := l.svcCtx.GroupModel.InsertMembers(ctx, members); err != nil {
		l.Errorf("insert members failed, groupID: %s, err: %v", group.GroupID, err)
		return nil, err
	}

	// 推进版本日志：群信息变更 + 成员批量新增（一次 version 推进，减少 round trip）
	if _, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, group.GroupID, model.VersionGroupChangeID, model.VersionStateUpdate); err != nil {
		l.Errorf("incr version log for group change failed, groupID: %s, err: %v", group.GroupID, err)
	}
	if len(members) > 0 {
		userIDs := make([]string, 0, len(members))
		for _, member := range members {
			userIDs = append(userIDs, member.UserID)
		}
		versionLog, err := l.svcCtx.VersionLogModel.IncrVersionLogBatch(ctx, group.GroupID, userIDs, model.VersionStateInsert)
		if err != nil {
			l.Errorf("incr version log batch for member insert failed, groupID: %s, err: %v", group.GroupID, err)
		} else {
			// 同步推进各成员"已加入的群"版本（JoinGroupDID 维度），
			// 否则除创建者外的初始成员 get_incremental_join_groups 感知不到新群
			dids := make([]string, 0, len(userIDs)+1)
			dids = append(dids, model.JoinGroupDID(ownerUserID))
			for _, userID := range userIDs {
				dids = append(dids, model.JoinGroupDID(userID))
			}
			if err := l.svcCtx.VersionLogModel.IncrVersionLogBatchDIDs(ctx, dids, group.GroupID, model.VersionStateInsert); err != nil {
				l.Errorf("incr version log for join group insert failed, groupID: %s, err: %v", group.GroupID, err)
			}

			// 通知全部初始成员群已创建（创建者另有同步响应，客户端按版本幂等处理）
			var ownerMember *model.GroupMember
			for _, member := range members {
				if member.UserID == ownerUserID {
					ownerMember = member
					break
				}
			}
			l.svcCtx.NotificationSender.GroupCreatedNotification(ctx, group, ownerMember, members, uint64(versionLog.Version), versionLog.ID.String())
		}
	}

	return &pbgroup.CreateGroupResp{
		GroupInfo: mconvert.ModelToPbGroupInfo(group),
	}, nil
}

func (l *Logic) GetGroupsInfo(ctx context.Context, req *pbgroup.GetGroupsInfoReq) (*pbgroup.GetGroupsInfoResp, error) {
	groupIDs := req.GetGroupIDs()
	if len(groupIDs) == 0 {
		return &pbgroup.GetGroupsInfoResp{}, nil
	}

	groups, err := l.svcCtx.GroupModel.FindGroupsByIDs(ctx, groupIDs)
	if err != nil {
		l.Errorf("find groups by ids failed, groupIDs: %v, err: %v", groupIDs, err)
		return nil, err
	}

	var groupInfos []*sdkws.GroupInfo
	for _, group := range groups {
		groupInfos = append(groupInfos, mconvert.ModelToPbGroupInfo(group))
	}

	return &pbgroup.GetGroupsInfoResp{
		GroupInfos: groupInfos,
	}, nil
}

func (l *Logic) SetGroupInfo(ctx context.Context, req *pbgroup.SetGroupInfoReq) (*pbgroup.SetGroupInfoResp, error) {
	groupInfo := req.GetGroupInfoForSet()
	if groupInfo == nil {
		return nil, errx.ArgsError.Wrap("group info is required")
	}

	group, err := l.svcCtx.GroupModel.FindGroup(ctx, groupInfo.GetGroupID())
	if err != nil {
		l.Errorf("find group failed, groupID: %s, err: %v", groupInfo.GetGroupID(), err)
		return nil, err
	}

	opUserID, _, err := l.requireGroupAdmin(ctx, group.GroupID)
	if err != nil {
		return nil, err
	}

	now := timex.Now()
	group.GroupName = groupInfo.GetGroupName()
	group.FaceURL = groupInfo.GetFaceURL()
	group.Notification = groupInfo.GetNotification()
	group.Introduction = groupInfo.GetIntroduction()
	if ex := groupInfo.GetEx(); ex != nil {
		group.Extra = ex.GetValue()
	}
	if needVerification := groupInfo.GetNeedVerification(); needVerification != nil {
		group.NeedVerification = int(needVerification.GetValue())
	}
	if lookMemberInfo := groupInfo.GetLookMemberInfo(); lookMemberInfo != nil {
		group.LookMemberInfo = int(lookMemberInfo.GetValue())
	}
	if applyMemberFriend := groupInfo.GetApplyMemberFriend(); applyMemberFriend != nil {
		group.ApplyMemberFriend = int(applyMemberFriend.GetValue())
	}
	group.UpdatedAt = now

	if err := l.svcCtx.GroupModel.UpdateGroup(ctx, group); err != nil {
		l.Errorf("update group failed, groupID: %s, err: %v", group.GroupID, err)
		return nil, err
	}

	groupVersionLog, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, group.GroupID, model.VersionGroupChangeID, model.VersionStateUpdate)
	if err != nil {
		l.Errorf("incr version log for group change failed, groupID: %s, err: %v", group.GroupID, err)
	} else {
		// 群资料变更通知：在线端实时感知；离线端无补发，靠 GroupChanged + 增量同步兜底
		opUser, findErr := l.svcCtx.GroupModel.FindMember(ctx, group.GroupID, opUserID)
		if findErr != nil {
			l.Errorf("find op member failed, groupID: %s, userID: %s, err: %v", group.GroupID, opUserID, findErr)
		}
		l.svcCtx.NotificationSender.GroupInfoSetNotification(ctx, group, opUser, uint64(groupVersionLog.Version), groupVersionLog.ID.Hex())
	}

	return &pbgroup.SetGroupInfoResp{}, nil
}

func (l *Logic) SetGroupInfoEx(ctx context.Context, req *pbgroup.SetGroupInfoExReq) (*pbgroup.SetGroupInfoExResp, error) {
	groupID := req.GetGroupID()
	if groupID == "" {
		return nil, errx.ArgsError.Wrap("groupID is required")
	}

	group, err := l.svcCtx.GroupModel.FindGroup(ctx, groupID)
	if err != nil {
		l.Errorf("find group failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}

	opUserID, _, err := l.requireGroupAdmin(ctx, group.GroupID)
	if err != nil {
		return nil, err
	}

	updates := make(map[string]any)
	if req.GroupName != nil {
		updates["group_name"] = req.GroupName.GetValue()
	}
	if req.Notification != nil {
		updates["notification"] = req.Notification.GetValue()
	}
	if req.Introduction != nil {
		updates["introduction"] = req.Introduction.GetValue()
	}
	if req.FaceURL != nil {
		updates["face_url"] = req.FaceURL.GetValue()
	}
	if req.Ex != nil {
		updates["extra"] = req.Ex.GetValue()
	}
	if req.NeedVerification != nil {
		updates["need_verification"] = req.NeedVerification.GetValue()
	}
	if req.LookMemberInfo != nil {
		updates["look_member_info"] = req.LookMemberInfo.GetValue()
	}
	if req.ApplyMemberFriend != nil {
		updates["apply_member_friend"] = req.ApplyMemberFriend.GetValue()
	}
	if len(updates) > 0 {
		updates["updated_at"] = timex.Now()
	}

	if len(updates) > 0 {
		if err := l.svcCtx.GroupModel.UpdateGroupEx(ctx, groupID, updates); err != nil {
			l.Errorf("update group ex failed, groupID: %s, err: %v", groupID, err)
			return nil, err
		}
		groupVersionLog, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, groupID, model.VersionGroupChangeID, model.VersionStateUpdate)
		if err != nil {
			l.Errorf("incr version log for group change failed, groupID: %s, err: %v", groupID, err)
		} else if updatedGroup, err := l.svcCtx.GroupModel.FindGroup(ctx, groupID); err != nil {
			// 通知载荷需携带更新后的群信息：UpdateGroupEx 只改了库，内存快照 group 已过期
			l.Errorf("find group failed, groupID: %s, err: %v", groupID, err)
		} else {
			opUser, findErr := l.svcCtx.GroupModel.FindMember(ctx, groupID, opUserID)
			if findErr != nil {
				l.Errorf("find op member failed, groupID: %s, userID: %s, err: %v", groupID, opUserID, findErr)
			}
			l.svcCtx.NotificationSender.GroupInfoSetNotification(ctx, updatedGroup, opUser, uint64(groupVersionLog.Version), groupVersionLog.ID.Hex())
		}
	}

	return &pbgroup.SetGroupInfoExResp{}, nil
}

func (l *Logic) GetGroups(ctx context.Context, req *pbgroup.GetGroupsReq) (*pbgroup.GetGroupsResp, error) {
	if req.GetGroupID() != "" {
		group, err := l.svcCtx.GroupModel.FindGroup(ctx, req.GetGroupID())
		if err != nil {
			l.Errorf("find group failed, groupID: %s, err: %v", req.GetGroupID(), err)
			return nil, err
		}
		cmsGroups := []*pbgroup.CMSGroup{{
			GroupInfo:        mconvert.ModelToPbGroupInfo(group),
			GroupOwnerUserID: group.OwnerUserID,
		}}
		return &pbgroup.GetGroupsResp{
			Total:  1,
			Groups: cmsGroups,
		}, nil
	}

	pagination := req.GetPagination()
	page := int64(pagination.GetPageNumber())
	size := int64(pagination.GetShowNumber())

	groups, total, err := l.svcCtx.GroupModel.PageGroups(ctx, page, size, req.GetGroupName())
	if err != nil {
		l.Errorf("page groups failed, err: %v", err)
		return nil, err
	}

	var cmsGroups []*pbgroup.CMSGroup
	for _, group := range groups {
		cmsGroups = append(cmsGroups, &pbgroup.CMSGroup{
			GroupInfo:        mconvert.ModelToPbGroupInfo(group),
			GroupOwnerUserID: group.OwnerUserID,
		})
	}

	return &pbgroup.GetGroupsResp{
		Total:  uint32(total),
		Groups: cmsGroups,
	}, nil
}

// ==================== 群成员管理 ====================

// fillMemberUserInfo 为缺少昵称/头像的群成员补全最新用户资料。
// 只填空值：群昵称（member.Nickname）一旦由用户或管理员设置过就保留，不会被全局昵称覆盖。
func (l *Logic) fillMemberUserInfo(ctx context.Context, members []*model.GroupMember) {
	userIDs := make([]string, 0, len(members))
	for _, m := range members {
		if m == nil || (m.Nickname != "" && m.FaceURL != "") {
			continue
		}
		userIDs = append(userIDs, m.UserID)
	}
	if len(userIDs) == 0 {
		return
	}

	resp, err := l.svcCtx.UserService.GetDesignateUsers(ctx, &pbuser.GetDesignateUsersReq{UserIDs: userIDs})
	if err != nil {
		l.Errorf("get designate users for group member failed, userIDs: %v, err: %v", userIDs, err)
		return
	}
	userMap := make(map[string]*sdkws.UserInfo, len(resp.GetUsersInfo()))
	for _, u := range resp.GetUsersInfo() {
		if u != nil {
			userMap[u.UserID] = u
		}
	}
	for _, m := range members {
		if m == nil {
			continue
		}
		u, ok := userMap[m.UserID]
		if !ok {
			continue
		}
		if m.Nickname == "" {
			m.Nickname = u.Nickname
		}
		if m.FaceURL == "" {
			m.FaceURL = u.FaceURL
		}
	}
}

func (l *Logic) GetGroupMemberList(ctx context.Context, req *pbgroup.GetGroupMemberListReq) (*pbgroup.GetGroupMemberListResp, error) {
	groupID := req.GetGroupID()
	if groupID == "" {
		return nil, errx.ArgsError.Wrap("groupID is required")
	}

	members, err := l.svcCtx.GroupModel.FindMembersByGroup(ctx, groupID)
	if err != nil {
		l.Errorf("find members by group failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}
	// 存量成员可能没有昵称/头像快照，补全后再做关键字过滤
	l.fillMemberUserInfo(ctx, members)

	filter := req.GetFilter()
	keyword := req.GetKeyword()

	var filteredMembers []*model.GroupMember
	for _, member := range members {
		if filter != 0 {
			if filter == 1 && member.RoleLevel != constant.GroupOwner {
				continue
			}
			if filter == 2 && member.RoleLevel != constant.GroupAdmin {
				continue
			}
		}
		if keyword != "" && !containsKeyword(member.Nickname, keyword) {
			continue
		}
		filteredMembers = append(filteredMembers, member)
	}

	var memberInfos []*sdkws.GroupMemberFullInfo
	for _, member := range filteredMembers {
		memberInfos = append(memberInfos, mconvert.ModelToPbGroupMemberInfo(member))
	}

	return &pbgroup.GetGroupMemberListResp{
		Total:   uint32(len(memberInfos)),
		Members: memberInfos,
	}, nil
}

func (l *Logic) GetGroupMembersInfo(ctx context.Context, req *pbgroup.GetGroupMembersInfoReq) (*pbgroup.GetGroupMembersInfoResp, error) {
	groupID := req.GetGroupID()
	userIDs := req.GetUserIDs()

	if groupID == "" || len(userIDs) == 0 {
		return &pbgroup.GetGroupMembersInfoResp{}, nil
	}

	var members []*model.GroupMember
	for _, userID := range userIDs {
		member, err := l.svcCtx.GroupModel.FindMember(ctx, groupID, userID)
		if err != nil {
			l.Errorf("find member failed, groupID: %s, userID: %s, err: %v", groupID, userID, err)
			continue
		}
		if member != nil {
			members = append(members, member)
		}
	}
	l.fillMemberUserInfo(ctx, members)

	var memberInfos []*sdkws.GroupMemberFullInfo
	for _, member := range members {
		memberInfos = append(memberInfos, mconvert.ModelToPbGroupMemberInfo(member))
	}

	return &pbgroup.GetGroupMembersInfoResp{
		Members: memberInfos,
	}, nil
}

func (l *Logic) GetJoinedGroupList(ctx context.Context, req *pbgroup.GetJoinedGroupListReq) (*pbgroup.GetJoinedGroupListResp, error) {
	userID := req.GetFromUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}

	members, err := l.svcCtx.GroupModel.FindMembersByUser(ctx, userID)
	if err != nil {
		l.Errorf("find members by user failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	groupIDs := make([]string, 0, len(members))
	seen := make(map[string]bool)
	for _, member := range members {
		if !seen[member.GroupID] {
			seen[member.GroupID] = true
			groupIDs = append(groupIDs, member.GroupID)
		}
	}

	groups, err := l.svcCtx.GroupModel.FindGroupsByIDs(ctx, groupIDs)
	if err != nil {
		l.Errorf("find groups by ids failed, groupIDs: %v, err: %v", groupIDs, err)
		return nil, err
	}

	var groupInfos []*sdkws.GroupInfo
	for _, group := range groups {
		groupInfos = append(groupInfos, mconvert.ModelToPbGroupInfo(group))
	}

	return &pbgroup.GetJoinedGroupListResp{
		Total:  uint32(len(groupInfos)),
		Groups: groupInfos,
	}, nil
}

func (l *Logic) GetGroupMemberUserIDs(ctx context.Context, req *pbgroup.GetGroupMemberUserIDsReq) (*pbgroup.GetGroupMemberUserIDsResp, error) {
	groupID := req.GetGroupID()
	if groupID == "" {
		return nil, errx.ArgsError.Wrap("groupID is required")
	}

	userIDs, err := l.svcCtx.GroupModel.FindMemberIDsByGroup(ctx, groupID)
	if err != nil {
		l.Errorf("find member ids by group failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}

	return &pbgroup.GetGroupMemberUserIDsResp{
		UserIDs: userIDs,
	}, nil
}

func (l *Logic) GetUserInGroupMembers(ctx context.Context, req *pbgroup.GetUserInGroupMembersReq) (*pbgroup.GetUserInGroupMembersResp, error) {
	userID := req.GetUserID()
	groupIDs := req.GetGroupIDs()

	if userID == "" || len(groupIDs) == 0 {
		return &pbgroup.GetUserInGroupMembersResp{}, nil
	}

	var memberInfos []*sdkws.GroupMemberFullInfo
	for _, groupID := range groupIDs {
		member, err := l.svcCtx.GroupModel.FindMember(ctx, groupID, userID)
		if err != nil {
			l.Errorf("find member failed, groupID: %s, userID: %s, err: %v", groupID, userID, err)
			continue
		}
		if member != nil {
			memberInfos = append(memberInfos, mconvert.ModelToPbGroupMemberInfo(member))
		}
	}

	return &pbgroup.GetUserInGroupMembersResp{
		Members: memberInfos,
	}, nil
}

// ==================== 成员操作 ====================

// freezeConversationMaxSeq 冻结用户在群会话中的可见消息上界（退群/被踢时调用）。
// 冻结后 pullMessage/未读数均以该值为上界（见 sequser.EffectiveMaxSeq）。
// 失败只记日志不回滚：成员关系已变更，seq 边界允许少量偏差。
func (l *Logic) freezeConversationMaxSeq(ctx context.Context, groupID string, userIDs []string) {
	if len(userIDs) == 0 {
		return
	}
	conversationID := msgprocessor.GetConversationIDBySessionType(constant.ReadGroupChatType, groupID)
	maxSeqResp, err := l.svcCtx.MsgService.GetConversationMaxSeq(ctx, &pbmsg.GetConversationMaxSeqReq{
		ConversationID: conversationID,
	})
	if err != nil {
		l.Errorf("get conversation max seq failed, groupID: %s, err: %v", groupID, err)
		return
	}
	if maxSeqResp.GetMaxSeq() <= 0 {
		return
	}
	if _, err := l.svcCtx.MsgService.SetUserConversationMaxSeq(ctx, &pbmsg.SetUserConversationMaxSeqReq{
		OwnerUserID:    userIDs,
		ConversationID: conversationID,
		MaxSeq:         maxSeqResp.GetMaxSeq(),
	}); err != nil {
		l.Errorf("freeze user conversation max seq failed, groupID: %s, userIDs: %v, err: %v", groupID, userIDs, err)
	}
}

// resetConversationMaxSeq 解冻用户在群会话中的可见消息上界（入群/被邀请时调用），
// MaxSeq 置 0 表示无限制，可见上界跟随会话增长（见 sequser.EffectiveMaxSeq）。
// 重新入群必须调用，否则用户会被冻结在退群/被踢时的旧 seq 上。
func (l *Logic) resetConversationMaxSeq(ctx context.Context, groupID string, userIDs []string) {
	if len(userIDs) == 0 {
		return
	}
	conversationID := msgprocessor.GetConversationIDBySessionType(constant.ReadGroupChatType, groupID)
	if _, err := l.svcCtx.MsgService.SetUserConversationMaxSeq(ctx, &pbmsg.SetUserConversationMaxSeqReq{
		OwnerUserID:    userIDs,
		ConversationID: conversationID,
		MaxSeq:         0,
	}); err != nil {
		l.Errorf("reset user conversation max seq failed, groupID: %s, userIDs: %v, err: %v", groupID, userIDs, err)
	}
}

// markGroupConversationGone 成员离开群（退群/被踢）或群解散时保留会话作为只读历史。
// 通过会话服务 SetConversationGroupStatus 写入会话级状态字段（内部写版本日志 Update 并推 1300），
// 该用户的其他登录端通过会话增量同步即可收敛，宿主直接读取会话的 groupStatus，
// 不需要解析扩展字段，也不再向 sn_ 收件箱自投递业务通知。
func (l *Logic) markGroupConversationGone(ctx context.Context, userID, groupID string, status pbconv.GroupStatus) {
	conversationID := msgprocessor.GetConversationIDBySessionType(constant.ReadGroupChatType, groupID)
	if conversationID == "" || userID == "" {
		return
	}
	// 会话服务要求本人或管理员，这里以目标用户身份调用（与冻结/解冻同一约定）
	ctx = mcontext.SetOpUserIDInContext(ctx, userID)
	_, err := l.svcCtx.ConvService.SetConversationGroupStatus(ctx, &pbconv.SetConversationGroupStatusReq{
		ConversationID: conversationID,
		OwnerUserIDs:   []string{userID},
		GroupStatus:    status,
	})
	if err != nil {
		l.Errorf("set conversation group status failed, userID: %s, conv: %s, status: %d, err: %v",
			userID, conversationID, int32(status), err)
	}
}

// clearGroupConversationGone 重新入群（申请通过/被邀请）时把会话状态复位为正常。
func (l *Logic) clearGroupConversationGone(ctx context.Context, userID, groupID string) {
	l.markGroupConversationGone(ctx, userID, groupID, pbconv.GroupStatus_GROUP_STATUS_NORMAL)
}

func (l *Logic) JoinGroup(ctx context.Context, req *pbgroup.JoinGroupReq) (*pbgroup.JoinGroupResp, error) {
	groupID := req.GetGroupID()
	if groupID == "" {
		return nil, errx.ArgsError.Wrap("groupID is required")
	}

	group, err := l.requireGroupNotDismissed(ctx, groupID)
	if err != nil {
		return nil, err
	}

	memberID := req.GetInviterUserID()
	userResp, err := l.svcCtx.UserService.GetDesignateUsers(ctx, &pbuser.GetDesignateUsersReq{
		UserIDs: []string{memberID},
	})
	if err != nil {
		logx.Errorf("get designate users failed, userID: %s, err: %v", memberID, err)
		return nil, err
	}
	if len(userResp.GetUsersInfo()) == 0 {
		logx.Errorf("get designate users failed, userID: %s, err: user not found", memberID)
		return nil, errx.UserIDNotFoundError
	}
	joinUser := userResp.GetUsersInfo()[0]

	isMember, err := l.svcCtx.GroupModel.IsMember(ctx, groupID, memberID)
	if err != nil {
		l.Errorf("check is member failed, groupID: %s, userID: %s, err: %v", groupID, memberID, err)
		return nil, err
	}
	if isMember {
		return nil, errx.ArgsError.Wrap("already a member")
	}

	now := timex.Now()
	if group.NeedVerification == constant.Directly {
		member := &model.GroupMember{
			GroupID:        groupID,
			UserID:         memberID,
			RoleLevel:      constant.GroupOrdinaryUsers,
			Nickname:       joinUser.Nickname,
			FaceURL:        joinUser.FaceURL,
			JoinTime:       now,
			JoinSource:     int(req.GetJoinSource()),
			OperatorUserID: mcontext.GetOpUserIDFromContext(ctx),
			Extra:          req.GetEx(),
			UpdatedAt:      now,
		}

		if err := l.svcCtx.GroupModel.InsertMember(ctx, member); err != nil {
			l.Errorf("insert member failed, groupID: %s, userID: %s, err: %v", groupID, memberID, err)
			return nil, err
		}

		if err := l.svcCtx.GroupModel.IncrMemberCount(ctx, groupID, 1); err != nil {
			l.Errorf("incr member count failed, groupID: %s, err: %v", groupID, err)
			return nil, err
		}

		// 存量成员的群实体（memberCount）已变化：推进其 JoinGroupDID(Update)，
		// 否则其 joinGroups 增量感知不到新成员，会话标题旁的人数与成员列表双双过期
		if memberIDs, err := l.svcCtx.GroupModel.FindMemberIDsByGroup(ctx, groupID); err == nil {
			dids := make([]string, 0, len(memberIDs))
			for _, id := range memberIDs {
				if id == memberID {
					continue
				}
				dids = append(dids, model.JoinGroupDID(id))
			}
			if len(dids) > 0 {
				if err := l.svcCtx.VersionLogModel.IncrVersionLogBatchDIDs(ctx, dids, groupID, model.VersionStateUpdate); err != nil {
					l.Errorf("incr version log for existing members join group update failed, groupID: %s, err: %v", groupID, err)
				}
			}
		}

		// 解冻可见消息上界（重新入群场景必须重置，否则被冻结在旧 seq）
		l.resetConversationMaxSeq(ctx, groupID, []string{memberID})
		// 清除会话上的退群/解散标记，恢复为正常群会话
		l.clearGroupConversationGone(ctx, memberID, groupID)

		// version
		groupVersionLog, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, groupID, memberID, model.VersionStateInsert)
		if err != nil {
			l.Errorf("incr version log for member insert failed, groupID: %s, userID: %s, err: %v", groupID, memberID, err)
			return nil, err
		}
		_, err = l.svcCtx.VersionLogModel.IncrVersionLog(ctx, model.JoinGroupDID(memberID), groupID, model.VersionStateInsert)
		if err != nil {
			l.Errorf("incr version log for member insert failed, groupID: %s, userID: %s, err: %v", groupID, memberID, err)
			return nil, err
		}
		// send notification
		l.svcCtx.NotificationSender.MemberEnterNotification(ctx, group, member, uint64(groupVersionLog.Version), groupVersionLog.ID.String())
	} else {
		var isInsert bool
		applyReq, err := l.svcCtx.RequestModel.FindGroupRequest(ctx, memberID, groupID)
		if err != nil {
			if errors.Is(err, reqModel.ErrGroupRequestNotFound) {
				isInsert = true
			} else {
				l.Errorf("find group request failed, groupID: %s, userID: %s, err: %v", groupID, memberID, err)
				return nil, err
			}
		}
		if isInsert {
			request := &model.GroupRequest{
				UserID:     memberID,
				ReqMsg:     req.ReqMessage,
				GroupID:    req.GroupID,
				JoinSource: int(req.GetJoinSource()),
				ReqTime:    timex.Now(),
				HandleTime: now,
				Extra:      req.GetEx(),
			}
			err = l.svcCtx.RequestModel.InsertGroupRequest(ctx, request)
			if err != nil {
				l.Errorf("insert group request failed, groupID: %s, userID: %s, err: %v", groupID, memberID, err)
				return nil, err
			}
		} else {
			applyReq.ReqTime = now
			applyReq.HandleResult = 0
			if err := l.svcCtx.RequestModel.UpsertGroupRequest(ctx, applyReq); err != nil {
				l.Errorf("upsert group request failed, groupID: %s, userID: %s, err: %v", groupID, memberID, err)
				return nil, err
			}
		}
		// send notification
		l.svcCtx.NotificationSender.ApplyJoinGroupNotification(ctx, group, joinUser, applyReq)
	}

	return &pbgroup.JoinGroupResp{}, nil
}

func (l *Logic) QuitGroup(ctx context.Context, req *pbgroup.QuitGroupReq) (*pbgroup.QuitGroupResp, error) {
	groupID := req.GetGroupID()
	userID := req.GetUserID()

	if groupID == "" || userID == "" {
		return nil, errx.ArgsError.Wrap("groupID and userID are required")
	}
	// 只能退自己（IM 管理员可代操作）：a2r 只按 body 绑定 UserID，不校验 token，
	// 缺少此校验时任何登录用户都能替他人退群。
	if err := l.requireSelfOrAdmin(userID); err != nil {
		return nil, err
	}

	group, err := l.requireGroupNotDismissed(ctx, groupID)
	if err != nil {
		return nil, err
	}

	member, err := l.svcCtx.GroupModel.FindMember(ctx, groupID, userID)
	if err != nil {
		l.Errorf("find member failed, groupID: %s, userID: %s, err: %v", groupID, userID, err)
		return nil, err
	}
	if member.UserID == group.OwnerUserID {
		return nil, errx.ArgsError.Wrap("owner cannot quit group")
	}

	if err := l.svcCtx.GroupModel.DeleteMember(ctx, groupID, userID); err != nil {
		l.Errorf("delete member failed, groupID: %s, userID: %s, err: %v", groupID, userID, err)
		return nil, err
	}

	if err := l.svcCtx.GroupModel.IncrMemberCount(ctx, groupID, -1); err != nil {
		l.Errorf("incr member count failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}

	// 退群后冻结可见消息上界，之后的消息对该用户不可见
	l.freezeConversationMaxSeq(ctx, groupID, []string{userID})

	groupVersionLog, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, groupID, userID, model.VersionStateDelete)
	if err != nil {
		l.Errorf("incr version log for member delete failed, groupID: %s, userID: %s, err: %v", groupID, userID, err)
	}
	if _, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, model.JoinGroupDID(userID), groupID, model.VersionStateDelete); err != nil {
		l.Errorf("incr version log for member delete failed, groupID: %s, userID: %s, err: %v", groupID, userID, err)
	}
	// 剩余成员的群实体（memberCount）已变化：推进其 JoinGroupDID(Update)，
	// 否则其成员列表缓存感知不到退群者的移除
	if remainIDs, err := l.svcCtx.GroupModel.FindMemberIDsByGroup(ctx, groupID); err == nil && len(remainIDs) > 0 {
		dids := make([]string, 0, len(remainIDs))
		for _, id := range remainIDs {
			dids = append(dids, model.JoinGroupDID(id))
		}
		if err := l.svcCtx.VersionLogModel.IncrVersionLogBatchDIDs(ctx, dids, groupID, model.VersionStateUpdate); err != nil {
			l.Errorf("incr version log for remaining members join group update failed, groupID: %s, err: %v", groupID, err)
		}
	}

	// 保留会话作为只读历史：标记"已退群"并推会话变更，其他登录端据此收敛
	l.markGroupConversationGone(ctx, userID, groupID, pbconv.GroupStatus_GROUP_STATUS_QUIT)

	l.svcCtx.NotificationSender.MemberQuitNotification(ctx, group, member, uint64(groupVersionLog.Version), groupVersionLog.ID.String())

	return &pbgroup.QuitGroupResp{}, nil
}

func (l *Logic) InviteUserToGroup(ctx context.Context, req *pbgroup.InviteUserToGroupReq) (*pbgroup.InviteUserToGroupResp, error) {
	groupID := req.GetGroupID()
	iUserIDs := req.GetInvitedUserIDs()

	if groupID == "" || len(iUserIDs) == 0 {
		return nil, errx.ArgsError.Wrap("groupID and invitedUserIDs are required")
	}

	opUserID, _, err := l.requireGroupAdmin(ctx, groupID)
	if err != nil {
		return nil, err
	}

	group, err := l.requireGroupNotDismissed(ctx, groupID)
	if err != nil {
		return nil, err
	}

	// check user is valid
	usersResp, err := l.svcCtx.UserService.GetDesignateUsers(ctx, &pbuser.GetDesignateUsersReq{UserIDs: iUserIDs})
	if err != nil {
		l.Errorf("get users failed, err: %v", err)
		return nil, err
	}
	invitedUserIDs := make([]string, 0, len(usersResp.GetUsersInfo()))
	invitedUserMap := make(map[string]*sdkws.UserInfo, len(usersResp.GetUsersInfo()))
	for _, user := range usersResp.GetUsersInfo() {
		if user == nil {
			continue
		}
		invitedUserIDs = append(invitedUserIDs, user.UserID)
		invitedUserMap[user.UserID] = user
	}

	inviterUser, err := l.svcCtx.GroupModel.FindMember(ctx, groupID, opUserID)
	if err != nil {
		if errors.Is(err, groupModel.ErrGroupMemberNotFound) {
			return nil, errx.NotInGroupYetError.Wrap("inviter user not found")
		}
		l.Errorf("find member failed, groupID: %s, userID: %s, err: %v", groupID, opUserID, err)
		return nil, err
	}

	needVerification := group.NeedVerification == constant.AllNeedVerification
	now := timex.Now()
	var members []*model.GroupMember
	var requests []*model.GroupRequest

	for _, userID := range invitedUserIDs {
		isMember, err2 := l.svcCtx.GroupModel.IsMember(ctx, groupID, userID)
		if err2 != nil {
			l.Errorf("check is member failed, groupID: %s, userID: %s, err: %v", groupID, userID, err2)
			return nil, err2
		}
		if isMember {
			continue
		}

		if needVerification {
			requests = append(requests, &model.GroupRequest{
				UserID:        userID,
				GroupID:       groupID,
				GroupName:     group.GroupName,
				GroupFaceURL:  group.FaceURL,
				HandleResult:  0,
				ReqMsg:        req.GetReason(),
				ReqTime:       now,
				JoinSource:    constant.JoinByInvitation,
				InviterUserID: opUserID,
			})
		} else {
			invitedUser := invitedUserMap[userID]
			member := &model.GroupMember{
				GroupID:        groupID,
				UserID:         userID,
				RoleLevel:      constant.GroupOrdinaryUsers,
				JoinTime:       now,
				JoinSource:     constant.JoinByInvitation,
				OperatorUserID: opUserID,
				InviterUserID:  opUserID,
				UpdatedAt:      now,
			}
			if invitedUser != nil {
				member.Nickname = invitedUser.Nickname
				member.FaceURL = invitedUser.FaceURL
			}
			members = append(members, member)
		}
	}

	if len(members) > 0 {
		// 邀请前的存量成员（成员数变化会改变其群实体，需推进其 JoinGroupDID 走增量）
		oldMemberIDs, _ := l.svcCtx.GroupModel.FindMemberIDsByGroup(ctx, groupID)

		if err := l.svcCtx.GroupModel.InsertMembers(ctx, members); err != nil {
			l.Errorf("insert members failed, groupID: %s, err: %v", groupID, err)
			return nil, err
		}
		if err := l.svcCtx.GroupModel.IncrMemberCount(ctx, groupID, len(members)); err != nil {
			l.Errorf("incr member count failed, groupID: %s, err: %v", groupID, err)
			return nil, err
		}

		userIDs := make([]string, 0, len(members))
		for _, member := range members {
			userIDs = append(userIDs, member.UserID)
		}

		// 解冻可见消息上界（被邀请者可能曾退群/被踢，MaxSeq 处于冻结状态）
		l.resetConversationMaxSeq(ctx, groupID, userIDs)
		// 清除会话上的退群/解散标记，恢复为正常群会话
		for _, userID := range userIDs {
			l.clearGroupConversationGone(ctx, userID, groupID)
		}

		groupVersionLog, err := l.svcCtx.VersionLogModel.IncrVersionLogBatch(ctx, groupID, userIDs, model.VersionStateInsert)
		if err != nil {
			l.Errorf("incr version log batch for member insert failed, groupID: %s, err: %v", groupID, err)
			return nil, err
		}
		// 同步推进被邀请者"已加入的群"版本（JoinGroupDID 维度），
		// 否则除群内通知外，被邀请者 get_incremental_join_groups 感知不到该群
		for _, userID := range userIDs {
			if _, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, model.JoinGroupDID(userID), groupID, model.VersionStateInsert); err != nil {
				l.Errorf("incr version log for join group insert failed, userID: %s, groupID: %s, err: %v", userID, groupID, err)
			}
		}
		// 存量成员的群实体（memberCount）已变化：推进其 JoinGroupDID(Update)，
		// 否则其 joinGroups 增量永远感知不到新成员，群信息与成员列表双双过期
		if len(oldMemberIDs) > 0 {
			dids := make([]string, 0, len(oldMemberIDs))
			for _, id := range oldMemberIDs {
				dids = append(dids, model.JoinGroupDID(id))
			}
			if err := l.svcCtx.VersionLogModel.IncrVersionLogBatchDIDs(ctx, dids, groupID, model.VersionStateUpdate); err != nil {
				l.Errorf("incr version log for existing members join group update failed, groupID: %s, err: %v", groupID, err)
			}
		}
		l.svcCtx.NotificationSender.InviteGroupMemberNotification(ctx, group, inviterUser, members, uint64(groupVersionLog.Version), groupVersionLog.ID.String())
	}

	if len(requests) > 0 {
		for _, req := range requests {
			if err := l.svcCtx.RequestModel.InsertGroupRequest(ctx, req); err != nil {
				l.Errorf("insert group request failed, groupID: %s, userID: %s, err: %v", groupID, req.UserID, err)
				return nil, err
			}
		}
		getUsersResp, _ := l.svcCtx.UserService.GetDesignateUsers(ctx, &pbuser.GetDesignateUsersReq{UserIDs: invitedUserIDs})
		for _, userInfo := range getUsersResp.GetUsersInfo() {
			l.svcCtx.NotificationSender.ApplyJoinGroupNotification(ctx, group, userInfo, &model.GroupRequest{
				UserID:        userInfo.UserID,
				GroupID:       groupID,
				GroupName:     group.GroupName,
				GroupFaceURL:  group.FaceURL,
				HandleResult:  0,
				ReqMsg:        req.GetReason(),
				ReqTime:       now,
				JoinSource:    constant.JoinByInvitation,
				InviterUserID: inviterUser.UserID,
			})
		}
	}

	return &pbgroup.InviteUserToGroupResp{}, nil
}

func (l *Logic) KickGroupMember(ctx context.Context, req *pbgroup.KickGroupMemberReq) (*pbgroup.KickGroupMemberResp, error) {
	groupID := req.GetGroupID()
	userIDs := req.GetKickedUserIDs()

	if groupID == "" || len(userIDs) == 0 {
		return nil, errx.ArgsError.Wrap("groupID and kickedUserIDs are required")
	}
	group, err := l.requireGroupNotDismissed(ctx, groupID)
	if err != nil {
		return nil, err
	}

	opUserID, roleLevel, err := l.requireGroupAdmin(ctx, groupID)
	if err != nil {
		return nil, err
	}

	var kickedUserIDs []string
	kickedMembers, err := l.svcCtx.GroupModel.FindMembersByIDs(ctx, groupID, userIDs)
	if err != nil {
		l.Errorf("find members failed, groupID: %s, kickedUserIDs: %v, err: %v", groupID, userIDs, err)
		return nil, err
	}
	for _, member := range kickedMembers {
		kickedUserIDs = append(kickedUserIDs, member.UserID)
	}
	switch roleLevel {
	case constant.GroupOwner:
		for _, userID := range kickedUserIDs {
			if userID == opUserID {
				return nil, errx.ArgsError.Wrap("owner cannot be kicked")
			}
		}
	case constant.GroupAdmin:
		// 检测是否有成员是群主或群管理员
		for _, member := range kickedMembers {
			if member.RoleLevel == constant.GroupOwner || member.RoleLevel == constant.GroupAdmin {
				return nil, errx.ArgsError.Wrap("owner or admin cannot be kicked")
			}
		}
	}

	kickedUserIDs = make([]string, 0, len(kickedMembers))
	for _, member := range kickedMembers {
		kickedUserIDs = append(kickedUserIDs, member.UserID)
	}

	if err := l.svcCtx.GroupModel.DeleteMembers(ctx, groupID, kickedUserIDs); err != nil {
		l.Errorf("delete members failed, groupID: %s, kickedUserIDs: %v, err: %v", groupID, kickedUserIDs, err)
		return nil, err
	}

	if err := l.svcCtx.GroupModel.IncrMemberCount(ctx, groupID, -len(kickedUserIDs)); err != nil {
		l.Errorf("incr member count failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}

	// 被踢后冻结可见消息上界，之后的消息对被踢者不可见
	l.freezeConversationMaxSeq(ctx, groupID, kickedUserIDs)

	if len(kickedUserIDs) > 0 {
		groupVersionLog, err := l.svcCtx.VersionLogModel.IncrVersionLogBatch(ctx, groupID, kickedUserIDs, model.VersionStateDelete)
		if err != nil {
			l.Errorf("incr version log batch for member delete failed, groupID: %s, err: %v", groupID, err)
			return nil, err
		}
		for _, userID := range kickedUserIDs {
			if _, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, model.JoinGroupDID(userID), groupID, model.VersionStateDelete); err != nil {
				l.Errorf("incr version log for member delete failed, groupID: %s, userID: %s, err: %v", groupID, userID, err)
			}
		}
		// 剩余成员的群实体（memberCount）已变化：推进其 JoinGroupDID(Update)，
		// 否则其成员列表缓存感知不到被踢者的移除
		if remainIDs, err := l.svcCtx.GroupModel.FindMemberIDsByGroup(ctx, groupID); err == nil && len(remainIDs) > 0 {
			dids := make([]string, 0, len(remainIDs))
			for _, id := range remainIDs {
				dids = append(dids, model.JoinGroupDID(id))
			}
			if err := l.svcCtx.VersionLogModel.IncrVersionLogBatchDIDs(ctx, dids, groupID, model.VersionStateUpdate); err != nil {
				l.Errorf("incr version log for remaining members join group update failed, groupID: %s, err: %v", groupID, err)
			}
		}
		// 保留会话作为只读历史：被踢者会话标记"已退群"并推会话变更
		for _, userID := range kickedUserIDs {
			l.markGroupConversationGone(ctx, userID, groupID, pbconv.GroupStatus_GROUP_STATUS_QUIT)
		}
		l.svcCtx.NotificationSender.MemberKickedNotification(ctx, group, kickedMembers, uint64(groupVersionLog.Version), groupVersionLog.ID.String())
	}

	return &pbgroup.KickGroupMemberResp{}, nil
}

func (l *Logic) TransferGroupOwner(ctx context.Context, req *pbgroup.TransferGroupOwnerReq) (*pbgroup.TransferGroupOwnerResp, error) {
	groupID := req.GetGroupID()
	oldOwnerUserID := req.GetOldOwnerUserID()
	newOwnerUserID := req.GetNewOwnerUserID()
	now := timex.Now()

	if groupID == "" || oldOwnerUserID == "" || newOwnerUserID == "" {
		return nil, errx.ArgsError.Wrap("groupID, oldOwnerUserID and newOwnerUserID are required")
	}

	isSuperAdmin := false
	opUserID, _, err := l.requireGroupOwner(ctx, groupID)
	if err != nil {
		isSuperAdmin = l.isSuperAdmin(opUserID)
		if !isSuperAdmin {
			return nil, err
		}
	}
	if opUserID != oldOwnerUserID && !isSuperAdmin {
		return nil, errx.NoPermissionError
	}

	group, err := l.requireGroupNotDismissed(ctx, groupID)
	if err != nil {
		return nil, err
	}

	// members
	members, err := l.svcCtx.GroupModel.FindMembersByIDs(ctx, groupID, []string{oldOwnerUserID, newOwnerUserID})
	if err != nil || len(members) != 2 {
		l.Errorf("find members failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}
	oldGroupOwner := members[0]
	newGroupOwner := members[1]
	if oldGroupOwner.UserID != oldOwnerUserID || newGroupOwner.UserID != newOwnerUserID {
		oldGroupOwner, newGroupOwner = newGroupOwner, oldGroupOwner
	}

	if err := l.svcCtx.GroupModel.UpdateGroupEx(ctx, groupID, map[string]any{
		"owner_user_id": newOwnerUserID,
		"updated_at":    now,
	}); err != nil {
		l.Errorf("update group owner failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}

	if err := l.svcCtx.GroupModel.UpdateMember(ctx, groupID, oldOwnerUserID, map[string]any{
		"role_level": constant.GroupAdmin,
		"updated_at": now,
	}); err != nil {
		l.Errorf("update old owner role failed, groupID: %s, userID: %s, err: %v", groupID, oldOwnerUserID, err)
		return nil, err
	}

	if err := l.svcCtx.GroupModel.UpdateMember(ctx, groupID, newOwnerUserID, map[string]any{
		"role_level": constant.GroupOwner,
		"updated_at": now,
	}); err != nil {
		l.Errorf("update new owner role failed, groupID: %s, userID: %s, err: %v", groupID, newOwnerUserID, err)
		return nil, err
	}

	sortEIDs := []string{model.VersionGroupChangeID, model.VersionSortChangeID, oldOwnerUserID, newOwnerUserID}
	groupVersionLog, err := l.svcCtx.VersionLogModel.IncrVersionLogBatch(ctx, groupID, sortEIDs, model.VersionStateUpdate)
	if err != nil {
		l.Errorf("incr version log batch for transfer owner failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}

	// 群主变更属于群实体变更：推进全体成员 JoinGroupDID(Update)，
	// 否则各端 joinGroups 增量感知不到 owner 变化（本地缓存群主过期）
	if memberIDs, err := l.svcCtx.GroupModel.FindMemberIDsByGroup(ctx, groupID); err == nil && len(memberIDs) > 0 {
		dids := make([]string, 0, len(memberIDs))
		for _, id := range memberIDs {
			dids = append(dids, model.JoinGroupDID(id))
		}
		if err := l.svcCtx.VersionLogModel.IncrVersionLogBatchDIDs(ctx, dids, groupID, model.VersionStateUpdate); err != nil {
			l.Errorf("incr version log for members join group update failed, groupID: %s, err: %v", groupID, err)
		}
	}

	l.svcCtx.NotificationSender.GroupOwnerTransferredNotification(ctx, group, oldGroupOwner, newGroupOwner, uint64(groupVersionLog.Version), groupVersionLog.ID.String())

	return &pbgroup.TransferGroupOwnerResp{}, nil
}

// ==================== 群组操作 ====================

func (l *Logic) DismissGroup(ctx context.Context, req *pbgroup.DismissGroupReq) (*pbgroup.DismissGroupResp, error) {
	groupID := req.GetGroupID()
	if groupID == "" {
		return nil, errx.ArgsError.Wrap("groupID is required")
	}

	_, _, err := l.requireGroupOwner(ctx, groupID)
	if err != nil {
		return nil, err
	}

	group, err := l.requireGroupNotDismissed(ctx, groupID)
	if err != nil {
		return nil, err
	}

	groupOwner, err := l.svcCtx.GroupModel.FindMember(ctx, groupID, group.OwnerUserID)
	if err != nil {
		l.Errorf("find group owner failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}

	if err := l.svcCtx.GroupModel.UpdateGroupEx(ctx, groupID, map[string]any{
		"status":     constant.GroupStatusDismissed,
		"updated_at": timex.Now(),
	}); err != nil {
		l.Errorf("update group status failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}
	// 同步内存中的状态，保证解散通知携带的是最新群状态而非解散前的快照
	group.Status = constant.GroupStatusDismissed

	memberIDs, _ := l.svcCtx.GroupModel.FindMemberIDsByGroup(ctx, groupID)
	if req.GetDeleteMember() {
		_ = l.svcCtx.GroupModel.DeleteMembers(ctx, groupID, memberIDs)
	}
	// 无论是否物理删除成员记录，都要推进各成员"已加入的群"版本，
	// 否则客户端群列表增量同步感知不到群已解散
	for _, userID := range memberIDs {
		if _, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, model.JoinGroupDID(userID), groupID, model.VersionStateDelete); err != nil {
			l.Errorf("incr version log for member delete failed, groupID: %s, userID: %s, err: %v", groupID, userID, err)
		}
	}

	_, err = l.svcCtx.VersionLogModel.IncrVersionLog(ctx, groupID, model.VersionGroupChangeID, model.VersionStateUpdate)
	if err != nil {
		l.Errorf("incr version log for group change failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}

	// 保留会话作为只读历史：全员标记"群已解散"并推会话变更
	for _, userID := range memberIDs {
		l.markGroupConversationGone(ctx, userID, groupID, pbconv.GroupStatus_GROUP_STATUS_DISMISSED)
	}

	l.svcCtx.NotificationSender.GroupDismissedNotification(ctx, group, groupOwner)
	return &pbgroup.DismissGroupResp{}, nil
}

func (l *Logic) MuteGroupMember(ctx context.Context, req *pbgroup.MuteGroupMemberReq) (*pbgroup.MuteGroupMemberResp, error) {
	groupID := req.GetGroupID()
	userID := req.GetUserID()
	mutedSeconds := req.GetMutedSeconds()

	if groupID == "" || userID == "" {
		return nil, errx.ArgsError.Wrap("groupID and userID are required")
	}

	opUserID, roleLevel, err := l.requireGroupAdmin(ctx, groupID)
	if err != nil {
		return nil, err
	}

	group, err := l.requireGroupNotDismissed(ctx, groupID)
	if err != nil {
		return nil, err
	}

	// 检查用户是否在群中
	members, err := l.svcCtx.GroupModel.FindMembersByIDs(ctx, groupID, []string{userID, opUserID})
	if err != nil {
		l.Errorf("find members failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}
	if len(members) != 2 {
		return nil, errx.NotInGroupYetError
	}
	opUser := members[0]
	mutedUser := members[1]
	if opUser.UserID != opUserID {
		opUser, mutedUser = mutedUser, opUser
	}

	switch roleLevel {
	case constant.GroupOwner:
		if mutedUser.UserID == group.OwnerUserID {
			return nil, errx.ArgsError.Wrap("owner cannot be muted")
		}
	case constant.GroupAdmin:
		if mutedUser.RoleLevel != constant.GroupOrdinaryUsers {
			return nil, errx.ArgsError.Wrap("only ordinary users cannot be muted")
		}
	default:
		return nil, errx.NoPermissionError
	}

	now := timex.Now()
	muteEndTime := timex.AddSeconds(now, int(mutedSeconds))
	if err := l.svcCtx.GroupModel.UpdateMember(ctx, groupID, mutedUser.UserID, map[string]any{
		"mute_end_time": muteEndTime,
		"updated_at":    now,
	}); err != nil {
		l.Errorf("mute group member failed, groupID: %s, userID: %s, err: %v", groupID, mutedUser.UserID, err)
		return nil, err
	}
	// mutedUser 是更新前的快照，需回填最新禁言状态，否则客户端按旧值覆盖本地成员信息
	mutedUser.MuteEndTime = muteEndTime
	mutedUser.UpdatedAt = now

	groupVersionLog, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, groupID, mutedUser.UserID, model.VersionStateUpdate)
	if err != nil {
		l.Errorf("incr version log for member update failed, groupID: %s, userID: %s, err: %v", groupID, mutedUser.UserID, err)
		return nil, err
	}
	l.svcCtx.NotificationSender.GroupMemberMutedNotification(ctx, group, opUser, mutedUser, mutedSeconds, uint64(groupVersionLog.Version), groupVersionLog.ID.Hex())

	return &pbgroup.MuteGroupMemberResp{}, nil
}

func (l *Logic) CancelMuteGroupMember(ctx context.Context, req *pbgroup.CancelMuteGroupMemberReq) (*pbgroup.CancelMuteGroupMemberResp, error) {
	groupID := req.GetGroupID()
	userID := req.GetUserID()
	if groupID == "" || userID == "" {
		return nil, errx.ArgsError.Wrap("groupID and userID are required")
	}

	opUserID, _, err := l.requireGroupAdmin(ctx, groupID)
	if err != nil {
		return nil, err
	}

	group, err := l.requireGroupNotDismissed(ctx, groupID)
	if err != nil {
		return nil, err
	}

	// 检查用户是否在群中
	members, err := l.svcCtx.GroupModel.FindMembersByIDs(ctx, groupID, []string{userID, opUserID})
	if err != nil {
		l.Errorf("find members failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}
	if len(members) != 2 {
		return nil, errx.NotInGroupYetError
	}
	opUser := members[0]
	mutedUser := members[1]
	if opUser.UserID != opUserID {
		opUser, mutedUser = mutedUser, opUser
	}

	now := timex.Now()
	if err := l.svcCtx.GroupModel.UpdateMember(ctx, groupID, mutedUser.UserID, map[string]any{
		"mute_end_time": time.Unix(0, 0),
		"updated_at":    now,
	}); err != nil {
		l.Errorf("cancel mute group member failed, groupID: %s, userID: %s, err: %v", groupID, mutedUser.UserID, err)
		return nil, err
	}
	// mutedUser 是更新前的快照，需回填已解禁状态（0 表示未禁言），否则客户端仍显示禁言中
	mutedUser.MuteEndTime = time.Unix(0, 0)
	mutedUser.UpdatedAt = now

	groupVersionLog, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, groupID, mutedUser.UserID, model.VersionStateUpdate)
	if err != nil {
		l.Errorf("incr version log for member update failed, groupID: %s, userID: %s, err: %v", groupID, mutedUser.UserID, err)
		return nil, err
	}
	l.svcCtx.NotificationSender.GroupMemberCancelMutedNotification(ctx, group, opUser, mutedUser, uint64(groupVersionLog.Version), groupVersionLog.ID.Hex())

	return &pbgroup.CancelMuteGroupMemberResp{}, nil
}

func (l *Logic) SetGroupMemberInfo(ctx context.Context, req *pbgroup.SetGroupMemberInfoReq) (*pbgroup.SetGroupMemberInfoResp, error) {
	members := req.GetMembers()
	if len(members) == 0 {
		return &pbgroup.SetGroupMemberInfoResp{}, nil
	}

	// group cache
	groupIDs := make([]string, 0, len(members))
	groupCache := make(map[string]*model.Group)
	for _, member := range members {
		groupIDs = append(groupIDs, member.GetGroupID())
	}
	groups, err := l.svcCtx.GroupModel.FindGroupsByIDs(ctx, groupIDs)
	if err != nil {
		l.Errorf("find groups failed, groupIDs: %v, err: %v", groupIDs, err)
		return nil, err
	}
	for _, group := range groups {
		if group.Status == constant.GroupStatusDismissed {
			continue
		}
		groupCache[group.GroupID] = group
	}

	// group member cache
	opUserID := mcontext.GetOpUserIDFromContext(ctx)
	groupMemberIDs := make(map[string][]string)
	groupMemberCache := make(map[string]*model.GroupMember) // key: groupID-userID
	for _, member := range members {
		groupMemberIDs[member.GetGroupID()] = append(groupMemberIDs[member.GetGroupID()], member.GetUserID())
	}
	for groupID, userIDs := range groupMemberIDs {
		groupMembers, err := l.svcCtx.GroupModel.FindMembersByIDs(ctx, groupID, append(userIDs, opUserID))
		if err != nil {
			l.Errorf("find members failed, groupID: %s, err: %v", groupID, err)
			return nil, err
		}
		for _, m := range groupMembers {
			groupMemberCache[groupID+"-"+m.UserID] = m
		}
	}

	// 是否是超级管理员
	isSuperAdmin := l.requireAdmin() == nil
	for _, member := range members {
		opUser, ok := groupMemberCache[member.GetGroupID()+"-"+opUserID]
		if !ok && !isSuperAdmin {
			continue
		}
		groupMember, ok := groupMemberCache[member.GetGroupID()+"-"+member.GetUserID()]
		if !ok {
			continue
		}
		if !isSuperAdmin && !l.requireGroupPermission(ctx, opUser, groupMember) {
			continue
		}
		group, ok := groupCache[member.GetGroupID()]
		if !ok {
			continue
		}

		updates := make(map[string]any)
		if member.Nickname != nil {
			updates["nickname"] = member.Nickname.GetValue()
		}
		if member.FaceURL != nil {
			updates["face_url"] = member.FaceURL.GetValue()
		}
		if member.RoleLevel != nil {
			updates["role_level"] = member.RoleLevel.GetValue()
		}
		if member.Ex != nil {
			updates["extra"] = member.Ex.GetValue()
		}
		if len(updates) > 0 {
			updates["updated_at"] = timex.Now()
			if err := l.svcCtx.GroupModel.UpdateMember(ctx, member.GetGroupID(), member.GetUserID(), updates); err != nil {
				l.Errorf("update member info failed, groupID: %s, userID: %s, err: %v", member.GetGroupID(), member.GetUserID(), err)
				return nil, err
			}
			// 是否发生角色变更
			roleChanged := member.RoleLevel != nil && int32(groupMember.RoleLevel) != member.RoleLevel.GetValue()

			// 回写内存快照，保证通知携带的是更新后的值而非查询时的旧值；
			// 同一请求内多次命中同一成员时，后续命中看到的也是更新后的值
			if member.Nickname != nil {
				groupMember.Nickname = member.Nickname.GetValue()
			}
			if member.FaceURL != nil {
				groupMember.FaceURL = member.FaceURL.GetValue()
			}
			if member.RoleLevel != nil {
				groupMember.RoleLevel = int(member.RoleLevel.GetValue())
			}
			if member.Ex != nil {
				groupMember.Extra = member.Ex.GetValue()
			}

			// 角色实际变更会影响成员列表排序顺序，成员更新 + 排序变更合并为一次 batch 推进版本（state 均为 Update）；
			// 角色未变更（未传 role_level，或传了但与原值相同）只推进成员版本，不做无意义的排序版本推进
			var groupVersionLog *model.VersionLog
			if roleChanged {
				groupVersionLog, err = l.svcCtx.VersionLogModel.IncrVersionLogBatch(ctx, member.GetGroupID(), []string{member.GetUserID(), model.VersionSortChangeID}, model.VersionStateUpdate)
			} else {
				groupVersionLog, err = l.svcCtx.VersionLogModel.IncrVersionLog(ctx, member.GetGroupID(), member.GetUserID(), model.VersionStateUpdate)
			}
			if err != nil {
				l.Errorf("incr version log for member update failed, groupID: %s, userID: %s, err: %v", member.GetGroupID(), member.GetUserID(), err)
				continue
			}

			// send notification
			if opUser != nil {
				switch {
				case !roleChanged:
					l.svcCtx.NotificationSender.UpdateGroupMemberInfoNotification(ctx, group, opUser, groupMember, uint64(groupVersionLog.GetSortVersion()), uint64(groupVersionLog.Version), groupVersionLog.ID.Hex())
				case member.RoleLevel.GetValue() == constant.GroupAdmin:
					l.svcCtx.NotificationSender.SetGroupAdminNotification(ctx, group, opUser, groupMember, uint64(groupVersionLog.GetSortVersion()), uint64(groupVersionLog.Version), groupVersionLog.ID.Hex())
				default:
					l.svcCtx.NotificationSender.SetToOrdinaryUserNotification(ctx, group, opUser, groupMember, uint64(groupVersionLog.GetSortVersion()), uint64(groupVersionLog.Version), groupVersionLog.ID.Hex())
				}
			}
		}
	}

	return &pbgroup.SetGroupMemberInfoResp{}, nil
}

func (l *Logic) MuteGroup(ctx context.Context, req *pbgroup.MuteGroupReq) (*pbgroup.MuteGroupResp, error) {
	groupID := req.GetGroupID()
	if groupID == "" {
		return nil, errx.ArgsError.Wrap("groupID is required")
	}

	group, err := l.requireGroupNotDismissed(ctx, groupID)
	if err != nil {
		return nil, err
	}
	if group.Status == constant.GroupStatusMuted {
		return &pbgroup.MuteGroupResp{}, nil
	}

	opUserID, _, err := l.requireGroupOwner(ctx, groupID)
	if err != nil {
		return nil, err
	}
	opUser, err := l.svcCtx.GroupModel.FindMember(ctx, groupID, opUserID)
	if err != nil {
		l.Errorf("find member failed, groupID: %s, userID: %s, err: %v", groupID, opUserID, err)
		return nil, err
	}

	// 更新群组状态为禁言
	if err := l.svcCtx.GroupModel.UpdateGroupEx(ctx, groupID, map[string]any{
		"status":     constant.GroupStatusMuted,
		"updated_at": timex.Now(),
	}); err != nil {
		l.Errorf("update group status failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}
	// group 是更新前的快照，需回填最新状态，否则通知载荷中的群状态仍是"未禁言"
	group.Status = constant.GroupStatusMuted

	groupVersionLog, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, groupID, model.VersionGroupChangeID, model.VersionStateUpdate)
	if err != nil {
		l.Errorf("incr version log for group change failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}
	l.svcCtx.NotificationSender.GroupMutedNotification(ctx, group, opUser, uint64(groupVersionLog.Version), groupVersionLog.ID.Hex())

	return &pbgroup.MuteGroupResp{}, nil
}

func (l *Logic) CancelMuteGroup(ctx context.Context, req *pbgroup.CancelMuteGroupReq) (*pbgroup.CancelMuteGroupResp, error) {
	groupID := req.GetGroupID()
	if groupID == "" {
		return nil, errx.ArgsError.Wrap("groupID is required")
	}

	group, err := l.requireGroupNotDismissed(ctx, groupID)
	if err != nil {
		return nil, err
	}
	if group.Status != constant.GroupStatusMuted {
		return &pbgroup.CancelMuteGroupResp{}, nil
	}

	opUserID, _, err := l.requireGroupOwner(ctx, groupID)
	if err != nil {
		return nil, err
	}
	opUser, err := l.svcCtx.GroupModel.FindMember(ctx, groupID, opUserID)
	if err != nil {
		l.Errorf("find member failed, groupID: %s, userID: %s, err: %v", groupID, opUserID, err)
		return nil, err
	}

	// 更新群组状态为正常
	if err := l.svcCtx.GroupModel.UpdateGroupEx(ctx, groupID, map[string]any{
		"status":     constant.GroupOk,
		"updated_at": timex.Now(),
	}); err != nil {
		l.Errorf("update group status failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}
	// group 是更新前的快照，需回填最新状态，否则通知载荷中的群状态仍是"禁言中"
	group.Status = constant.GroupOk

	groupVersionLog, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, groupID, model.VersionGroupChangeID, model.VersionStateUpdate)
	if err != nil {
		l.Errorf("incr version log for group change failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}
	l.svcCtx.NotificationSender.GroupCancelMutedNotification(ctx, group, opUser, uint64(groupVersionLog.Version), groupVersionLog.ID.Hex())

	return &pbgroup.CancelMuteGroupResp{}, nil
}

// ==================== 群组查询 ====================

func (l *Logic) GetGroupAbstractInfo(ctx context.Context, req *pbgroup.GetGroupAbstractInfoReq) (*pbgroup.GetGroupAbstractInfoResp, error) {
	groupIDs := req.GetGroupIDs()
	if len(groupIDs) == 0 {
		return &pbgroup.GetGroupAbstractInfoResp{}, nil
	}

	groups, err := l.svcCtx.GroupModel.FindGroupsByIDs(ctx, groupIDs)
	if err != nil {
		l.Errorf("find groups by ids failed, groupIDs: %v, err: %v", groupIDs, err)
		return nil, err
	}

	var abstractInfos []*pbgroup.GroupAbstractInfo
	for _, group := range groups {
		count, err2 := l.svcCtx.GroupModel.CountMembers(ctx, group.GroupID)
		if err2 != nil {
			l.Errorf("count members failed, groupID: %s, err: %v", group.GroupID, err2)
			count = 0
		}
		abstractInfos = append(abstractInfos, &pbgroup.GroupAbstractInfo{
			GroupID:           group.GroupID,
			GroupMemberNumber: uint32(count),
		})
	}

	return &pbgroup.GetGroupAbstractInfoResp{
		GroupAbstractInfos: abstractInfos,
	}, nil
}

func (l *Logic) GetGroupMembersCMS(ctx context.Context, req *pbgroup.GetGroupMembersCMSReq) (*pbgroup.GetGroupMembersCMSResp, error) {
	if err := l.requireAdmin(); err != nil {
		return nil, err
	}

	groupID := req.GetGroupID()
	if groupID == "" {
		return nil, errx.ArgsError.Wrap("groupID is required")
	}

	members, err := l.svcCtx.GroupModel.FindMembersByGroup(ctx, groupID)
	if err != nil {
		l.Errorf("find members by group failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}
	l.fillMemberUserInfo(ctx, members)

	var memberInfos []*sdkws.GroupMemberFullInfo
	for _, member := range members {
		if req.GetUserName() != "" && !containsKeyword(member.Nickname, req.GetUserName()) {
			continue
		}
		memberInfos = append(memberInfos, mconvert.ModelToPbGroupMemberInfo(member))
	}

	return &pbgroup.GetGroupMembersCMSResp{
		Total:   uint32(len(memberInfos)),
		Members: memberInfos,
	}, nil
}

// ==================== 群组申请 ====================

func (l *Logic) GroupApplicationResponse(ctx context.Context, req *pbgroup.GroupApplicationResponseReq) (*pbgroup.GroupApplicationResponseResp, error) {
	groupID := req.GetGroupID()
	fromUserID := req.GetFromUserID()
	handleResult := req.GetHandleResult()

	if groupID == "" || fromUserID == "" {
		return nil, errx.ArgsError.Wrap("groupID and fromUserID are required")
	}

	group, err := l.requireGroupNotDismissed(ctx, groupID)
	if err != nil {
		return nil, err
	}

	opUserID, _, err := l.requireGroupAdmin(ctx, groupID)
	isSuperAdmin := l.isSuperAdmin(opUserID)
	if err != nil && !isSuperAdmin {
		return nil, err
	}

	opUser, err := l.svcCtx.GroupModel.FindMember(ctx, groupID, opUserID)
	if err != nil && !isSuperAdmin {
		l.Errorf("find member failed, groupID: %s, userID: %s, err: %v", groupID, opUserID, err)
		return nil, err
	}

	request, err := l.svcCtx.RequestModel.FindGroupRequest(ctx, fromUserID, groupID)
	if err != nil {
		l.Errorf("find group request failed, groupID: %s, userID: %s, err: %v", groupID, fromUserID, err)
		return nil, err
	}

	modelHandleResult := constant.GroupResponseAgree
	if handleResult == 2 {
		modelHandleResult = constant.GroupResponseRefuse
	}

	if err := l.svcCtx.RequestModel.HandleGroupRequest(ctx, fromUserID, groupID, opUserID, modelHandleResult, req.GetHandledMsg()); err != nil {
		l.Errorf("handle group request failed, groupID: %s, userID: %s, err: %v", groupID, fromUserID, err)
		return nil, err
	}

	if handleResult == constant.GroupResponseAgree {
		now := timex.Now()
		member := &model.GroupMember{
			GroupID:        groupID,
			UserID:         fromUserID,
			RoleLevel:      constant.GroupOrdinaryUsers,
			JoinTime:       now,
			JoinSource:     request.JoinSource,
			OperatorUserID: opUserID,
			InviterUserID:  request.InviterUserID,
			UpdatedAt:      now,
		}
		l.fillMemberUserInfo(ctx, []*model.GroupMember{member})

		if err := l.svcCtx.GroupModel.InsertMember(ctx, member); err != nil {
			l.Errorf("insert member failed, groupID: %s, userID: %s, err: %v", groupID, fromUserID, err)
			return nil, err
		}

		if err := l.svcCtx.GroupModel.IncrMemberCount(ctx, groupID, 1); err != nil {
			l.Errorf("incr member count failed, groupID: %s, err: %v", groupID, err)
			return nil, err
		}

		// 解冻可见消息上界（申请人可能曾退群/被踢，MaxSeq 处于冻结状态）
		l.resetConversationMaxSeq(ctx, groupID, []string{fromUserID})
		// 清除会话上的退群/解散标记，恢复为正常群会话（与 JoinGroup / InviteUserToGroup 保持一致）
		l.clearGroupConversationGone(ctx, fromUserID, groupID)

		groupVersionLog, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, groupID, fromUserID, model.VersionStateInsert)
		if err != nil {
			l.Errorf("incr version log for member insert failed, groupID: %s, userID: %s, err: %v", groupID, fromUserID, err)
			return nil, err
		}
		// 同步推进申请人"已加入的群"版本（JoinGroupDID 维度），
		// 否则 get_incremental_join_groups 感知不到该群（与 JoinGroup 保持一致）
		if _, err := l.svcCtx.VersionLogModel.IncrVersionLog(ctx, model.JoinGroupDID(fromUserID), groupID, model.VersionStateInsert); err != nil {
			l.Errorf("incr version log for join group insert failed, userID: %s, groupID: %s, err: %v", fromUserID, groupID, err)
		}

		// 存量成员的群实体（memberCount）已变化：推进其 JoinGroupDID(Update)，
		// 否则其 joinGroups 增量感知不到新成员，会话标题旁的人数与成员列表双双过期
		if memberIDs, err := l.svcCtx.GroupModel.FindMemberIDsByGroup(ctx, groupID); err == nil {
			dids := make([]string, 0, len(memberIDs))
			for _, id := range memberIDs {
				if id == fromUserID {
					continue
				}
				dids = append(dids, model.JoinGroupDID(id))
			}
			if len(dids) > 0 {
				if err := l.svcCtx.VersionLogModel.IncrVersionLogBatchDIDs(ctx, dids, groupID, model.VersionStateUpdate); err != nil {
					l.Errorf("incr version log for existing members join group update failed, groupID: %s, err: %v", groupID, err)
				}
			}
		}

		// 通知群内其他成员有新成员加入（申请人此时尚未入群，走下方针对申请人的申请结果通知）
		l.svcCtx.NotificationSender.MemberEnterNotification(ctx, group, member, uint64(groupVersionLog.Version), groupVersionLog.ID.String())

		// 管理员与申请人本人都要通知；opUser 可能为空（超管非群成员），此处转换对 nil 安全
		l.svcCtx.NotificationSender.AcceptGroupApplicationNotification(ctx, group, opUser, fromUserID, req.GetHandledMsg())
	} else {
		l.svcCtx.NotificationSender.RejectGroupApplicationNotification(ctx, group, opUser, fromUserID, req.GetHandledMsg())
	}

	return &pbgroup.GroupApplicationResponseResp{}, nil
}

func (l *Logic) GetGroupApplicationList(ctx context.Context, req *pbgroup.GetGroupApplicationListReq) (*pbgroup.GetGroupApplicationListResp, error) {
	pagination := req.GetPagination()
	page := int64(pagination.GetPageNumber())
	size := int64(pagination.GetShowNumber())

	fromUserID := req.GetFromUserID()
	groupIDs := req.GetGroupIDs()

	// 入群申请只对群主/管理员可见：
	//   - 非系统管理员只能查询自己的视角（fromUserID 必须是自己）；
	//   - 显式指定 groupIDs 时逐个群校验操作者角色，避免普通成员指定 groupID 绕过管理员过滤；
	//   - 未指定 groupIDs 时只保留操作者担任群主/管理员的群。
	opUserID := mcontext.GetOpUserIDFromContext(l.ctx)
	isSuperAdmin := false
	if fromUserID == "" || fromUserID != opUserID {
		if err := l.requireAdmin(); err != nil {
			return nil, err
		}
		isSuperAdmin = true
	}

	if len(groupIDs) == 0 && fromUserID != "" {
		userGroups, err := l.svcCtx.GroupModel.FindMembersByUser(ctx, fromUserID)
		if err != nil {
			l.Errorf("find members by user failed, userID: %s, err: %v", fromUserID, err)
			return nil, err
		}
		for _, member := range userGroups {
			if member.RoleLevel >= constant.GroupAdmin {
				groupIDs = append(groupIDs, member.GroupID)
			}
		}
	} else if !isSuperAdmin {
		for _, groupID := range groupIDs {
			if _, _, err := l.requireGroupAdmin(ctx, groupID); err != nil {
				return nil, err
			}
		}
	}

	handleResults := make([]int, len(req.GetHandleResults()))
	for i, hr := range req.GetHandleResults() {
		handleResults[i] = int(hr)
	}

	total, err := l.svcCtx.RequestModel.CountGroupRequests(ctx, groupIDs, handleResults)
	if err != nil {
		l.Errorf("count group requests failed, err: %v", err)
		return nil, err
	}

	var allRequests []*model.GroupRequest
	for _, groupID := range groupIDs {
		requests, _, err2 := l.svcCtx.RequestModel.FindGroupRequestsByGroup(ctx, groupID, page, size)
		if err2 != nil {
			l.Errorf("find group requests by group failed, groupID: %s, err: %v", groupID, err2)
			continue
		}
		allRequests = append(allRequests, requests...)
	}

	var groupRequests []*sdkws.GroupRequest
	for _, req := range allRequests {
		groupRequests = append(groupRequests, mconvert.ModelToPbGroupRequest(req, nil, nil))
	}

	return &pbgroup.GetGroupApplicationListResp{
		Total:         uint32(total),
		GroupRequests: groupRequests,
	}, nil
}

func (l *Logic) GetGroupApplicationUnhandledCount(ctx context.Context, req *pbgroup.GetGroupApplicationUnhandledCountReq) (*pbgroup.GetGroupApplicationUnhandledCountResp, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}

	groupIDs := make([]string, 0)
	members, err := l.svcCtx.GroupModel.FindMembersByUser(ctx, userID)
	if err != nil {
		l.Errorf("find members by user failed, userID: %s, err: %v", userID, err)
		return nil, err
	}
	for _, member := range members {
		if member.RoleLevel >= constant.GroupAdmin {
			groupIDs = append(groupIDs, member.GroupID)
		}
	}

	count, err := l.svcCtx.RequestModel.CountGroupRequests(ctx, groupIDs, []int{0})
	if err != nil {
		l.Errorf("count unhandled group requests failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	return &pbgroup.GetGroupApplicationUnhandledCountResp{
		Count: count,
	}, nil
}

func (l *Logic) GetUserReqApplicationList(ctx context.Context, req *pbgroup.GetUserReqApplicationListReq) (*pbgroup.GetUserReqApplicationListResp, error) {
	pagination := req.GetPagination()
	page := int64(pagination.GetPageNumber())
	size := int64(pagination.GetShowNumber())

	userID := req.GetUserID()
	requests, total, err := l.svcCtx.RequestModel.FindGroupRequestsByUserAndGroup(ctx, userID, req.GetGroupIDs(), page, size)
	if err != nil {
		l.Errorf("find group requests by user and group failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	var groupRequests []*sdkws.GroupRequest
	for _, req := range requests {
		groupRequests = append(groupRequests, mconvert.ModelToPbGroupRequest(req, nil, nil))
	}

	return &pbgroup.GetUserReqApplicationListResp{
		Total:         uint32(total),
		GroupRequests: groupRequests,
	}, nil
}

func (l *Logic) GetGroupUsersReqApplicationList(ctx context.Context, req *pbgroup.GetGroupUsersReqApplicationListReq) (*pbgroup.GetGroupUsersReqApplicationListResp, error) {
	groupID := req.GetGroupID()
	if groupID == "" {
		return nil, errx.ArgsError.Wrap("groupID is required")
	}

	err := l.requireGroupAdminOrAdmin(ctx, groupID)
	if err != nil {
		return nil, err
	}

	userIDs := req.GetUserIDs()
	var groupRequests []*sdkws.GroupRequest
	var total int64

	if len(userIDs) > 0 {
		for _, userID := range userIDs {
			request, err := l.svcCtx.RequestModel.FindGroupRequest(ctx, userID, groupID)
			if err != nil {
				continue
			}
			groupRequests = append(groupRequests, mconvert.ModelToPbGroupRequest(request, nil, nil))
		}
		total = int64(len(groupRequests))
	} else {
		requests, t, err := l.svcCtx.RequestModel.FindGroupRequestsByGroup(ctx, groupID, 1, 200)
		if err != nil {
			l.Errorf("find group requests by group failed, groupID: %s, err: %v", groupID, err)
			return nil, err
		}
		for _, req := range requests {
			groupRequests = append(groupRequests, mconvert.ModelToPbGroupRequest(req, nil, nil))
		}
		total = t
	}

	return &pbgroup.GetGroupUsersReqApplicationListResp{
		Total:         total,
		GroupRequests: groupRequests,
	}, nil
}

func (l *Logic) GetSpecifiedUserGroupRequestInfo(ctx context.Context, req *pbgroup.GetSpecifiedUserGroupRequestInfoReq) (*pbgroup.GetSpecifiedUserGroupRequestInfoResp, error) {
	userID := req.GetUserID()
	groupID := req.GetGroupID()
	err := l.requireGroupAdminOrAdmin(ctx, groupID)
	if err != nil {
		return nil, err
	}

	if userID == "" || groupID == "" {
		return nil, errx.ArgsError.Wrap("userID and groupID are required")
	}

	request, err := l.svcCtx.RequestModel.FindGroupRequest(ctx, userID, groupID)
	if err != nil {
		l.Errorf("find group request failed, groupID: %s, userID: %s, err: %v", groupID, userID, err)
		return nil, err
	}

	return &pbgroup.GetSpecifiedUserGroupRequestInfoResp{
		Total:         1,
		GroupRequests: []*sdkws.GroupRequest{mconvert.ModelToPbGroupRequest(request, nil, nil)},
	}, nil
}

// ==================== 群组设置 ====================

func (l *Logic) GetGroupMemberRoleLevel(ctx context.Context, req *pbgroup.GetGroupMemberRoleLevelReq) (*pbgroup.GetGroupMemberRoleLevelResp, error) {
	if len(req.GetRoleLevels()) == 0 {
		return nil, errx.ArgsError.Wrap("roleLevels is required")
	}
	err := l.requireGroupAdminOrAdmin(ctx, req.GetGroupID())
	if err != nil {
		return nil, err
	}

	groupMember, err := l.svcCtx.GroupModel.FindMembersByRoleLevels(ctx, req.GetGroupID(), req.GetRoleLevels())
	if err != nil {
		l.Errorf("find group member failed, groupID: %s, roleLevels: %v, err: %v", req.GetGroupID(), req.GetRoleLevels(), err)
		return nil, err
	}

	var groupMembers []*sdkws.GroupMemberFullInfo
	l.fillMemberUserInfo(ctx, groupMember)
	for _, member := range groupMember {
		groupMembers = append(groupMembers, mconvert.ModelToPbGroupMemberInfo(member))
	}
	return &pbgroup.GetGroupMemberRoleLevelResp{
		Members: groupMembers,
	}, nil
}

// ==================== 缓存相关 ====================

func (l *Logic) GetGroupInfoCache(ctx context.Context, req *pbgroup.GetGroupInfoCacheReq) (*pbgroup.GetGroupInfoCacheResp, error) {
	group, err := l.svcCtx.GroupModel.FindGroup(ctx, req.GetGroupID())
	if err != nil {
		l.Errorf("find group failed, groupID: %s, err: %v", req.GetGroupID(), err)
		return nil, err
	}
	return &pbgroup.GetGroupInfoCacheResp{
		GroupInfo: mconvert.ModelToPbGroupInfo(group),
	}, nil
}

func (l *Logic) GetGroupMemberCache(ctx context.Context, req *pbgroup.GetGroupMemberCacheReq) (*pbgroup.GetGroupMemberCacheResp, error) {
	groupMember, err := l.svcCtx.GroupModel.FindMember(ctx, req.GetGroupID(), req.GetGroupMemberID())
	if err != nil {
		l.Errorf("find group member failed, groupID: %s, groupMemberID: %s, err: %v", req.GetGroupID(), req.GetGroupMemberID(), err)
		return nil, err
	}
	l.fillMemberUserInfo(ctx, []*model.GroupMember{groupMember})
	return &pbgroup.GetGroupMemberCacheResp{
		Member: mconvert.ModelToPbGroupMemberInfo(groupMember),
	}, nil
}

func (l *Logic) GroupCreateCount(ctx context.Context, req *pbgroup.GroupCreateCountReq) (*pbgroup.GroupCreateCountResp, error) {
	if err := l.requireAdmin(); err != nil {
		return nil, err
	}

	start := req.GetStart()
	end := req.GetEnd()

	// 统计总群数
	total, err := l.svcCtx.GroupModel.CountGroups(ctx)
	if err != nil {
		l.Errorf("count groups failed, err: %v", err)
		return nil, err
	}

	// 统计开始时间之前的群数
	var before int64
	if start > 0 {
		before, err = l.svcCtx.GroupModel.CountGroupsBefore(ctx, time.Unix(start, 0))
		if err != nil {
			l.Errorf("count groups before failed, err: %v", err)
			return nil, err
		}
	}

	// 统计时间段内每日创建数
	countMap := make(map[string]int64)
	if start > 0 && end > 0 {
		startTime := time.Unix(start, 0)
		endTime := time.Unix(end, 0)
		results, err := l.svcCtx.GroupModel.CountGroupsByTimeRange(ctx, startTime, endTime)
		if err != nil {
			l.Errorf("count groups by time range failed, err: %v", err)
			return nil, err
		}
		for _, r := range results {
			countMap[r.ID] = r.Count
		}
	}

	return &pbgroup.GroupCreateCountResp{
		Total:  total,
		Before: before,
		Count:  countMap,
	}, nil
}

func (l *Logic) NotificationUserInfoUpdate(ctx context.Context, req *pbgroup.NotificationUserInfoUpdateReq) (*pbgroup.NotificationUserInfoUpdateResp, error) {
	return &pbgroup.NotificationUserInfoUpdateResp{}, nil
}

// ==================== 增量同步 ====================
/*
	┌──────────────────────────────────────────────────────────────────────────────┐
	│                          客户端处理阶段                                       │
	└──────────────────────────────────────────────────────────────────────────────┘

	收到响应
					│
					▼
	┌─────────────────────────────────────────────────────┐
	│ 1. 处理 Update 列表                                  │
	│    - 更新本地 user_123 的好友信息                    │
	│                                                     │
	│ 2. 检查 SortVersion                                  │
	│    - if clientSortVersion != resp.SortVersion:      │
	│        重新对好友列表进行排序 (按 is_pinned 等字段)   │
	│        clientSortVersion = resp.SortVersion         │
	└─────────────────────────────────────────────────────┘
*/

// GetIncrementalGroupMember 获取群成员的增量变更。
// DID=groupID。使用 FindChangeLog（全有或全无语义）拉取变更：
//   - 游标不可续用（首同步 / VersionID 不匹配 / 越界 / 超限） → 全量同步
//   - 其余（含游标追平、无变更） → 分类处理 insert/delete/update + 群信息变更
func (l *Logic) GetIncrementalGroupMember(ctx context.Context, req *pbgroup.GetIncrementalGroupMemberReq) (*pbgroup.GetIncrementalGroupMemberResp, error) {
	groupID := req.GetGroupID()
	if groupID == "" {
		return nil, errx.ArgsError.Wrap("groupID is required")
	}
	clientVersion := uint(req.GetVersion())
	clientVersionID := req.GetVersionID()

	// 群是否存在
	group, err := l.requireGroupNotDismissed(ctx, groupID)
	if err != nil {
		return nil, err
	}

	// 群组成员才能获取增量变更
	_, _, err = l.requireGroupRole(ctx, groupID, constant.GroupOrdinaryUsers)
	if err != nil {
		if err = l.requireAdmin(); err != nil {
			return nil, err
		}
	}

	// FindChangeLog：全有或全无（limit=0 不限条数，文档不存在自动初始化并返回空 Logs）
	verLog, err := l.svcCtx.VersionLogModel.FindChangeLog(ctx, groupID, clientVersion, SyncLimit)
	if err != nil {
		l.Errorf("find change log failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}

	// 只有游标不可续用时才回退全量（判定见 model.NeedFullSync）；
	// 游标追平且无变更时 Logs 为空属于“无变更”，返回增量空响应。
	if model.NeedFullSync(clientVersion, clientVersionID, verLog) {
		return l.fullGroupMemberResp(ctx, groupID)
	}

	// 增量同步：分类处理变更日志（FindChangeLog 已在 DB 端过滤 version > clientVersion）
	c := model.ClassifyIncrementalLogs(verLog.Logs)

	resp := &pbgroup.GetIncrementalGroupMemberResp{
		Version:   uint64(verLog.Version),
		VersionID: verLog.ID.Hex(),
		Full:      false,
		Delete:    c.DeleteIDs,
	}
	if c.SortChanged {
		resp.SortVersion = c.SortVersion
	}

	// 拉取新增/更新成员的详情
	fetchIDs := append(append([]string{}, c.InsertIDs...), c.UpdateIDs...)
	if len(fetchIDs) > 0 {
		members, err2 := l.svcCtx.GroupModel.FindMembersByIDs(ctx, groupID, fetchIDs)
		if err2 != nil {
			l.Errorf("find members by ids failed, groupID: %s, ids: %v, err: %v", groupID, fetchIDs, err2)
			return nil, err2
		}
		memberMap := make(map[string]*model.GroupMember, len(members))
		for _, m := range members {
			memberMap[m.UserID] = m
		}
		l.fillMemberUserInfo(ctx, members)
		for _, id := range c.InsertIDs {
			if m, ok := memberMap[id]; ok {
				resp.Insert = append(resp.Insert, mconvert.ModelToPbGroupMemberInfo(m))
			}
		}
		for _, id := range c.UpdateIDs {
			if m, ok := memberMap[id]; ok {
				resp.Update = append(resp.Update, mconvert.ModelToPbGroupMemberInfo(m))
			}
		}
	}

	// 群信息变更：附带最新群信息
	if c.GroupChanged {
		resp.Group = mconvert.ModelToPbGroupInfo(group)
		// group, err2 := l.svcCtx.GroupModel.FindGroup(ctx, groupID)
		// if err2 != nil {
		// 	l.Errorf("find group failed, groupID: %s, err: %v", groupID, err2)
		// } else {
		// 	resp.Group = modelToGroupInfo(group)
		// }
	}

	return resp, nil
}

// fullGroupMemberResp 构造群成员全量同步响应
func (l *Logic) fullGroupMemberResp(ctx context.Context, groupID string) (*pbgroup.GetIncrementalGroupMemberResp, error) {
	members, err := l.svcCtx.GroupModel.FindMembersByGroup(ctx, groupID)
	if err != nil {
		l.Errorf("find members by group failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}
	inserts := make([]*sdkws.GroupMemberFullInfo, 0, len(members))
	l.fillMemberUserInfo(ctx, members)
	for _, m := range members {
		inserts = append(inserts, mconvert.ModelToPbGroupMemberInfo(m))
	}
	var curVersion uint64
	verLog, err2 := l.svcCtx.VersionLogModel.GetVersionLog(ctx, groupID)
	if err2 == nil && verLog != nil {
		curVersion = uint64(verLog.Version)
	}
	return &pbgroup.GetIncrementalGroupMemberResp{
		Version:   curVersion,
		VersionID: verLog.ID.Hex(),
		Full:      true,
		Insert:    inserts,
		// 全量同步：SortVersion = 当前 version，客户端后续据此判断是否还需重新排序
		SortVersion: curVersion,
	}, nil
}

// BatchGetIncrementalGroupMember 批量获取多个群的成员增量变更。
func (l *Logic) BatchGetIncrementalGroupMember(ctx context.Context, req *pbgroup.BatchGetIncrementalGroupMemberReq) (*pbgroup.BatchGetIncrementalGroupMemberResp, error) {
	respList := make(map[string]*pbgroup.GetIncrementalGroupMemberResp, len(req.GetReqList()))
	for _, subReq := range req.GetReqList() {
		if subReq == nil || respList[subReq.GetGroupID()] != nil {
			continue
		}
		subResp, err := l.GetIncrementalGroupMember(ctx, subReq)
		if err != nil {
			l.Errorf("get incremental group member failed, groupID: %s, err: %v", subReq.GetGroupID(), err)
			continue
		}
		respList[subReq.GetGroupID()] = subResp
	}
	return &pbgroup.BatchGetIncrementalGroupMemberResp{
		RespList: respList,
	}, nil
}

// GetIncrementalJoinGroup 获取用户加入群组的增量变更。DID=userID。
// 使用 FindChangeLog（全有或全无语义）拉取变更；游标不可续用时才回退全量。
func (l *Logic) GetIncrementalJoinGroup(ctx context.Context, req *pbgroup.GetIncrementalJoinGroupReq) (*pbgroup.GetIncrementalJoinGroupResp, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}
	clientVersion := uint(req.GetVersion())
	clientVersionID := req.GetVersionID()

	// FindChangeLog：全有或全无
	verLog, err := l.svcCtx.VersionLogModel.FindChangeLog(ctx, model.JoinGroupDID(userID), clientVersion, SyncLimit)
	if err != nil {
		l.Errorf("find change log failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	// 只有游标不可续用时才回退全量（判定见 model.NeedFullSync）；
	// 游标追平且无变更时 Logs 为空属于“无变更”，返回增量空响应。
	if model.NeedFullSync(clientVersion, clientVersionID, verLog) {
		return l.fullJoinGroupResp(ctx, userID)
	}

	// 增量同步：分类处理变更日志
	c := model.ClassifyIncrementalLogs(verLog.Logs)

	resp := &pbgroup.GetIncrementalJoinGroupResp{
		Version:   uint64(verLog.Version),
		VersionID: verLog.ID.Hex(),
		Full:      false,
		Delete:    c.DeleteIDs,
	}

	// 拉取新增/更新群组详情
	fetchIDs := append(append([]string{}, c.InsertIDs...), c.UpdateIDs...)
	if len(fetchIDs) > 0 {
		groups, err2 := l.svcCtx.GroupModel.FindGroupsByIDs(ctx, fetchIDs)
		if err2 != nil {
			l.Errorf("find groups by ids failed, ids: %v, err: %v", fetchIDs, err2)
			return nil, err2
		}
		groupMap := make(map[string]*model.Group, len(groups))
		for _, g := range groups {
			groupMap[g.GroupID] = g
		}
		for _, id := range c.InsertIDs {
			if g, ok := groupMap[id]; ok {
				resp.Insert = append(resp.Insert, mconvert.ModelToPbGroupInfo(g))
			}
		}
		for _, id := range c.UpdateIDs {
			if g, ok := groupMap[id]; ok {
				resp.Update = append(resp.Update, mconvert.ModelToPbGroupInfo(g))
			}
		}
	}

	return resp, nil
}

// fullJoinGroupResp 构造用户加入群的全量同步响应
func (l *Logic) fullJoinGroupResp(ctx context.Context, userID string) (*pbgroup.GetIncrementalJoinGroupResp, error) {
	members, err := l.svcCtx.GroupModel.FindMembersByUser(ctx, userID)
	if err != nil {
		l.Errorf("find members by user failed, userID: %s, err: %v", userID, err)
		return nil, err
	}
	groupIDs := make([]string, 0, len(members))
	for _, m := range members {
		groupIDs = append(groupIDs, m.GroupID)
	}
	var inserts []*sdkws.GroupInfo
	if len(groupIDs) > 0 {
		groups, err3 := l.svcCtx.GroupModel.FindGroupsByIDs(ctx, groupIDs)
		if err3 != nil {
			l.Errorf("find groups by ids failed, ids: %v, err: %v", groupIDs, err3)
			return nil, err3
		}
		inserts = make([]*sdkws.GroupInfo, 0, len(groups))
		for _, g := range groups {
			inserts = append(inserts, mconvert.ModelToPbGroupInfo(g))
		}
	}
	var curVersion uint64
	verLog, err2 := l.svcCtx.VersionLogModel.GetVersionLog(ctx, model.JoinGroupDID(userID))
	if err2 == nil && verLog != nil {
		curVersion = uint64(verLog.Version)
	}
	return &pbgroup.GetIncrementalJoinGroupResp{
		Version:   curVersion,
		VersionID: verLog.ID.Hex(),
		Full:      true,
		Insert:    inserts,
	}, nil
}

// GetFullGroupMemberUserIDs 返回群内全量成员ID列表，并通过哈希比对判断客户端是否已同步。
func (l *Logic) GetFullGroupMemberUserIDs(ctx context.Context, req *pbgroup.GetFullGroupMemberUserIDsReq) (*pbgroup.GetFullGroupMemberUserIDsResp, error) {
	groupID := req.GetGroupID()
	if groupID == "" {
		return nil, errx.ArgsError.Wrap("groupID is required")
	}

	userIDs, err := l.svcCtx.GroupModel.FindMemberIDsByGroup(ctx, groupID)
	if err != nil {
		l.Errorf("find member ids by group failed, groupID: %s, err: %v", groupID, err)
		return nil, err
	}
	curHash := hash.HashStringSet(userIDs)

	resp := &pbgroup.GetFullGroupMemberUserIDsResp{
		Equal:   req.GetIdHash() != 0 && req.GetIdHash() == curHash,
		UserIDs: userIDs,
	}
	if verLog, err2 := l.svcCtx.VersionLogModel.GetVersionLog(ctx, groupID); err2 == nil && verLog != nil {
		resp.VersionID = verLog.ID.Hex()
		resp.Version = uint64(verLog.Version)
	} else if err2 != nil {
		l.Errorf("get version log failed, groupID: %s, err: %v", groupID, err2)
	}
	return resp, nil
}

// GetFullJoinGroupIDs 返回用户加入的全量群组ID列表，并通过哈希比对判断客户端是否已同步。
func (l *Logic) GetFullJoinGroupIDs(ctx context.Context, req *pbgroup.GetFullJoinGroupIDsReq) (*pbgroup.GetFullJoinGroupIDsResp, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}

	members, err := l.svcCtx.GroupModel.FindMembersByUser(ctx, userID)
	if err != nil {
		l.Errorf("find members by user failed, userID: %s, err: %v", userID, err)
		return nil, err
	}
	groupIDs := make([]string, 0, len(members))
	for _, m := range members {
		groupIDs = append(groupIDs, m.GroupID)
	}
	curHash := hash.HashStringSet(groupIDs)

	resp := &pbgroup.GetFullJoinGroupIDsResp{
		Equal:    req.GetIdHash() != 0 && req.GetIdHash() == curHash,
		GroupIDs: groupIDs,
	}
	if verLog, err2 := l.svcCtx.VersionLogModel.GetVersionLog(ctx, model.JoinGroupDID(userID)); err2 == nil && verLog != nil {
		resp.VersionID = verLog.ID.Hex()
		resp.Version = uint64(verLog.Version)
	} else if err2 != nil {
		l.Errorf("get version log failed, userID: %s, err: %v", userID, err2)
	}
	return resp, nil
}

// ==================== 辅助函数 ====================

func containsKeyword(str, keyword string) bool {
	if str == "" || keyword == "" {
		return true
	}
	return len(str) >= len(keyword) && (str == keyword || containsIgnoreCase(str, keyword))
}

func containsIgnoreCase(str, keyword string) bool {
	for i := 0; i <= len(str)-len(keyword); i++ {
		if equalsIgnoreCase(str[i:i+len(keyword)], keyword) {
			return true
		}
	}
	return false
}

func equalsIgnoreCase(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 32
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 32
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func (l *Logic) IsGroupMember(ctx context.Context, req *pbgroup.IsGroupMemberReq) (*pbgroup.IsGroupMemberResp, error) {
	groupID := req.GetGroupID()
	if groupID == "" {
		return nil, errx.ArgsError.Wrap("groupID is required")
	}
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}
	isMember, err := l.svcCtx.GroupModel.IsMember(ctx, groupID, userID)
	if err != nil {
		l.Errorf("is member failed, groupID: %s, userID: %s, err: %v", groupID, userID, err)
		return nil, err
	}
	return &pbgroup.IsGroupMemberResp{
		IsMember: isMember,
	}, nil
}
