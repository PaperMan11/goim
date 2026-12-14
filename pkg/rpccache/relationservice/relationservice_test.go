package relationservice

import (
	"context"
	"testing"
	"time"

	"github.com/PaperMan11/goim/pkg/cachex"
	"github.com/PaperMan11/goim/pkg/localcache"
	"github.com/PaperMan11/goim/pkg/protocol/constant"
	pbrelation "github.com/PaperMan11/goim/pkg/protocol/relation"
	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
)

type stubRelationService struct {
	RelationService // 未实现的方法不参与测试

	friendIDs map[string][]string
	nGet      int
}

func (s *stubRelationService) GetFriendIDs(_ context.Context, in *pbrelation.GetFriendIDsReq, _ ...grpc.CallOption) (*pbrelation.GetFriendIDsResp, error) {
	s.nGet++
	return &pbrelation.GetFriendIDsResp{FriendIDs: s.friendIDs[in.UserID]}, nil
}

func (s *stubRelationService) DeleteFriend(context.Context, *pbrelation.DeleteFriendReq, ...grpc.CallOption) (*pbrelation.DeleteFriendResp, error) {
	return &pbrelation.DeleteFriendResp{}, nil
}

func (s *stubRelationService) RespondFriendApply(context.Context, *pbrelation.RespondFriendApplyReq, ...grpc.CallOption) (*pbrelation.RespondFriendApplyResp, error) {
	return &pbrelation.RespondFriendApplyResp{}, nil
}

func (s *stubRelationService) ImportFriends(context.Context, *pbrelation.ImportFriendReq, ...grpc.CallOption) (*pbrelation.ImportFriendResp, error) {
	return &pbrelation.ImportFriendResp{}, nil
}

func newRelationHarness(t *testing.T) (*stubRelationService, RelationServiceWrapperCache) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})

	cache := localcache.MustNewLocalCache(localcache.CacheConfig{
		Expire: time.Minute,
		Limit:  100,
		Name:   "relation-test",
		Topic:  "goim:rpccache",
	}, rdb)
	cache.Start()
	t.Cleanup(func() {
		_ = cache.Close()
	})

	stub := &stubRelationService{friendIDs: map[string][]string{
		"u1": {"u2"},
		"u2": {"u1"},
	}}
	return stub, NewRelationServiceWrapperCache(stub, cachex.New(cache, rdb, cachex.Config{Enabled: true}), true)
}

// 删除好友是双向操作，必须同时失效双方的好友ID列表缓存，
// 否则被删方会继续读到旧列表，直到 TTL 过期。
func TestRelationWrapper_DeleteFriendInvalidatesBothUsers(t *testing.T) {
	stub, cached := newRelationHarness(t)
	ctx := context.Background()

	_, err := cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u1"})
	assert.NoError(t, err)
	_, err = cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u2"})
	assert.NoError(t, err)
	assert.Equal(t, 2, stub.nGet)

	// 命中缓存
	_, err = cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u1"})
	assert.NoError(t, err)
	assert.Equal(t, 2, stub.nGet)

	_, err = cached.DeleteFriend(ctx, &pbrelation.DeleteFriendReq{OwnerUserID: "u1", FriendUserID: "u2"})
	assert.NoError(t, err)

	_, err = cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u1"})
	assert.NoError(t, err)
	_, err = cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u2"})
	assert.NoError(t, err)
	assert.Equal(t, 4, stub.nGet, "删除好友后双方缓存都必须失效并回源")
}

// 同意好友申请意味着新好友关系建立，同样需要失效双方缓存。
func TestRelationWrapper_RespondFriendApplyInvalidatesBothUsers(t *testing.T) {
	stub, cached := newRelationHarness(t)
	ctx := context.Background()

	_, err := cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u1"})
	assert.NoError(t, err)
	_, err = cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u2"})
	assert.NoError(t, err)
	assert.Equal(t, 2, stub.nGet)

	_, err = cached.RespondFriendApply(ctx, &pbrelation.RespondFriendApplyReq{
		FromUserID:   "u1",
		ToUserID:     "u2",
		HandleResult: constant.FriendResponseAgree,
	})
	assert.NoError(t, err)

	_, err = cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u1"})
	assert.NoError(t, err)
	_, err = cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u2"})
	assert.NoError(t, err)
	assert.Equal(t, 4, stub.nGet)
}

// 拒绝好友申请不会改变好友关系，不应触发回源。
func TestRelationWrapper_RespondFriendApplyRefuseKeepsCache(t *testing.T) {
	stub, cached := newRelationHarness(t)
	ctx := context.Background()

	_, err := cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u1"})
	assert.NoError(t, err)
	assert.Equal(t, 1, stub.nGet)

	_, err = cached.RespondFriendApply(ctx, &pbrelation.RespondFriendApplyReq{
		FromUserID:   "u2",
		ToUserID:     "u1",
		HandleResult: 2,
	})
	assert.NoError(t, err)

	_, err = cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u1"})
	assert.NoError(t, err)
	assert.Equal(t, 1, stub.nGet, "拒绝申请不应失效好友列表缓存")
}

// 导入好友需要失效所有者及被导入用户的好友ID列表。
func TestRelationWrapper_ImportFriendsInvalidatesAll(t *testing.T) {
	stub, cached := newRelationHarness(t)
	ctx := context.Background()

	_, err := cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u1"})
	assert.NoError(t, err)
	_, err = cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u2"})
	assert.NoError(t, err)
	assert.Equal(t, 2, stub.nGet)

	_, err = cached.ImportFriends(ctx, &pbrelation.ImportFriendReq{
		OwnerUserID:   "u1",
		FriendUserIDs: []string{"u2"},
	})
	assert.NoError(t, err)

	_, err = cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u1"})
	assert.NoError(t, err)
	_, err = cached.GetFriendIDs(ctx, &pbrelation.GetFriendIDsReq{UserID: "u2"})
	assert.NoError(t, err)
	assert.Equal(t, 4, stub.nGet)
}
