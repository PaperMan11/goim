package logic

import (
	"context"
	"slices"
	"strings"

	"github.com/PaperMan11/goim/pkg/apiresp/errx"
	"github.com/PaperMan11/goim/pkg/mcontext"
	"github.com/PaperMan11/goim/pkg/mconvert"
	"github.com/PaperMan11/goim/pkg/protocol/constant"
	pbrelation "github.com/PaperMan11/goim/pkg/protocol/relation"
	sdkws "github.com/PaperMan11/goim/pkg/protocol/sdkws"
	pbuser "github.com/PaperMan11/goim/pkg/protocol/user"
	"github.com/PaperMan11/goim/pkg/storage/model"

	"github.com/PaperMan11/goim/pkg/utils/hash"
	"github.com/PaperMan11/goim/pkg/utils/timex"
)

// ==================== 好友管理（版本日志 DID=ownerUserID, EID=friendUserID） ====================

// ApplyToAddFriend 创建好友申请记录到 RequestModel。不直接写版本日志（等申请被同意后才写）。
func (l *Logic) ApplyToAddFriend(ctx context.Context, req *pbrelation.ApplyToAddFriendReq) (*pbrelation.ApplyToAddFriendResp, error) {
	fromUserID := req.GetFromUserID()
	toUserID := req.GetToUserID()
	if fromUserID == "" || toUserID == "" {
		return nil, errx.ArgsError.Wrap("fromUserID and toUserID are required")
	}
	if fromUserID == toUserID {
		return nil, errx.CanNotAddYourselfError
	}

	if err := l.requireSelfOrAdmin(fromUserID); err != nil {
		return nil, err
	}
	if err := l.requireValidUser(toUserID); err != nil {
		return nil, err
	}

	// 检查是否已被对方拉黑
	inBlack, err := l.svcCtx.FriendModel.IsBlack(ctx, toUserID, fromUserID)
	if err != nil {
		l.Errorf("check black failed, owner: %s, target: %s, err: %v", toUserID, fromUserID, err)
		return nil, err
	}
	if inBlack {
		return nil, errx.BlockedByPeer
	}

	// 检查是否已经是好友
	isFriend, err := l.svcCtx.FriendModel.IsFriend(ctx, fromUserID, toUserID)
	if err != nil {
		l.Errorf("check friend failed, userA: %s, userB: %s, err: %v", fromUserID, toUserID, err)
		return nil, err
	}
	if isFriend {
		return nil, errx.RelationshipAlreadyError
	}

	now := timex.Now()
	friendReq := &model.FriendRequest{
		FromUserID:   fromUserID,
		ToUserID:     toUserID,
		HandleResult: constant.FriendResponseNotHandle,
		ReqMsg:       req.GetReqMsg(),
		CreateTime:   now,
		Extra:        req.GetEx(),
	}

	if err := l.svcCtx.RequestModel.UpsertFriendRequest(ctx, friendReq); err != nil {
		l.Errorf("upsert friend request failed, from: %s, to: %s, err: %v", fromUserID, toUserID, err)
		return nil, err
	}

	if err := l.svcCtx.NotificationSender.FriendApplyReceived(ctx, fromUserID, toUserID); err != nil {
		l.Errorf("send friend apply received notification failed, from: %s, to: %s, err: %v", fromUserID, toUserID, err)
	}

	return &pbrelation.ApplyToAddFriendResp{}, nil
}

// RespondFriendApply 处理好友申请。同意时：双向插入好友记录 + 对双方都写版本日志。
func (l *Logic) RespondFriendApply(ctx context.Context, req *pbrelation.RespondFriendApplyReq) (*pbrelation.RespondFriendApplyResp, error) {
	fromUserID := req.GetFromUserID()
	toUserID := req.GetToUserID()
	handleResult := req.GetHandleResult()

	if fromUserID == "" || toUserID == "" {
		return nil, errx.ArgsError.Wrap("fromUserID and toUserID are required")
	}

	if err := l.requireSelfOrAdmin(toUserID); err != nil {
		return nil, err
	}

	friendReq, err := l.svcCtx.RequestModel.FindFriendRequest(ctx, fromUserID, toUserID)
	if err != nil {
		l.Errorf("find friend request failed, from: %s, to: %s, err: %v", fromUserID, toUserID, err)
		return nil, err
	}
	if friendReq.HandleResult != constant.FriendResponseNotHandle {
		return nil, errx.FriendRequestHandled
	}

	opUserID := mcontext.GetOpUserIDFromContext(ctx)
	modelHandleResult := constant.FriendResponseAgree
	if handleResult == 2 {
		modelHandleResult = constant.FriendResponseRefuse
	}

	if err := l.svcCtx.RequestModel.HandleFriendRequest(ctx, fromUserID, toUserID, opUserID, modelHandleResult, req.GetHandleMsg()); err != nil {
		l.Errorf("handle friend request failed, from: %s, to: %s, err: %v", fromUserID, toUserID, err)
		return nil, err
	}

	if modelHandleResult == constant.FriendResponseAgree {
		now := timex.Now()
		// 双向插入好友记录
		friendAToB := &model.Friend{
			OwnerUserID:    fromUserID,
			FriendUserID:   toUserID,
			Remark:         "",
			CreateTime:     now,
			AddSource:      constant.BecomeFriendByApply,
			OperatorUserID: opUserID,
			UpdatedAt:      now,
		}
		friendBToA := &model.Friend{
			OwnerUserID:    toUserID,
			FriendUserID:   fromUserID,
			Remark:         "",
			CreateTime:     now,
			AddSource:      constant.BecomeFriendByApply,
			OperatorUserID: opUserID,
			UpdatedAt:      now,
		}
		if err := l.svcCtx.FriendModel.InsertFriends(ctx, []*model.Friend{friendAToB, friendBToA}); err != nil {
			l.Errorf("insert friends failed, from: %s, to: %s, err: %v", fromUserID, toUserID, err)
			return nil, err
		}

		// 分别对两个用户写版本日志（好友命名空间）
		fromUserVersion, err := l.svcCtx.FriendVersionLogModel.IncrVersionLog(ctx, model.FriendDID(fromUserID), toUserID, model.VersionStateInsert)
		if err != nil {
			l.Errorf("incr version log for friend insert failed, owner: %s, friend: %s, err: %v", fromUserID, toUserID, err)
			return nil, err
		}
		toUserVersion, err := l.svcCtx.FriendVersionLogModel.IncrVersionLog(ctx, model.FriendDID(toUserID), fromUserID, model.VersionStateInsert)
		if err != nil {
			l.Errorf("incr version log for friend insert failed, owner: %s, friend: %s, err: %v", toUserID, fromUserID, err)
			return nil, err
		}

		if err := l.svcCtx.NotificationSender.FriendApplyAgreedNotification(ctx, fromUserID, toUserID, req.GetHandleMsg(), uint64(toUserVersion.Version), toUserVersion.ID.Hex()); err != nil {
			l.Errorf("send friend apply agreed notification failed, from: %s, to: %s, err: %v", fromUserID, toUserID, err)
		}

		// 同意后补发 1204（已添加好友），与 ImportFriends 保持一致：
		// 投递给申请人，friend 取申请人视角、version/versionID 取申请人自己的命名空间，
		// 客户端据此在会话中展示"已添加好友"提示并按版本拉好友增量。
		// 1204 是可靠通知，同意后才会落库建会话，避免申请阶段就凭空生成单聊会话。
		if err := l.svcCtx.NotificationSender.FriendAddedNotification(ctx, toUserID, fromUserID, friendAToB, opUserID, uint64(fromUserVersion.Version), fromUserVersion.ID.Hex()); err != nil {
			l.Errorf("send friend added notification failed, from: %s, to: %s, err: %v", toUserID, fromUserID, err)
		}
	}
	if modelHandleResult == constant.FriendResponseRefuse {
		// 发送拒绝通知
		if err := l.svcCtx.NotificationSender.FriendApplyRejectedNotification(ctx, fromUserID, toUserID, req.GetHandleMsg()); err != nil {
			l.Errorf("send friend apply rejected notification failed, from: %s, to: %s, err: %v", fromUserID, toUserID, err)
		}
	}

	return &pbrelation.RespondFriendApplyResp{}, nil
}

// ImportFriends 批量导入好友。IncrVersionLogBatch(owner, friendUserIDs, Insert)。
func (l *Logic) ImportFriends(ctx context.Context, req *pbrelation.ImportFriendReq) (*pbrelation.ImportFriendResp, error) {
	ownerUserID := req.GetOwnerUserID()
	friendUserIDs := req.GetFriendUserIDs()
	if ownerUserID == "" || len(friendUserIDs) == 0 {
		return nil, errx.ArgsError.Wrap("ownerUserID and friendUserIDs are required")
	}

	if err := l.requireAdmin(); err != nil {
		return nil, err
	}

	// 验证用户是否存在
	usersResp, err := l.svcCtx.UserService.GetDesignateUsers(ctx, &pbuser.GetDesignateUsersReq{UserIDs: friendUserIDs})
	if err != nil {
		l.Errorf("get users failed, err: %v", err)
		return nil, err
	}

	// 验证用户是否已存在好友关系
	friendList, _ := l.svcCtx.FriendModel.FindFriendsByIDs(ctx, ownerUserID, friendUserIDs)
	validFriendUserIDs := make([]string, 0, len(usersResp.GetUsersInfo()))
	for _, userInfo := range usersResp.GetUsersInfo() {
		if !slices.ContainsFunc(friendList, func(friend *model.Friend) bool {
			return friend.FriendUserID == userInfo.UserID
		}) {
			validFriendUserIDs = append(validFriendUserIDs, userInfo.UserID)
		}
	}

	now := timex.Now()
	opUserID := mcontext.GetOpUserIDFromContext(ctx)
	var friends []*model.Friend
	// 被导入者视角的好友记录（owner=被导入者，friend=导入发起人），用于给被导入者推送 1204
	friendViews := make(map[string]*model.Friend, len(validFriendUserIDs))
	for _, friendUserID := range validFriendUserIDs {
		friends = append(friends, &model.Friend{
			OwnerUserID:    ownerUserID,
			FriendUserID:   friendUserID,
			CreateTime:     now,
			AddSource:      constant.BecomeFriendByImport,
			OperatorUserID: opUserID,
			UpdatedAt:      now,
		})
		friendView := &model.Friend{
			OwnerUserID:    friendUserID,
			FriendUserID:   ownerUserID,
			Remark:         "",
			CreateTime:     now,
			AddSource:      constant.BecomeFriendByImport,
			OperatorUserID: opUserID,
			UpdatedAt:      now,
		}
		friends = append(friends, friendView)
		friendViews[friendUserID] = friendView
	}

	if err := l.svcCtx.FriendModel.InsertFriends(ctx, friends); err != nil {
		l.Errorf("insert friends failed, owner: %s, err: %v", ownerUserID, err)
		return nil, err
	}

	// 发起人侧版本：批量新增，并通知发起人自己的其他端刷新好友列表
	if len(validFriendUserIDs) > 0 {
		ownerVersion, err := l.svcCtx.FriendVersionLogModel.IncrVersionLogBatch(ctx, model.FriendDID(ownerUserID), validFriendUserIDs, model.VersionStateInsert)
		if err != nil {
			l.Errorf("incr version log batch for friend insert failed, owner: %s, err: %v", ownerUserID, err)
		} else {
			l.svcCtx.NotificationSender.FriendInfoUpdatedNotification(ctx, ownerUserID, ownerUserID, validFriendUserIDs, uint64(ownerVersion.Version), ownerVersion.ID.Hex())
		}
	}
	for _, friendUserID := range validFriendUserIDs {
		// 被导入者侧版本：版本号与接收方同命名空间，通知其"已成为好友"
		friendVersion, err := l.svcCtx.FriendVersionLogModel.IncrVersionLogBatch(ctx, model.FriendDID(friendUserID), []string{ownerUserID}, model.VersionStateInsert)
		if err != nil {
			l.Errorf("incr version log batch for friend insert failed, owner: %s, friend: %s, err: %v", ownerUserID, friendUserID, err)
			return nil, err
		}
		l.svcCtx.NotificationSender.FriendAddedNotification(ctx, ownerUserID, friendUserID, friendViews[friendUserID], opUserID, uint64(friendVersion.Version), friendVersion.ID.Hex())
	}

	return &pbrelation.ImportFriendResp{}, nil
}

// DeleteFriend 删除好友。IncrVersionLog(owner, friendUserID, Delete)。
func (l *Logic) DeleteFriend(ctx context.Context, req *pbrelation.DeleteFriendReq) (*pbrelation.DeleteFriendResp, error) {
	ownerUserID := req.GetOwnerUserID()
	friendUserID := req.GetFriendUserID()
	if ownerUserID == "" || friendUserID == "" {
		return nil, errx.ArgsError.Wrap("ownerUserID and friendUserID are required")
	}

	if err := l.requireSelfOrAdmin(ownerUserID); err != nil {
		return nil, err
	}

	// 检查是否已经是好友
	isFriend, err := l.svcCtx.FriendModel.IsFriend(ctx, ownerUserID, friendUserID)
	if err != nil {
		l.Errorf("check friend failed, userA: %s, userB: %s, err: %v", ownerUserID, friendUserID, err)
		return nil, err
	}
	if !isFriend {
		return nil, errx.NotPeersFriend
	}

	// 好友是双向关系，必须两侧记录一起删除：只删 owner 侧会留下对方的"单向好友"，
	// 导致被删方仍能查到关系、发消息（DeleteFriendBoth 同时清理两侧缓存）
	if err := l.svcCtx.FriendModel.DeleteFriendBoth(ctx, ownerUserID, friendUserID); err != nil {
		l.Errorf("delete friend failed, owner: %s, friend: %s, err: %v", ownerUserID, friendUserID, err)
		return nil, err
	}

	// 删除方侧版本：供其自身增量同步，同时用于给删除方多端推送实时信号
	ownerUserVersion, err := l.svcCtx.FriendVersionLogModel.IncrVersionLog(ctx, model.FriendDID(ownerUserID), friendUserID, model.VersionStateDelete)
	if err != nil {
		l.Errorf("incr version log for friend delete failed, owner: %s, friend: %s, err: %v", ownerUserID, friendUserID, err)
		return nil, err
	}
	// 被删方自己那份版本：通知投递给被删方，版本号必须取自它自己的命名空间，
	// 客户端才能与本地 versionID 比对（否则必然不匹配，每次都退化为全量同步）
	friendUserVersion, err := l.svcCtx.FriendVersionLogModel.IncrVersionLog(ctx, model.FriendDID(friendUserID), ownerUserID, model.VersionStateDelete)
	if err != nil {
		l.Errorf("incr version log for friend delete failed, owner: %s, friend: %s, err: %v", friendUserID, ownerUserID, err)
		return nil, err
	}

	// 删除方多端同步：1210 为实时信号（不落库、不计未读），不会在会话里产生系统消息
	if err := l.svcCtx.NotificationSender.FriendInfoUpdatedNotification(ctx, ownerUserID, ownerUserID, []string{friendUserID}, uint64(ownerUserVersion.Version), ownerUserVersion.ID.Hex()); err != nil {
		l.Errorf("send friend info updated notification failed, owner: %s, friend: %s, err: %v", ownerUserID, friendUserID, err)
	}

	if err := l.svcCtx.NotificationSender.FriendDeletedNotification(ctx, ownerUserID, friendUserID, uint64(friendUserVersion.Version), friendUserVersion.ID.Hex()); err != nil {
		l.Errorf("send friend deleted notification failed, owner: %s, friend: %s, err: %v", ownerUserID, friendUserID, err)
	}

	return &pbrelation.DeleteFriendResp{}, nil
}

// UpdateFriends 更新好友信息（remark, isPinned, ex）。isPinned 变更时额外写 VersionSortChangeID。
func (l *Logic) UpdateFriends(ctx context.Context, req *pbrelation.UpdateFriendsReq) (*pbrelation.UpdateFriendsResp, error) {
	ownerUserID := req.GetOwnerUserID()
	friendUserIDs := req.GetFriendUserIDs()
	if ownerUserID == "" || len(friendUserIDs) == 0 {
		return nil, errx.ArgsError.Wrap("ownerUserID and friendUserIDs are required")
	}

	if err := l.requireSelfOrAdmin(ownerUserID); err != nil {
		return nil, err
	}

	updates := make(map[string]any)
	isPinnedChanged := false
	if req.IsPinned != nil {
		updates["is_pinned"] = req.IsPinned.GetValue()
		isPinnedChanged = true
	}
	if req.Remark != nil {
		updates["remark"] = req.Remark.GetValue()
	}
	if req.Ex != nil {
		updates["extra"] = req.Ex.GetValue()
	}

	if len(updates) == 0 {
		return &pbrelation.UpdateFriendsResp{}, nil
	}

	validFriendUserIDs := make([]string, 0, len(friendUserIDs))
	friends, err := l.svcCtx.FriendModel.FindFriendsByIDs(ctx, ownerUserID, friendUserIDs)
	if err != nil {
		l.Errorf("find friends by ids failed, owner: %s, err: %v", ownerUserID, err)
		return nil, err
	}
	for _, friend := range friends {
		validFriendUserIDs = append(validFriendUserIDs, friend.FriendUserID)
	}

	// 记录最后一次版本日志：好友版本按命名空间单调递增，最后一条即最大版本，用它作为推送信号
	var lastVersionLog *model.VersionLog
	for _, friendUserID := range validFriendUserIDs {
		if err := l.svcCtx.FriendModel.UpdateFriend(ctx, ownerUserID, friendUserID, updates); err != nil {
			l.Errorf("update friend failed, owner: %s, friend: %s, err: %v", ownerUserID, friendUserID, err)
			return nil, err
		}
		// isPinned 变更会影响好友列表排序顺序，合并好友更新 + 排序变更为一次 batch
		if isPinnedChanged {
			versionLog, err := l.svcCtx.FriendVersionLogModel.IncrVersionLogBatch(ctx, model.FriendDID(ownerUserID), []string{friendUserID, model.VersionSortChangeID}, model.VersionStateUpdate)
			if err != nil {
				l.Errorf("incr version log batch for friend+sort update failed, owner: %s, friend: %s, err: %v", ownerUserID, friendUserID, err)
			} else {
				lastVersionLog = versionLog
			}
		} else {
			versionLog, err := l.svcCtx.FriendVersionLogModel.IncrVersionLog(ctx, model.FriendDID(ownerUserID), friendUserID, model.VersionStateUpdate)
			if err != nil {
				l.Errorf("incr version log for friend update failed, owner: %s, friend: %s, err: %v", ownerUserID, friendUserID, err)
			} else {
				lastVersionLog = versionLog
			}
		}
	}

	// 备注/置顶/ex 都是操作者本人侧的数据，因此通知发给自己（多端同步）；
	// 版本号同样取自操作者命名空间，与接收方一致
	if lastVersionLog != nil {
		l.svcCtx.NotificationSender.FriendInfoUpdatedNotification(ctx, ownerUserID, ownerUserID, validFriendUserIDs, uint64(lastVersionLog.Version), lastVersionLog.ID.Hex())
	}

	return &pbrelation.UpdateFriendsResp{}, nil
}

// SetFriendRemark 设置备注。IncrVersionLog(owner, friendUserID, Update)。
func (l *Logic) SetFriendRemark(ctx context.Context, req *pbrelation.SetFriendRemarkReq) (*pbrelation.SetFriendRemarkResp, error) {
	ownerUserID := req.GetOwnerUserID()
	friendUserID := req.GetFriendUserID()
	if ownerUserID == "" || friendUserID == "" {
		return nil, errx.ArgsError.Wrap("ownerUserID and friendUserID are required")
	}

	if err := l.requireSelfOrAdmin(ownerUserID); err != nil {
		return nil, err
	}

	// 检查好友关系是否存在
	if _, err := l.svcCtx.FriendModel.FindFriend(ctx, ownerUserID, friendUserID); err != nil {
		return nil, err
	}

	if err := l.svcCtx.FriendModel.UpdateFriend(ctx, ownerUserID, friendUserID, map[string]any{
		"remark": req.GetRemark(),
	}); err != nil {
		l.Errorf("update friend remark failed, owner: %s, friend: %s, err: %v", ownerUserID, friendUserID, err)
		return nil, err
	}

	ownerUserVersion, err := l.svcCtx.FriendVersionLogModel.IncrVersionLog(ctx, model.FriendDID(ownerUserID), friendUserID, model.VersionStateUpdate)
	if err != nil {
		l.Errorf("incr version log for friend update failed, owner: %s, friend: %s, err: %v", ownerUserID, friendUserID, err)
		return nil, err
	}

	// 备注是 owner 本人侧的数据（friend 侧不存在对应的版本日志），因此通知投给 owner 自己用于多端同步；
	// 版本号与接收方同命名空间，客户端可直接比对 versionID
	if err := l.svcCtx.NotificationSender.FriendRemarkSetNotification(ctx, ownerUserID, ownerUserID, uint64(ownerUserVersion.GetSortVersion()), uint64(ownerUserVersion.Version), ownerUserVersion.ID.Hex()); err != nil {
		l.Errorf("send friend remark set notification failed, owner: %s, friend: %s, err: %v", ownerUserID, friendUserID, err)
	}

	return &pbrelation.SetFriendRemarkResp{}, nil
}

// ==================== 黑名单管理（版本日志 DID=ownerUserID, EID=blackUserID） ====================

// AddBlack 插入黑名单 + IncrVersionLog(owner, blackUserID, Insert)。
func (l *Logic) AddBlack(ctx context.Context, req *pbrelation.AddBlackReq) (*pbrelation.AddBlackResp, error) {
	ownerUserID := req.GetOwnerUserID()
	blackUserID := req.GetBlackUserID()
	if ownerUserID == "" || blackUserID == "" {
		return nil, errx.ArgsError.Wrap("ownerUserID and blackUserID are required")
	}

	if err := l.requireSelfOrAdmin(ownerUserID); err != nil {
		return nil, err
	}

	// 检查是否已被对方拉黑
	inBlack, err := l.svcCtx.FriendModel.IsBlack(ctx, blackUserID, ownerUserID)
	if err != nil {
		l.Errorf("check black failed, owner: %s, target: %s, err: %v", blackUserID, ownerUserID, err)
		return nil, err
	}
	if inBlack {
		return nil, errx.BlackByPeer
	}

	// 插入黑名单
	now := timex.Now()
	opUserID := mcontext.GetOpUserIDFromContext(ctx)
	black := &model.Black{
		OwnerUserID:    ownerUserID,
		BlackUserID:    blackUserID,
		CreateTime:     now,
		AddSource:      constant.BecomeFriendByApply,
		OperatorUserID: opUserID,
		Extra:          req.GetEx(),
		UpdatedAt:      now,
	}

	if err := l.svcCtx.FriendModel.InsertBlack(ctx, black); err != nil {
		l.Errorf("insert black failed, owner: %s, black: %s, err: %v", ownerUserID, blackUserID, err)
		return nil, err
	}

	_, err = l.svcCtx.BlackVersionLogModel.IncrVersionLog(ctx, model.BlackDID(ownerUserID), blackUserID, model.VersionStateInsert)
	if err != nil {
		l.Errorf("incr version log for black insert failed, owner: %s, black: %s, err: %v", ownerUserID, blackUserID, err)
		return nil, err
	}

	if err = l.svcCtx.NotificationSender.FriendBlacklistAddedNotification(ctx, ownerUserID, blackUserID); err != nil {
		l.Errorf("send friend blacklist added notification failed, owner: %s, black: %s, err: %v", ownerUserID, blackUserID, err)
	}

	return &pbrelation.AddBlackResp{}, nil
}

// RemoveBlack 删除黑名单 + IncrVersionLog(owner, blackUserID, Delete)。
func (l *Logic) RemoveBlack(ctx context.Context, req *pbrelation.RemoveBlackReq) (*pbrelation.RemoveBlackResp, error) {
	ownerUserID := req.GetOwnerUserID()
	blackUserID := req.GetBlackUserID()
	if ownerUserID == "" || blackUserID == "" {
		return nil, errx.ArgsError.Wrap("ownerUserID and blackUserID are required")
	}

	if err := l.requireSelfOrAdmin(ownerUserID); err != nil {
		return nil, err
	}

	// 检查本人黑名单中是否存在该记录（AddBlack 的反向检查是「是否被对方拉黑」，此处语义不同）
	inBlack, err := l.svcCtx.FriendModel.IsBlack(ctx, ownerUserID, blackUserID)
	if err != nil {
		l.Errorf("check black failed, owner: %s, target: %s, err: %v", ownerUserID, blackUserID, err)
		return nil, err
	}
	if !inBlack {
		return nil, errx.BlackNotFound
	}

	if err := l.svcCtx.FriendModel.DeleteBlack(ctx, ownerUserID, blackUserID); err != nil {
		l.Errorf("delete black failed, owner: %s, black: %s, err: %v", ownerUserID, blackUserID, err)
		return nil, err
	}

	if _, err := l.svcCtx.BlackVersionLogModel.IncrVersionLog(ctx, model.BlackDID(ownerUserID), blackUserID, model.VersionStateDelete); err != nil {
		l.Errorf("incr version log for black delete failed, owner: %s, black: %s, err: %v", ownerUserID, blackUserID, err)
		return nil, err
	}

	if err := l.svcCtx.NotificationSender.FriendBlacklistRemovedNotification(ctx, ownerUserID, blackUserID); err != nil {
		l.Errorf("send friend blacklist removed notification failed, owner: %s, black: %s, err: %v", ownerUserID, blackUserID, err)
	}

	return &pbrelation.RemoveBlackResp{}, nil
}

// ==================== 好友申请管理 ====================

// GetPaginationFriendsApplyTo 分页查询收到的好友申请
func (l *Logic) GetPaginationFriendsApplyTo(ctx context.Context, req *pbrelation.GetPaginationFriendsApplyToReq) (*pbrelation.GetPaginationFriendsApplyToResp, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}

	if err := l.requireSelfOrAdmin(userID); err != nil {
		return nil, err
	}

	pagination := req.GetPagination()
	page := int64(pagination.GetPageNumber())
	size := int64(pagination.GetShowNumber())
	if page <= 0 {
		page = 1
	}
	if size <= 0 {
		size = 50
	}

	requests, total, err := l.svcCtx.RequestModel.FindFriendRequestsByTo(ctx, userID, page, size)
	if err != nil {
		l.Errorf("find friend requests by to failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	var friendRequests []*sdkws.FriendRequest
	for _, r := range requests {
		friendRequests = append(friendRequests, modelToSDKFriendRequest(r))
	}

	return &pbrelation.GetPaginationFriendsApplyToResp{
		FriendRequests: friendRequests,
		Total:          int32(total),
	}, nil
}

// GetPaginationFriendsApplyFrom 分页查询发出的好友申请
func (l *Logic) GetPaginationFriendsApplyFrom(ctx context.Context, req *pbrelation.GetPaginationFriendsApplyFromReq) (*pbrelation.GetPaginationFriendsApplyFromResp, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}

	if err := l.requireSelfOrAdmin(userID); err != nil {
		return nil, err
	}

	pagination := req.GetPagination()
	page := int64(pagination.GetPageNumber())
	size := int64(pagination.GetShowNumber())
	if page <= 0 {
		page = 1
	}
	if size <= 0 {
		size = 50
	}

	requests, total, err := l.svcCtx.RequestModel.FindFriendRequestsByFrom(ctx, userID, page, size)
	if err != nil {
		l.Errorf("find friend requests by from failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	var friendRequests []*sdkws.FriendRequest
	for _, r := range requests {
		friendRequests = append(friendRequests, modelToSDKFriendRequest(r))
	}

	return &pbrelation.GetPaginationFriendsApplyFromResp{
		FriendRequests: friendRequests,
		Total:          int32(total),
	}, nil
}

// GetSelfUnhandledApplyCount 查询未处理好友申请数量
func (l *Logic) GetSelfUnhandledApplyCount(ctx context.Context, req *pbrelation.GetSelfUnhandledApplyCountReq) (*pbrelation.GetSelfUnhandledApplyCountResp, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}

	if err := l.requireSelfOrAdmin(userID); err != nil {
		return nil, err
	}

	requests, _, err := l.svcCtx.RequestModel.FindFriendRequestsByTo(ctx, userID, 1, 0)
	if err != nil {
		l.Errorf("find friend requests by to failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	var count int64
	for _, r := range requests {
		if r.HandleResult == constant.FriendResponseNotHandle {
			count++
		}
	}

	return &pbrelation.GetSelfUnhandledApplyCountResp{
		Count: count,
	}, nil
}

// GetDesignatedFriendsApply 查询指定好友申请
func (l *Logic) GetDesignatedFriendsApply(ctx context.Context, req *pbrelation.GetDesignatedFriendsApplyReq) (*pbrelation.GetDesignatedFriendsApplyResp, error) {
	fromUserID := req.GetFromUserID()
	toUserID := req.GetToUserID()
	if fromUserID == "" || toUserID == "" {
		return nil, errx.ArgsError.Wrap("fromUserID and toUserID are required")
	}

	friendReq, err := l.svcCtx.RequestModel.FindFriendRequest(ctx, fromUserID, toUserID)
	if err != nil {
		l.Errorf("find friend request failed, from: %s, to: %s, err: %v", fromUserID, toUserID, err)
		return nil, err
	}

	return &pbrelation.GetDesignatedFriendsApplyResp{
		FriendRequests: []*sdkws.FriendRequest{modelToSDKFriendRequest(friendReq)},
	}, nil
}

// GetIncrementalFriendsApplyTo 增量同步收到的好友申请（DID=userID）
func (l *Logic) GetIncrementalFriendsApplyTo(ctx context.Context, req *pbrelation.GetIncrementalFriendsApplyToReq) (*pbrelation.GetIncrementalFriendsApplyToResp, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}

	clientVersion := uint(req.GetVersion())
	clientVersionID := req.GetVersionID()

	verLog, err := l.svcCtx.FriendVersionLogModel.FindChangeLog(ctx, model.FriendDID(userID), clientVersion, SyncLimit)
	if err != nil {
		l.Errorf("find change log failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	// 只有游标不可续用时才回退全量（判定见 model.NeedFullSync）；
	// 游标追平且无变更时 Logs 为空属于“无变更”，返回增量空响应。
	if model.NeedFullSync(clientVersion, clientVersionID, verLog) {
		return l.fullFriendsApplyToResp(ctx, userID)
	}

	// 增量同步：分类处理变更日志
	var (
		deleteIDs []string
		changeIDs []string
		seenChg   = make(map[string]struct{})
		seenDel   = make(map[string]struct{})
	)
	for _, log := range verLog.Logs {
		switch log.State {
		case model.VersionStateDelete:
			if _, ok := seenDel[log.EID]; !ok {
				seenDel[log.EID] = struct{}{}
				deleteIDs = append(deleteIDs, log.EID)
			}
		case model.VersionStateInsert, model.VersionStateUpdate:
			if _, ok := seenChg[log.EID]; !ok {
				seenChg[log.EID] = struct{}{}
				changeIDs = append(changeIDs, log.EID)
			}
		}
	}

	resp := &pbrelation.GetIncrementalFriendsApplyToResp{
		Version:       uint64(verLog.Version),
		VersionID:     verLog.ID.Hex(),
		Full:          false,
		DeleteUserIds: deleteIDs,
	}

	// 拉取变更的好友申请详情
	for _, fromUserID := range changeIDs {
		friendReq, err2 := l.svcCtx.RequestModel.FindFriendRequest(ctx, fromUserID, userID)
		if err2 != nil {
			l.Errorf("find friend request failed, from: %s, to: %s, err: %v", fromUserID, userID, err2)
			continue
		}
		resp.Changes = append(resp.Changes, modelToSDKFriendRequest(friendReq))
	}

	return resp, nil
}

// fullFriendsApplyToResp 构造收到的好友申请全量同步响应
func (l *Logic) fullFriendsApplyToResp(ctx context.Context, userID string) (*pbrelation.GetIncrementalFriendsApplyToResp, error) {
	requests, _, err := l.svcCtx.RequestModel.FindFriendRequestsByTo(ctx, userID, 1, 0)
	if err != nil {
		l.Errorf("find friend requests by to failed, userID: %s, err: %v", userID, err)
		return nil, err
	}
	var changes []*sdkws.FriendRequest
	for _, r := range requests {
		changes = append(changes, modelToSDKFriendRequest(r))
	}
	// versionID 必须是版本日志文档 ID（与增量响应一致），否则每次同步都会被判定为
	// versionID 不匹配而反复全量（历史实现返回 userID）。
	var curVersion uint64
	var versionID string
	if verLog, err2 := l.svcCtx.FriendVersionLogModel.GetVersionLog(ctx, model.FriendDID(userID)); err2 == nil && verLog != nil {
		curVersion = uint64(verLog.Version)
		versionID = verLog.ID.Hex()
	}
	return &pbrelation.GetIncrementalFriendsApplyToResp{
		Version:   curVersion,
		VersionID: versionID,
		Full:      true,
		Changes:   changes,
	}, nil
}

// GetIncrementalFriendsApplyFrom 增量同步发出的好友申请（DID=userID）
func (l *Logic) GetIncrementalFriendsApplyFrom(ctx context.Context, req *pbrelation.GetIncrementalFriendsApplyFromReq) (*pbrelation.GetIncrementalFriendsApplyFromResp, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}

	clientVersion := uint(req.GetVersion())
	clientVersionID := req.GetVersionID()

	verLog, err := l.svcCtx.FriendVersionLogModel.FindChangeLog(ctx, model.FriendDID(userID), clientVersion, SyncLimit)
	if err != nil {
		l.Errorf("find change log failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	// 只有游标不可续用时才回退全量（判定见 model.NeedFullSync）；
	// 游标追平且无变更时 Logs 为空属于“无变更”，返回增量空响应。
	if model.NeedFullSync(clientVersion, clientVersionID, verLog) {
		return l.fullFriendsApplyFromResp(ctx, userID)
	}

	// 增量同步：分类处理变更日志
	var (
		deleteIDs []string
		changeIDs []string
		seenChg   = make(map[string]struct{})
		seenDel   = make(map[string]struct{})
	)
	for _, log := range verLog.Logs {
		switch log.State {
		case model.VersionStateDelete:
			if _, ok := seenDel[log.EID]; !ok {
				seenDel[log.EID] = struct{}{}
				deleteIDs = append(deleteIDs, log.EID)
			}
		case model.VersionStateInsert, model.VersionStateUpdate:
			if _, ok := seenChg[log.EID]; !ok {
				seenChg[log.EID] = struct{}{}
				changeIDs = append(changeIDs, log.EID)
			}
		}
	}

	resp := &pbrelation.GetIncrementalFriendsApplyFromResp{
		Version:       uint64(verLog.Version),
		VersionID:     verLog.ID.Hex(),
		Full:          false,
		DeleteUserIds: deleteIDs,
	}

	// 拉取变更的好友申请详情
	for _, toUserID := range changeIDs {
		friendReq, err2 := l.svcCtx.RequestModel.FindFriendRequest(ctx, userID, toUserID)
		if err2 != nil {
			l.Errorf("find friend request failed, from: %s, to: %s, err: %v", userID, toUserID, err2)
			continue
		}
		resp.Changes = append(resp.Changes, modelToSDKFriendRequest(friendReq))
	}

	return resp, nil
}

// fullFriendsApplyFromResp 构造发出的好友申请全量同步响应
func (l *Logic) fullFriendsApplyFromResp(ctx context.Context, userID string) (*pbrelation.GetIncrementalFriendsApplyFromResp, error) {
	requests, _, err := l.svcCtx.RequestModel.FindFriendRequestsByFrom(ctx, userID, 1, 0)
	if err != nil {
		l.Errorf("find friend requests by from failed, userID: %s, err: %v", userID, err)
		return nil, err
	}
	var changes []*sdkws.FriendRequest
	for _, r := range requests {
		changes = append(changes, modelToSDKFriendRequest(r))
	}
	var curVersion uint64
	verLog, err2 := l.svcCtx.FriendVersionLogModel.GetVersionLog(ctx, model.FriendDID(userID))
	if err2 == nil && verLog != nil {
		curVersion = uint64(verLog.Version)
	}
	return &pbrelation.GetIncrementalFriendsApplyFromResp{
		Version:   curVersion,
		VersionID: verLog.ID.Hex(),
		Full:      true,
		Changes:   changes,
	}, nil
}

// modelToSDKFriendRequest 将 model.FriendRequest 转换为 sdkws.FriendRequest
func modelToSDKFriendRequest(r *model.FriendRequest) *sdkws.FriendRequest {
	if r == nil {
		return nil
	}
	return &sdkws.FriendRequest{
		FromUserID:    r.FromUserID,
		FromNickname:  r.FromNickname,
		FromFaceURL:   r.FromFaceURL,
		ToUserID:      r.ToUserID,
		ToNickname:    r.ToNickname,
		ToFaceURL:     r.ToFaceURL,
		HandleResult:  int32(r.HandleResult),
		ReqMsg:        r.ReqMsg,
		CreateTime:    r.CreateTime.Unix(),
		HandlerUserID: r.HandlerUserID,
		HandleMsg:     r.HandleMsg,
		HandleTime:    r.HandleTime.Unix(),
		Ex:            r.Extra,
	}
}

// ==================== 查询方法 ====================

// GetPaginationFriends 分页获取好友列表
func (l *Logic) GetPaginationFriends(ctx context.Context, req *pbrelation.GetPaginationFriendsReq) (*pbrelation.GetPaginationFriendsResp, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}

	if err := l.requireSelfOrAdmin(userID); err != nil {
		return nil, err
	}

	friends, err := l.svcCtx.FriendModel.FindFriendsByOwner(ctx, userID)
	if err != nil {
		l.Errorf("find friends by owner failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	pagination := req.GetPagination()
	page := int(pagination.GetPageNumber())
	size := int(pagination.GetShowNumber())
	if page <= 0 {
		page = 1
	}
	if size <= 0 {
		size = len(friends)
		if size == 0 {
			size = 50
		}
	}

	start := (page - 1) * size
	end := start + size
	if start > len(friends) {
		start = len(friends)
	}
	if end > len(friends) {
		end = len(friends)
	}

	var friendsInfo []*sdkws.FriendInfo
	for _, f := range friends[start:end] {
		friendsInfo = append(friendsInfo, mconvert.ModelToPbFriendInfo(f))
	}

	return &pbrelation.GetPaginationFriendsResp{
		FriendsInfo: friendsInfo,
		Total:       int32(len(friends)),
	}, nil
}

// GetDesignatedFriends 获取指定好友信息
func (l *Logic) GetDesignatedFriends(ctx context.Context, req *pbrelation.GetDesignatedFriendsReq) (*pbrelation.GetDesignatedFriendsResp, error) {
	ownerUserID := req.GetOwnerUserID()
	friendUserIDs := req.GetFriendUserIDs()
	if ownerUserID == "" || len(friendUserIDs) == 0 {
		return &pbrelation.GetDesignatedFriendsResp{}, errx.ArgsError.Wrap("ownerUserID or friendUserIDs is required")
	}

	friends, err := l.svcCtx.FriendModel.FindFriendsByIDs(ctx, ownerUserID, friendUserIDs)
	if err != nil {
		l.Errorf("find friends by ids failed, owner: %s, err: %v", ownerUserID, err)
		return nil, err
	}

	var friendsInfo []*sdkws.FriendInfo
	for _, f := range friends {
		friendsInfo = append(friendsInfo, mconvert.ModelToPbFriendInfo(f))
	}

	return &pbrelation.GetDesignatedFriendsResp{
		FriendsInfo: friendsInfo,
	}, nil
}

// GetFriendIDs 获取好友ID列表
func (l *Logic) GetFriendIDs(ctx context.Context, req *pbrelation.GetFriendIDsReq) (*pbrelation.GetFriendIDsResp, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}

	friends, err := l.svcCtx.FriendModel.FindFriendsByOwner(ctx, userID)
	if err != nil {
		l.Errorf("find friends by owner failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	friendIDs := make([]string, 0, len(friends))
	for _, f := range friends {
		friendIDs = append(friendIDs, f.FriendUserID)
	}

	return &pbrelation.GetFriendIDsResp{
		FriendIDs: friendIDs,
	}, nil
}

// GetSpecifiedFriendsInfo 获取指定用户的详细信息（好友信息+用户信息+黑名单信息）
func (l *Logic) GetSpecifiedFriendsInfo(ctx context.Context, req *pbrelation.GetSpecifiedFriendsInfoReq) (*pbrelation.GetSpecifiedFriendsInfoResp, error) {
	ownerUserID := req.GetOwnerUserID()
	userIDList := req.GetUserIDList()
	if ownerUserID == "" || len(userIDList) == 0 {
		return &pbrelation.GetSpecifiedFriendsInfoResp{}, nil
	}

	// 获取用户信息
	userInfosResp, err := l.svcCtx.UserService.GetDesignateUsers(ctx, &pbuser.GetDesignateUsersReq{UserIDs: userIDList})
	if err != nil {
		l.Errorf("get user infos failed, err: %v", err)
		return nil, err
	}
	userInfoMap := make(map[string]*sdkws.UserInfo)
	for _, userInfo := range userInfosResp.GetUsersInfo() {
		userInfoMap[userInfo.UserID] = userInfo
	}

	// 获取好友信息
	friendInfoMap := make(map[string]*sdkws.FriendInfo)
	friends, err := l.svcCtx.FriendModel.FindFriendsByIDs(ctx, ownerUserID, userIDList)
	if err != nil {
		l.Errorf("find friends by ids failed, owner: %s, err: %v", ownerUserID, err)
		return nil, err
	}
	for _, friend := range friends {
		friendInfoMap[friend.FriendUserID] = mconvert.ModelToPbFriendInfo(friend)
	}

	// 获取黑名单信息
	blackInfoMap := make(map[string]*sdkws.BlackInfo)
	blacks, err := l.svcCtx.FriendModel.FindBlacksByIDs(ctx, ownerUserID, userIDList)
	if err != nil {
		l.Errorf("find blacks by ids failed, owner: %s, err: %v", ownerUserID, err)
		return nil, err
	}
	for _, black := range blacks {
		blackInfoMap[black.BlackUserID] = mconvert.ModelToPbBlackInfo(black)
	}

	var infos []*pbrelation.GetSpecifiedFriendsInfoInfo
	for _, userInfo := range userInfoMap {
		info := &pbrelation.GetSpecifiedFriendsInfoInfo{}
		info.UserInfo = userInfo

		// 获取好友信息
		friend, ok := friendInfoMap[userInfo.UserID]
		if ok {
			info.FriendInfo = friend
		}

		// 获取黑名单信息
		black, ok := blackInfoMap[userInfo.UserID]
		if ok {
			info.BlackInfo = black
		}
		infos = append(infos, info)
	}

	return &pbrelation.GetSpecifiedFriendsInfoResp{
		Infos: infos,
	}, nil
}

// GetSpecifiedBlacks 获取指定黑名单信息
func (l *Logic) GetSpecifiedBlacks(ctx context.Context, req *pbrelation.GetSpecifiedBlacksReq) (*pbrelation.GetSpecifiedBlacksResp, error) {
	ownerUserID := req.GetOwnerUserID()
	userIDList := req.GetUserIDList()
	if ownerUserID == "" || len(userIDList) == 0 {
		return &pbrelation.GetSpecifiedBlacksResp{}, nil
	}

	var blacks []*sdkws.BlackInfo
	for _, targetUserID := range userIDList {
		black, err := l.svcCtx.FriendModel.FindBlack(ctx, ownerUserID, targetUserID)
		if err != nil {
			if isBlackNotFound(err) {
				continue
			}
			l.Errorf("find black failed, owner: %s, black: %s, err: %v", ownerUserID, targetUserID, err)
			continue
		}
		blacks = append(blacks, mconvert.ModelToPbBlackInfo(black))
	}

	return &pbrelation.GetSpecifiedBlacksResp{
		Blacks: blacks,
		Total:  int32(len(blacks)),
	}, nil
}

// GetPaginationBlacks 分页获取黑名单列表
func (l *Logic) GetPaginationBlacks(ctx context.Context, req *pbrelation.GetPaginationBlacksReq) (*pbrelation.GetPaginationBlacksResp, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}

	if err := l.requireSelfOrAdmin(userID); err != nil {
		return nil, err
	}

	blacks, err := l.svcCtx.FriendModel.FindBlacksByOwner(ctx, userID)
	if err != nil {
		l.Errorf("find blacks by owner failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	pagination := req.GetPagination()
	page := int(pagination.GetPageNumber())
	size := int(pagination.GetShowNumber())
	if page <= 0 {
		page = 1
	}
	if size <= 0 {
		size = len(blacks)
		if size == 0 {
			size = 50
		}
	}

	start := (page - 1) * size
	end := start + size
	if start > len(blacks) {
		start = len(blacks)
	}
	if end > len(blacks) {
		end = len(blacks)
	}

	var blackInfos []*sdkws.BlackInfo
	for _, b := range blacks[start:end] {
		blackInfos = append(blackInfos, mconvert.ModelToPbBlackInfo(b))
	}

	return &pbrelation.GetPaginationBlacksResp{
		Blacks: blackInfos,
		Total:  int32(len(blacks)),
	}, nil
}

// IsFriend 验证好友关系
func (l *Logic) IsFriend(ctx context.Context, req *pbrelation.IsFriendReq) (*pbrelation.IsFriendResp, error) {
	userID1 := req.GetUserID1()
	userID2 := req.GetUserID2()
	if userID1 == "" || userID2 == "" {
		return nil, errx.ArgsError.Wrap("userID1 and userID2 are required")
	}

	inUser1Friends, err := l.svcCtx.FriendModel.IsFriend(ctx, userID1, userID2)
	if err != nil {
		l.Errorf("check friend failed, user1: %s, user2: %s, err: %v", userID1, userID2, err)
		return nil, err
	}

	inUser2Friends, err := l.svcCtx.FriendModel.IsFriend(ctx, userID2, userID1)
	if err != nil {
		l.Errorf("check friend failed, user1: %s, user2: %s, err: %v", userID2, userID1, err)
		return nil, err
	}

	return &pbrelation.IsFriendResp{
		InUser1Friends: inUser1Friends,
		InUser2Friends: inUser2Friends,
	}, nil
}

// IsBlack 验证黑名单关系
func (l *Logic) IsBlack(ctx context.Context, req *pbrelation.IsBlackReq) (*pbrelation.IsBlackResp, error) {
	userID1 := req.GetUserID1()
	userID2 := req.GetUserID2()
	if userID1 == "" || userID2 == "" {
		return nil, errx.ArgsError.Wrap("userID1 and userID2 are required")
	}

	inUser1Blacks, err := l.svcCtx.FriendModel.IsBlack(ctx, userID1, userID2)
	if err != nil {
		l.Errorf("check black failed, owner: %s, target: %s, err: %v", userID1, userID2, err)
		return nil, err
	}

	inUser2Blacks, err := l.svcCtx.FriendModel.IsBlack(ctx, userID2, userID1)
	if err != nil {
		l.Errorf("check black failed, owner: %s, target: %s, err: %v", userID2, userID1, err)
		return nil, err
	}

	return &pbrelation.IsBlackResp{
		InUser1Blacks: inUser1Blacks,
		InUser2Blacks: inUser2Blacks,
	}, nil
}

// GetFriendInfo 获取好友信息（简化版 FriendInfoOnly）
func (l *Logic) GetFriendInfo(ctx context.Context, req *pbrelation.GetFriendInfoReq) (*pbrelation.GetFriendInfoResp, error) {
	ownerUserID := req.GetOwnerUserID()
	friendUserIDs := req.GetFriendUserIDs()
	if ownerUserID == "" || len(friendUserIDs) == 0 {
		return &pbrelation.GetFriendInfoResp{}, nil
	}

	friends, err := l.svcCtx.FriendModel.FindFriendsByIDs(ctx, ownerUserID, friendUserIDs)
	if err != nil {
		l.Errorf("find friends by ids failed, owner: %s, err: %v", ownerUserID, err)
		return nil, err
	}

	var friendInfos []*pbrelation.FriendInfoOnly
	for _, f := range friends {
		friendInfos = append(friendInfos, &pbrelation.FriendInfoOnly{
			OwnerUserID:    f.OwnerUserID,
			FriendUserID:   f.FriendUserID,
			Remark:         f.Remark,
			CreateTime:     f.CreateTime.Unix(),
			AddSource:      int32(f.AddSource),
			OperatorUserID: f.OperatorUserID,
			Ex:             f.Extra,
			IsPinned:       f.IsPinned,
		})
	}

	return &pbrelation.GetFriendInfoResp{
		FriendInfos: friendInfos,
	}, nil
}

// ==================== 增量同步方法 ====================

// GetIncrementalFriends 获取增量好友列表。DID=userID。
// 使用 FindChangeLog 拉取增量变更；游标不可续用时才回退全量。
func (l *Logic) GetIncrementalFriends(ctx context.Context, req *pbrelation.GetIncrementalFriendsReq) (*pbrelation.GetIncrementalFriendsResp, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}

	clientVersion := uint(req.GetVersion())
	clientVersionID := req.GetVersionID()

	verLog, err := l.svcCtx.FriendVersionLogModel.FindChangeLog(ctx, model.FriendDID(userID), clientVersion, SyncLimit)
	if err != nil {
		l.Errorf("find change log failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	// 只有游标不可续用时才回退全量（判定见 model.NeedFullSync）；
	// 游标追平且无变更时 Logs 为空属于“无变更”，返回增量空响应。
	if model.NeedFullSync(clientVersion, clientVersionID, verLog) {
		return l.fullFriendsResp(ctx, userID)
	}

	// 增量同步：分类处理变更日志
	c := model.ClassifyIncrementalLogs(verLog.Logs)

	resp := &pbrelation.GetIncrementalFriendsResp{
		Version:   uint64(verLog.Version),
		VersionID: verLog.ID.Hex(),
		Full:      false,
		Delete:    c.DeleteIDs,
	}
	if c.SortChanged {
		resp.SortVersion = c.SortVersion
	}

	// 拉取新增/更新好友的详情
	fetchIDs := append(append([]string{}, c.InsertIDs...), c.UpdateIDs...)
	if len(fetchIDs) > 0 {
		friends, err2 := l.svcCtx.FriendModel.FindFriendsByIDs(ctx, userID, fetchIDs)
		if err2 != nil {
			l.Errorf("find friends by ids failed, userID: %s, ids: %v, err: %v", userID, fetchIDs, err2)
			return nil, err2
		}
		friendMap := make(map[string]*model.Friend, len(friends))
		for _, f := range friends {
			friendMap[f.FriendUserID] = f
		}
		for _, id := range c.InsertIDs {
			if f, ok := friendMap[id]; ok {
				resp.Insert = append(resp.Insert, mconvert.ModelToPbFriendInfo(f))
			}
		}
		for _, id := range c.UpdateIDs {
			if f, ok := friendMap[id]; ok {
				resp.Update = append(resp.Update, mconvert.ModelToPbFriendInfo(f))
			}
		}
	}

	return resp, nil
}

// fullFriendsResp 构造好友全量同步响应
func (l *Logic) fullFriendsResp(ctx context.Context, userID string) (*pbrelation.GetIncrementalFriendsResp, error) {
	friends, err := l.svcCtx.FriendModel.FindFriendsByOwner(ctx, userID)
	if err != nil {
		l.Errorf("find friends by owner failed, userID: %s, err: %v", userID, err)
		return nil, err
	}
	inserts := make([]*sdkws.FriendInfo, 0, len(friends))
	for _, f := range friends {
		inserts = append(inserts, mconvert.ModelToPbFriendInfo(f))
	}
	var curVersion uint64
	verLog, err2 := l.svcCtx.FriendVersionLogModel.GetVersionLog(ctx, model.FriendDID(userID))
	if err2 == nil && verLog != nil {
		curVersion = uint64(verLog.Version)
	}
	return &pbrelation.GetIncrementalFriendsResp{
		Version:     curVersion,
		VersionID:   verLog.ID.Hex(),
		Full:        true,
		Insert:      inserts,
		SortVersion: curVersion,
	}, nil
}

// GetIncrementalBlacks 获取增量黑名单列表。DID=userID。
func (l *Logic) GetIncrementalBlacks(ctx context.Context, req *pbrelation.GetIncrementalBlacksReq) (*pbrelation.GetIncrementalBlacksResp, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}

	clientVersion := uint(req.GetVersion())
	clientVersionID := req.GetVersionID()

	verLog, err := l.svcCtx.BlackVersionLogModel.FindChangeLog(ctx, model.BlackDID(userID), clientVersion, SyncLimit)
	if err != nil {
		l.Errorf("find change log failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	// 只有游标不可续用时才回退全量（判定见 model.NeedFullSync）；
	// 游标追平且无变更时 Logs 为空属于“无变更”，返回增量空响应。
	if model.NeedFullSync(clientVersion, clientVersionID, verLog) {
		return l.fullBlacksResp(ctx, userID)
	}

	// 增量同步：分类处理变更日志
	c := model.ClassifyIncrementalLogs(verLog.Logs)

	resp := &pbrelation.GetIncrementalBlacksResp{
		Version:   uint64(verLog.Version),
		VersionID: verLog.ID.Hex(),
		Full:      false,
		Delete:    c.DeleteIDs,
	}

	// 拉取新增/更新黑名单的详情
	fetchIDs := append(append([]string{}, c.InsertIDs...), c.UpdateIDs...)
	insertSet := make(map[string]struct{}, len(c.InsertIDs))
	for _, id := range c.InsertIDs {
		insertSet[id] = struct{}{}
	}
	for _, blackUserID := range fetchIDs {
		black, err2 := l.svcCtx.FriendModel.FindBlack(ctx, userID, blackUserID)
		if err2 != nil {
			l.Errorf("find black failed, owner: %s, black: %s, err: %v", userID, blackUserID, err2)
			continue
		}
		if black != nil {
			if _, isInsert := insertSet[blackUserID]; isInsert {
				resp.Insert = append(resp.Insert, mconvert.ModelToPbBlackInfo(black))
			} else {
				resp.Update = append(resp.Update, mconvert.ModelToPbBlackInfo(black))
			}
		}
	}

	return resp, nil
}

// fullBlacksResp 构造黑名单全量同步响应
func (l *Logic) fullBlacksResp(ctx context.Context, userID string) (*pbrelation.GetIncrementalBlacksResp, error) {
	blacks, err := l.svcCtx.FriendModel.FindBlacksByOwner(ctx, userID)
	if err != nil {
		l.Errorf("find blacks by owner failed, userID: %s, err: %v", userID, err)
		return nil, err
	}
	inserts := make([]*sdkws.BlackInfo, 0, len(blacks))
	for _, b := range blacks {
		inserts = append(inserts, mconvert.ModelToPbBlackInfo(b))
	}
	var curVersion uint64
	verLog, err2 := l.svcCtx.BlackVersionLogModel.GetVersionLog(ctx, model.BlackDID(userID))
	if err2 == nil && verLog != nil {
		curVersion = uint64(verLog.Version)
	}
	return &pbrelation.GetIncrementalBlacksResp{
		Version:   curVersion,
		VersionID: verLog.ID.Hex(),
		Full:      true,
		Insert:    inserts,
	}, nil
}

// GetFullFriendUserIDs 返回全量好友ID列表 + FNV-1a 哈希比对。
func (l *Logic) GetFullFriendUserIDs(ctx context.Context, req *pbrelation.GetFullFriendUserIDsReq) (*pbrelation.GetFullFriendUserIDsResp, error) {
	userID := req.GetUserID()
	if userID == "" {
		return nil, errx.ArgsError.Wrap("userID is required")
	}

	friends, err := l.svcCtx.FriendModel.FindFriendsByOwner(ctx, userID)
	if err != nil {
		l.Errorf("find friends by owner failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	userIDs := make([]string, 0, len(friends))
	for _, f := range friends {
		userIDs = append(userIDs, f.FriendUserID)
	}
	curHash := hash.HashStringSet(userIDs)

	resp := &pbrelation.GetFullFriendUserIDsResp{
		Equal:   req.GetIdHash() != 0 && req.GetIdHash() == curHash,
		UserIDs: userIDs,
	}
	if verLog, err2 := l.svcCtx.FriendVersionLogModel.GetVersionLog(ctx, model.FriendDID(userID)); err2 == nil && verLog != nil {
		resp.VersionID = verLog.ID.Hex()
		resp.Version = uint64(verLog.Version)
	} else if err2 != nil {
		l.Errorf("get version log failed, userID: %s, err: %v", userID, err2)
	}
	return resp, nil
}

// ==================== 通知方法 ====================

// NotificationUserInfoUpdate 用户资料变更后向该用户的所有好友扇出实时提示（1209），
// 让好友端刷新本地缓存的昵称/头像。
// model.Friend 不冗余存储好友资料，服务端无需更新任何库表，只需推送刷新信号
func (l *Logic) NotificationUserInfoUpdate(ctx context.Context, req *pbrelation.NotificationUserInfoUpdateReq) (*pbrelation.NotificationUserInfoUpdateResp, error) {
	userID := req.GetUserID()
	// 调用方同时给出新旧资料且昵称/头像都没变时，无需打扰好友
	if oldInfo, newInfo := req.GetOldUserInfo(), req.GetNewUserInfo(); oldInfo != nil && newInfo != nil &&
		oldInfo.GetNickname() == newInfo.GetNickname() && oldInfo.GetFaceURL() == newInfo.GetFaceURL() {
		return &pbrelation.NotificationUserInfoUpdateResp{}, nil
	}

	friends, err := l.svcCtx.FriendModel.FindFriendsByOwner(ctx, userID)
	if err != nil {
		l.Errorf("find friends by owner failed, userID: %s, err: %v", userID, err)
		return nil, err
	}
	if len(friends) == 0 {
		return &pbrelation.NotificationUserInfoUpdateResp{}, nil
	}

	friendIDs := make([]string, 0, len(friends))
	for _, friend := range friends {
		friendIDs = append(friendIDs, friend.FriendUserID)
	}
	if err := l.svcCtx.NotificationSender.FriendInfoChangedBatchNotification(ctx, userID, friendIDs); err != nil {
		l.Errorf("send friend info changed notification failed, userID: %s, friends: %d, err: %v", userID, len(friendIDs), err)
		return nil, err
	}
	return &pbrelation.NotificationUserInfoUpdateResp{}, nil
}

// ==================== 辅助函数 ====================

func isFriendNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "friend not found")
}

func isBlackNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "black not found")
}
