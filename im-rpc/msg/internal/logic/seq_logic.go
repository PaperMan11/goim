package logic

import (
	"context"
	"strings"

	"github.com/PaperMan11/goim/pkg/apiresp/errx"
	"github.com/PaperMan11/goim/pkg/mcontext"
	"github.com/PaperMan11/goim/pkg/msgprocessor"
	"github.com/PaperMan11/goim/pkg/protocol/constant"
	pbconv "github.com/PaperMan11/goim/pkg/protocol/conversation"
	pbgroup "github.com/PaperMan11/goim/pkg/protocol/group"
	pbmsg "github.com/PaperMan11/goim/pkg/protocol/msg"
	"github.com/PaperMan11/goim/pkg/protocol/sdkws"
	"github.com/PaperMan11/goim/pkg/storage/mongo/sequser"
)

func (l *Logic) GetMaxSeq(ctx context.Context, req *sdkws.GetMaxSeqReq) (*sdkws.GetMaxSeqResp, error) {
	// seqUser 的 max/min 仅在冻结（被踢/退群）或清空边界时非 0，正常会话恒为 0，
	// 直接返回会令客户端认为无消息。用户可见 seq 必须由会话级 seq 与用户级冻结值合并得出。
	resp, err := l.svcCtx.ConvService.GetConversationIDs(ctx, &pbconv.GetConversationIDsReq{
		UserID: req.UserID,
	})
	if err != nil {
		l.Errorf("get conversation ids failed, userID: %s, err: %v", req.UserID, err)
		return nil, err
	}
	conversationIDs := resp.ConversationIDs
	if len(conversationIDs) == 0 {
		return &sdkws.GetMaxSeqResp{
			MaxSeqs: map[string]int64{},
			MinSeqs: map[string]int64{},
		}, nil
	}

	seqConvs, err := l.svcCtx.SeqConversationModel.BatchGetConversationSeqs(ctx, conversationIDs)
	if err != nil {
		l.Errorf("batch get conversation seqs failed, userID: %s, convCount: %d, err: %v", req.UserID, len(conversationIDs), err)
		return nil, err
	}
	userSeqs, err := l.svcCtx.SeqUserModel.BatchGetUserSeqs(ctx, req.UserID, conversationIDs)
	if err != nil {
		l.Errorf("batch get user seqs failed, userID: %s, convCount: %d, err: %v", req.UserID, len(conversationIDs), err)
		return nil, err
	}

	maxSeqs := make(map[string]int64, len(conversationIDs))
	minSeqs := make(map[string]int64, len(conversationIDs))
	for _, convID := range conversationIDs {
		var convMax, convMin int64
		if cs := seqConvs[convID]; cs != nil {
			convMax, convMin = cs.MaxSeq, cs.MinSeq
		}
		var userMax, userMin int64
		if us := userSeqs[convID]; us != nil {
			userMax, userMin = us.MaxSeq, us.MinSeq
		}
		maxSeqs[convID] = sequser.EffectiveMaxSeq(userMax, convMax)
		minSeqs[convID] = sequser.EffectiveMinSeq(userMin, convMin)
	}
	return &sdkws.GetMaxSeqResp{
		MaxSeqs: maxSeqs,
		MinSeqs: minSeqs,
	}, nil
}

func (l *Logic) GetMaxSeqs(ctx context.Context, req *pbmsg.GetMaxSeqsReq) (*pbmsg.SeqsInfoResp, error) {
	if l.svcCtx.SeqAllocator == nil {
		convsMap, err := l.svcCtx.SeqConversationModel.BatchGetConversationSeqs(ctx, req.ConversationIDs)
		if err != nil {
			l.Errorf("get max seqs via model failed, convCount: %d, err: %v", len(req.ConversationIDs), err)
			return nil, err
		}
		maxSeqs := make(map[string]int64)
		for convID, conv := range convsMap {
			maxSeqs[convID] = conv.MaxSeq
		}
		return &pbmsg.SeqsInfoResp{
			MaxSeqs: maxSeqs,
		}, nil
	}
	maxSeqs := make(map[string]int64)
	for _, convID := range req.ConversationIDs {
		maxSeq, err := l.svcCtx.SeqAllocator.GetCurrent(ctx, convID)
		if err != nil {
			l.Errorf("get conversation max seq failed: %v, convID: %s", err, convID)
			continue
		}
		maxSeqs[convID] = maxSeq
	}
	return &pbmsg.SeqsInfoResp{
		MaxSeqs: maxSeqs,
	}, nil
}

func (l *Logic) GetHasReadSeqs(ctx context.Context, req *pbmsg.GetHasReadSeqsReq) (*pbmsg.SeqsInfoResp, error) {
	readSeqs, err := l.svcCtx.SeqUserModel.BatchGetUserReadSeqs(ctx, req.UserID, req.ConversationIDs)
	if err != nil {
		l.Errorf("get has read seqs failed, userID: %s, convCount: %d, err: %v", req.UserID, len(req.ConversationIDs), err)
		return nil, err
	}
	return &pbmsg.SeqsInfoResp{
		MaxSeqs: readSeqs,
	}, nil
}

func (l *Logic) GetConversationMaxSeq(ctx context.Context, req *pbmsg.GetConversationMaxSeqReq) (*pbmsg.GetConversationMaxSeqResp, error) {
	if l.svcCtx.SeqAllocator == nil {
		maxSeq, err := l.svcCtx.SeqConversationModel.GetConversationMaxSeq(ctx, req.ConversationID)
		if err != nil {
			l.Errorf("get conversation max seq failed: %v, convID: %s", err, req.ConversationID)
			return nil, err
		}
		return &pbmsg.GetConversationMaxSeqResp{
			MaxSeq: maxSeq,
		}, nil
	}
	maxSeq, err := l.svcCtx.SeqAllocator.GetCurrent(ctx, req.ConversationID)
	if err != nil {
		l.Errorf("get conversation max seq failed: %v, convID: %s", err, req.ConversationID)
		return nil, err
	}
	return &pbmsg.GetConversationMaxSeqResp{
		MaxSeq: maxSeq,
	}, nil
}

func (l *Logic) GetConversationsHasReadAndMaxSeq(ctx context.Context, req *pbmsg.GetConversationsHasReadAndMaxSeqReq) (*pbmsg.GetConversationsHasReadAndMaxSeqResp, error) {
	err := l.requireSelfOrAdmin(req.UserID)
	if err != nil {
		l.Errorf("require self or admin failed, err: %v, userID: %s", err, req.UserID)
		return nil, err
	}

	userID := req.UserID
	conversationIDs := req.ConversationIDs
	if len(conversationIDs) == 0 {
		resp, err := l.svcCtx.ConvService.GetConversationIDs(ctx, &pbconv.GetConversationIDsReq{
			UserID: req.UserID,
		})
		if err != nil {
			l.Errorf("get conversation ids failed, userID: %s, err: %v", userID, err)
			return nil, err
		}
		conversationIDs = resp.ConversationIDs
	}

	seqConvs, err := l.svcCtx.SeqConversationModel.BatchGetConversationSeqs(ctx, conversationIDs)
	if err != nil {
		return nil, err
	}
	userSeqs, err := l.svcCtx.SeqUserModel.BatchGetUserSeqs(ctx, userID, conversationIDs)
	if err != nil {
		l.Errorf("batch get user seqs failed, userID: %s, err: %v", userID, err)
		return nil, err
	}

	var pinnedConvs []string
	if req.GetReturnPinned() {
		resp, err := l.svcCtx.ConvService.GetPinnedConversationIDs(ctx, &pbconv.GetPinnedConversationIDsReq{UserID: userID})
		if err != nil {
			l.Errorf("get pinned conversation ids failed, userID: %s, err: %v", userID, err)
		}
		pinnedConvs = resp.GetConversationIDs()
	}

	seqs := make(map[string]*pbmsg.Seqs)
	for _, convID := range req.ConversationIDs {
		var convMax int64
		var maxSeqTime int64
		if cs, ok := seqConvs[convID]; ok && cs != nil {
			convMax = cs.MaxSeq
			maxSeqTime = cs.UpdatedAt.Unix()
		}
		var userMax, readSeq int64
		if us, ok := userSeqs[convID]; ok && us != nil {
			userMax = us.MaxSeq
			readSeq = us.ReadSeq
		}
		seqs[convID] = &pbmsg.Seqs{
			// 用户被踢/退群后 MaxSeq 冻结，需封顶会话级 maxSeq
			MaxSeq:     sequser.EffectiveMaxSeq(userMax, convMax),
			MaxSeqTime: maxSeqTime,
			HasReadSeq: readSeq,
		}
	}

	return &pbmsg.GetConversationsHasReadAndMaxSeqResp{
		Seqs:                  seqs,
		PinnedConversationIDs: pinnedConvs,
	}, nil
}

func (l *Logic) SetConversationHasReadSeq(ctx context.Context, req *pbmsg.SetConversationHasReadSeqReq) (*pbmsg.SetConversationHasReadSeqResp, error) {
	err := l.requireSelfOrAdmin(req.UserID)
	if err != nil {
		l.Errorf("require self or admin failed, err: %v, userID: %s", err, req.UserID)
		return nil, err
	}

	conversation, err := l.svcCtx.SeqConversationModel.GetSeqConversation(ctx, req.ConversationID)
	if err != nil {
		l.Errorf("get seq conversation failed, convID: %s, err: %v", req.ConversationID, err)
		return nil, err
	}
	hasReadSeq := req.HasReadSeq
	if hasReadSeq > conversation.MaxSeq {
		hasReadSeq = conversation.MaxSeq
	}
	err = l.svcCtx.SeqUserModel.SetUserReadSeq(ctx, req.UserID, req.ConversationID, hasReadSeq)
	if err != nil {
		l.Errorf("set conversation has read seq failed, userID: %s, convID: %s, err: %v", req.UserID, req.ConversationID, err)
		return nil, err
	}
	l.Infof("set conversation has read seq success, userID: %s, convID: %s, seq: %d",
		req.UserID, req.ConversationID, hasReadSeq)
	return &pbmsg.SetConversationHasReadSeqResp{}, nil
}

// requireUserSeqBoundaryOperator 校验调用方是否有权调整目标用户的会话 seq 边界：
//   - IM 管理员：可调整任意用户；
//   - 用户本人：退群/重新入群等边界由自身触发；
//   - 群主/群管理员：踢人或邀请成员时需要调整被操作成员的可见边界。
//
// 该 RPC 未暴露到 API 网关，仅在服务间调用；若一律要求 IM 管理员，
// 退群冻结、重新入群解冻、踢人/邀请时的边界调整都会静默失败。
func (l *Logic) requireUserSeqBoundaryOperator(ctx context.Context, conversationID string, userIDs []string) error {
	opUserID := mcontext.GetOpUserIDFromContext(ctx)
	isAdmin, err := l.svcCtx.AuthVerifier.IsIMAdmin(ctx, opUserID)
	if err != nil {
		l.Errorf("check admin failed, opUserID=%s err=%v", opUserID, err)
		return errx.InternalError.WrapWithError(err)
	}
	if isAdmin {
		return nil
	}

	allSelf := opUserID != ""
	for _, userID := range userIDs {
		if userID != opUserID {
			allSelf = false
			break
		}
	}
	if allSelf {
		return nil
	}

	if !msgprocessor.IsGroupConversationID(conversationID) {
		l.Errorf("not admin, opUserID=%s conversationID=%s", opUserID, conversationID)
		return errx.NoPermissionError
	}
	groupID := strings.TrimPrefix(strings.TrimPrefix(conversationID, "sg_"), "g_")
	memberResp, err := l.svcCtx.GroupService.GetGroupMemberCache(ctx, &pbgroup.GetGroupMemberCacheReq{
		GroupID:       groupID,
		GroupMemberID: opUserID,
	})
	if err != nil {
		l.Errorf("get group member cache failed, groupID: %s, opUserID: %s, err: %v", groupID, opUserID, err)
		return errx.InternalError.WrapWithError(err)
	}
	if memberResp.GetMember().GetRoleLevel() < constant.GroupAdmin {
		l.Errorf("not group admin, opUserID=%s groupID=%s", opUserID, groupID)
		return errx.NoPermissionError
	}
	return nil
}

func (l *Logic) SetUserConversationMaxSeq(ctx context.Context, req *pbmsg.SetUserConversationMaxSeqReq) (*pbmsg.SetUserConversationMaxSeqResp, error) {
	if err := l.requireUserSeqBoundaryOperator(ctx, req.ConversationID, req.OwnerUserID); err != nil {
		return nil, err
	}

	conversation, err := l.svcCtx.SeqConversationModel.GetSeqConversation(ctx, req.ConversationID)
	if err != nil {
		l.Errorf("get seq conversation failed, convID: %s, err: %v", req.ConversationID, err)
		return nil, err
	}

	maxSeq := req.MaxSeq
	if maxSeq > 0 {
		maxSeq = sequser.EffectiveMaxSeq(req.MaxSeq, conversation.MaxSeq)
	}
	for _, userID := range req.OwnerUserID {
		if err := l.svcCtx.SeqUserModel.SetUserMaxSeq(ctx, userID, req.ConversationID, maxSeq); err != nil {
			l.Errorf("set user conversation max seq failed, userID: %s, convID: %s, err: %v",
				userID, req.ConversationID, err)
			return nil, err
		}
	}
	l.Infof("set user conversation max seq success, convID: %s, userCount: %d, maxSeq: %d",
		req.ConversationID, len(req.OwnerUserID), maxSeq)
	return &pbmsg.SetUserConversationMaxSeqResp{}, nil
}

func (l *Logic) SetUserConversationMinSeq(ctx context.Context, req *pbmsg.SetUserConversationMinSeqReq) (*pbmsg.SetUserConversationMinSeqResp, error) {
	err := l.requireAdmin()
	if err != nil {
		return nil, err
	}

	conversation, err := l.svcCtx.SeqConversationModel.GetSeqConversation(ctx, req.ConversationID)
	if err != nil {
		l.Errorf("get seq conversation failed, convID: %s, err: %v", req.ConversationID, err)
		return nil, err
	}
	for _, userID := range req.OwnerUserID {
		if err := l.svcCtx.SeqUserModel.SetUserMinSeq(ctx, userID, req.ConversationID, sequser.EffectiveMinSeq(req.MinSeq, conversation.MinSeq)); err != nil {
			l.Errorf("set user conversation min seq failed, userID: %s, convID: %s, err: %v",
				userID, req.ConversationID, err)
			return nil, err
		}
	}
	l.Infof("set user conversation min seq success, convID: %s, userCount: %d",
		req.ConversationID, len(req.OwnerUserID))
	return &pbmsg.SetUserConversationMinSeqResp{}, nil
}

func (l *Logic) SetUserConversationsMinSeq(ctx context.Context, req *pbmsg.SetUserConversationsMinSeqReq) (*pbmsg.SetUserConversationsMinSeqResp, error) {
	err := l.requireAdmin()
	if err != nil {
		return nil, err
	}

	conversation, err := l.svcCtx.SeqConversationModel.GetSeqConversation(ctx, req.ConversationID)
	if err != nil {
		l.Errorf("get seq conversation failed, convID: %s, err: %v", req.ConversationID, err)
		return nil, err
	}
	minSeq := sequser.EffectiveMinSeq(req.Seq, conversation.MinSeq)
	for _, userID := range req.UserIDs {
		if err := l.svcCtx.SeqUserModel.SetUserMinSeq(ctx, userID, req.ConversationID, minSeq); err != nil {
			l.Errorf("set user conversations min seq failed, userID: %s, convID: %s, err: %v",
				userID, req.ConversationID, err)
			return nil, err
		}
	}
	l.Infof("set user conversations min seq success, convID: %s, userCount: %d, minSeq: %d",
		req.ConversationID, len(req.UserIDs), minSeq)
	return &pbmsg.SetUserConversationsMinSeqResp{}, nil
}
