package relationservice

import (
	"context"

	"github.com/PaperMan11/goim/pkg/cachex"
	"github.com/PaperMan11/goim/pkg/protocol/constant"
	pbrelation "github.com/PaperMan11/goim/pkg/protocol/relation"
	"github.com/PaperMan11/goim/pkg/rpcclient/relationservice"
	"google.golang.org/grpc"
)

type RelationServiceWrapperCache interface {
	relationservice.RelationService
}

type RelationService struct {
	relationservice.RelationService
	cache cachex.Cache
}

func NewRelationServiceWrapperCache(relationService relationservice.RelationService, cache cachex.Cache, enableCache bool) RelationServiceWrapperCache {
	if !enableCache || cache == nil {
		return &RelationService{
			RelationService: relationService,
			cache:           nil,
		}
	}
	return &RelationService{
		RelationService: relationService,
		cache:           cache,
	}
}

// 获取好友ID列表
func (s *RelationService) GetFriendIDs(ctx context.Context, in *pbrelation.GetFriendIDsReq, opts ...grpc.CallOption) (*pbrelation.GetFriendIDsResp, error) {
	if s.cache == nil {
		return s.RelationService.GetFriendIDs(ctx, in, opts...)
	}
	key := cachex.FriendIDsKey(in.UserID)
	resp, err := s.cache.Take(ctx, cachex.MethodRelationGetFriendIDs, key, cachex.EntityRelation, func() (any, error) {
		return s.RelationService.GetFriendIDs(ctx, in, opts...)
	})
	if err != nil {
		return nil, err
	}
	return resp.(*pbrelation.GetFriendIDsResp), nil
}

// deleteFriendIDsCache 失效指定用户的好友ID列表缓存。
// 好友关系是双向的，写操作必须同时失效双方，否则对方会继续读到旧列表。
func (s *RelationService) deleteFriendIDsCache(ctx context.Context, userIDs ...string) {
	if s.cache == nil || len(userIDs) == 0 {
		return
	}
	keys := make([]string, 0, len(userIDs))
	for _, userID := range userIDs {
		if userID == "" {
			continue
		}
		keys = append(keys, cachex.FriendIDsKey(userID))
	}
	s.cache.Invalidate(ctx, cachex.EntityRelation, keys)
}

// 删除好友
func (s *RelationService) DeleteFriend(ctx context.Context, in *pbrelation.DeleteFriendReq, opts ...grpc.CallOption) (*pbrelation.DeleteFriendResp, error) {
	s.deleteFriendIDsCache(ctx, in.OwnerUserID, in.FriendUserID)
	return s.RelationService.DeleteFriend(ctx, in, opts...)
}

// 处理好友申请：仅同意时需要失效双方好友ID列表
func (s *RelationService) RespondFriendApply(ctx context.Context, in *pbrelation.RespondFriendApplyReq, opts ...grpc.CallOption) (*pbrelation.RespondFriendApplyResp, error) {
	if in.HandleResult == constant.FriendResponseAgree {
		s.deleteFriendIDsCache(ctx, in.FromUserID, in.ToUserID)
	}
	return s.RelationService.RespondFriendApply(ctx, in, opts...)
}

// 导入好友关系：失效所有者及全部被导入用户的好友ID列表
func (s *RelationService) ImportFriends(ctx context.Context, in *pbrelation.ImportFriendReq, opts ...grpc.CallOption) (*pbrelation.ImportFriendResp, error) {
	s.deleteFriendIDsCache(ctx, append([]string{in.OwnerUserID}, in.FriendUserIDs...)...)
	return s.RelationService.ImportFriends(ctx, in, opts...)
}
