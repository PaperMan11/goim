package conversationservice

import (
	"context"

	"github.com/PaperMan11/goim/pkg/cachex"
	"github.com/PaperMan11/goim/pkg/rpcclient/conversationservice"
	"google.golang.org/grpc"

	pbconv "github.com/PaperMan11/goim/pkg/protocol/conversation"
)

type ConversationServiceWrapperCache interface {
	conversationservice.ConversationService
	GetSingleConversationRecvMsgOpt(ctx context.Context, userID, conversationID string) (int32, error)
}

type ConversationService struct {
	conversationservice.ConversationService
	cache cachex.Cache
}

func NewConversationServiceWrapperCache(conversationService conversationservice.ConversationService, cache cachex.Cache, enableCache bool) ConversationServiceWrapperCache {
	if !enableCache || cache == nil {
		return &ConversationService{
			ConversationService: conversationService,
			cache:               nil,
		}
	}
	return &ConversationService{
		ConversationService: conversationService,
		cache:               cache,
	}
}

// invalidate 失效会话相关缓存
func (s *ConversationService) invalidate(ctx context.Context, keys []string) {
	if s.cache == nil {
		return
	}
	s.cache.Invalidate(ctx, cachex.EntityConversation, keys)
}

func (s *ConversationService) GetConversation(ctx context.Context, in *pbconv.GetConversationReq, opts ...grpc.CallOption) (*pbconv.GetConversationResp, error) {
	if s.cache == nil {
		return s.ConversationService.GetConversation(ctx, in, opts...)
	}

	key := cachex.UserConversationKey(in.OwnerUserID, in.ConversationID)
	conversation, err := s.cache.Take(ctx, cachex.MethodConversationGetConversation, key, cachex.EntityConversation, func() (any, error) {
		resp, err := s.ConversationService.GetConversation(ctx, in, opts...)
		if err != nil {
			return nil, err
		}
		return resp.Conversation, nil
	})
	if err != nil {
		return nil, err
	}
	return &pbconv.GetConversationResp{
		Conversation: conversation.(*pbconv.Conversation),
	}, nil
}

func (s *ConversationService) SetConversation(ctx context.Context, in *pbconv.SetConversationReq, opts ...grpc.CallOption) (*pbconv.SetConversationResp, error) {
	if s.cache != nil && in.Conversation != nil {
		userConvKey := cachex.UserConversationKey(in.Conversation.OwnerUserID, in.Conversation.ConversationID)
		userConvIDsKey := cachex.UserConversationIDsKey(in.Conversation.OwnerUserID)
		userPinnedIDsKey := cachex.UserPinnedConversationIDsKey(in.Conversation.OwnerUserID)
		s.invalidate(ctx, []string{userConvKey, userConvIDsKey, userPinnedIDsKey})
	}
	return s.ConversationService.SetConversation(ctx, in, opts...)
}

func (s *ConversationService) GetRecvMsgNotNotifyUserIDs(ctx context.Context, in *pbconv.GetRecvMsgNotNotifyUserIDsReq, opts ...grpc.CallOption) (*pbconv.GetRecvMsgNotNotifyUserIDsResp, error) {
	if s.cache == nil {
		return s.ConversationService.GetRecvMsgNotNotifyUserIDs(ctx, in, opts...)
	}

	key := cachex.RecvNotNotifyUserIDsKey(in.GroupID)
	userIDs, err := s.cache.Take(ctx, cachex.MethodConversationGetRecvMsgNotNotifyUserIDs, key, cachex.EntityConversation, func() (any, error) {
		resp, err := s.ConversationService.GetRecvMsgNotNotifyUserIDs(ctx, in, opts...)
		if err != nil {
			return nil, err
		}
		return resp.UserIDs, nil
	})
	if err != nil {
		return nil, err
	}
	return &pbconv.GetRecvMsgNotNotifyUserIDsResp{
		UserIDs: userIDs.([]string),
	}, nil
}

func (s *ConversationService) CreateGroupChatConversations(ctx context.Context, in *pbconv.CreateGroupChatConversationsReq, opts ...grpc.CallOption) (*pbconv.CreateGroupChatConversationsResp, error) {
	if s.cache != nil {
		keys := make([]string, 0)
		for _, userID := range in.UserIDs {
			userConvIDsKey := cachex.UserConversationIDsKey(userID)
			userPinnedIDsKey := cachex.UserPinnedConversationIDsKey(userID)
			keys = append(keys, userConvIDsKey, userPinnedIDsKey)
		}
		s.invalidate(ctx, keys)
	}
	return s.ConversationService.CreateGroupChatConversations(ctx, in, opts...)
}

func (s *ConversationService) SetConversationMaxSeq(ctx context.Context, in *pbconv.SetConversationMaxSeqReq, opts ...grpc.CallOption) (*pbconv.SetConversationMaxSeqResp, error) {
	if s.cache != nil {
		keys := make([]string, 0)
		for _, ownerUserID := range in.OwnerUserID {
			key := cachex.UserConversationKey(ownerUserID, in.ConversationID)
			keys = append(keys, key)
		}
		s.invalidate(ctx, keys)
	}
	return s.ConversationService.SetConversationMaxSeq(ctx, in, opts...)
}

func (s *ConversationService) SetConversationMinSeq(ctx context.Context, in *pbconv.SetConversationMinSeqReq, opts ...grpc.CallOption) (*pbconv.SetConversationMinSeqResp, error) {
	if s.cache != nil {
		keys := make([]string, 0)
		for _, ownerUserID := range in.OwnerUserID {
			key := cachex.UserConversationKey(ownerUserID, in.ConversationID)
			keys = append(keys, key)
		}
		s.invalidate(ctx, keys)
	}
	return s.ConversationService.SetConversationMinSeq(ctx, in, opts...)
}

func (s *ConversationService) GetConversationIDs(ctx context.Context, in *pbconv.GetConversationIDsReq, opts ...grpc.CallOption) (*pbconv.GetConversationIDsResp, error) {
	if s.cache == nil {
		return s.ConversationService.GetConversationIDs(ctx, in, opts...)
	}

	userConvIDsKey := cachex.UserConversationIDsKey(in.UserID)
	conversationIDs, err := s.cache.Take(ctx, cachex.MethodConversationGetConversationIDs, userConvIDsKey, cachex.EntityConversation, func() (any, error) {
		resp, err := s.ConversationService.GetConversationIDs(ctx, in, opts...)
		if err != nil {
			return nil, err
		}
		return resp.ConversationIDs, nil
	})
	if err != nil {
		return nil, err
	}
	return &pbconv.GetConversationIDsResp{
		ConversationIDs: conversationIDs.([]string),
	}, nil
}

func (s *ConversationService) SetConversations(ctx context.Context, in *pbconv.SetConversationsReq, opts ...grpc.CallOption) (*pbconv.SetConversationsResp, error) {
	if s.cache != nil {
		keys := make([]string, 0)
		for _, userID := range in.UserIDs {
			userConvIDsKey := cachex.UserConversationIDsKey(userID)
			userPinnedIDsKey := cachex.UserPinnedConversationIDsKey(userID)
			keys = append(keys, userConvIDsKey, userPinnedIDsKey)
		}
		s.invalidate(ctx, keys)
	}
	return s.ConversationService.SetConversations(ctx, in, opts...)
}

func (s *ConversationService) UpdateConversation(ctx context.Context, in *pbconv.UpdateConversationReq, opts ...grpc.CallOption) (*pbconv.UpdateConversationResp, error) {
	if s.cache != nil && in.ConversationID != "" {
		keys := make([]string, 0)
		for _, userID := range in.UserIDs {
			userConvKey := cachex.UserConversationKey(userID, in.ConversationID)
			userConvIDs := cachex.UserConversationIDsKey(userID)
			userPinnedIDsKey := cachex.UserPinnedConversationIDsKey(userID)
			keys = append(keys, userConvKey, userConvIDs, userPinnedIDsKey)
		}
		s.invalidate(ctx, keys)
	}
	return s.ConversationService.UpdateConversation(ctx, in, opts...)
}

func (s *ConversationService) UpdateConversationsByUser(ctx context.Context, in *pbconv.UpdateConversationsByUserReq, opts ...grpc.CallOption) (*pbconv.UpdateConversationsByUserResp, error) {
	if s.cache != nil && in.UserID != "" {
		key := cachex.UserConversationIDsKey(in.UserID)
		s.invalidate(ctx, []string{key})
	}
	return s.ConversationService.UpdateConversationsByUser(ctx, in, opts...)
}

func (s *ConversationService) DeleteConversations(ctx context.Context, in *pbconv.DeleteConversationsReq, opts ...grpc.CallOption) (*pbconv.DeleteConversationsResp, error) {
	if s.cache != nil && in.OwnerUserID != "" {
		keys := make([]string, 0)
		for _, convID := range in.ConversationIDs {
			userConvKey := cachex.UserConversationKey(in.OwnerUserID, convID)
			keys = append(keys, userConvKey)
		}
		userConvIDsKey := cachex.UserConversationIDsKey(in.OwnerUserID)
		userPinnedIDsKey := cachex.UserPinnedConversationIDsKey(in.OwnerUserID)
		keys = append(keys, userConvIDsKey, userPinnedIDsKey)
		s.invalidate(ctx, keys)
	}
	return s.ConversationService.DeleteConversations(ctx, in, opts...)
}

// 获取置顶会话ID列表
func (s *ConversationService) GetPinnedConversationIDs(ctx context.Context, in *pbconv.GetPinnedConversationIDsReq, opts ...grpc.CallOption) (*pbconv.GetPinnedConversationIDsResp, error) {
	if s.cache == nil {
		return s.ConversationService.GetPinnedConversationIDs(ctx, in, opts...)
	}
	key := cachex.UserPinnedConversationIDsKey(in.UserID)
	pinnedIDs, err := s.cache.Take(ctx, cachex.MethodConversationGetPinnedConversationIDs, key, cachex.EntityConversation, func() (any, error) {
		resp, err := s.ConversationService.GetPinnedConversationIDs(ctx, in, opts...)
		if err != nil {
			return nil, err
		}
		return resp.ConversationIDs, nil
	})
	if err != nil {
		return nil, err
	}
	return &pbconv.GetPinnedConversationIDsResp{
		ConversationIDs: pinnedIDs.([]string),
	}, nil
}

func (s *ConversationService) GetSingleConversationRecvMsgOpt(ctx context.Context, userID, conversationID string) (int32, error) {
	conv, err := s.GetConversation(ctx, &pbconv.GetConversationReq{
		OwnerUserID:    userID,
		ConversationID: conversationID,
	})
	if err != nil {
		return 0, err
	}
	return conv.Conversation.RecvMsgOpt, nil
}
