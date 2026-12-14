package group

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PaperMan11/goim/pkg/storage/model"
	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/zeromicro/go-zero/core/syncx"
)

type stubGroupModel struct {
	GroupModel // 未实现的方法不参与测试

	mu      sync.Mutex
	members map[string]*model.GroupMember

	nFindMember      atomic.Int32
	nFindMembersByID atomic.Int32
	nIncrMemberCount atomic.Int32
}

func newStubGroupModel() *stubGroupModel {
	return &stubGroupModel{members: make(map[string]*model.GroupMember)}
}

func (s *stubGroupModel) FindMember(_ context.Context, groupID, userID string) (*model.GroupMember, error) {
	s.nFindMember.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.members[groupID+"|"+userID]
	if !ok {
		return nil, ErrGroupMemberNotFound
	}
	cp := *row
	return &cp, nil
}

func (s *stubGroupModel) FindMembersByIDs(_ context.Context, groupID string, userIDs []string) ([]*model.GroupMember, error) {
	s.nFindMembersByID.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]*model.GroupMember, 0, len(userIDs))
	for _, uid := range userIDs {
		if row, ok := s.members[groupID+"|"+uid]; ok {
			cp := *row
			result = append(result, &cp)
		}
	}
	return result, nil
}

func (s *stubGroupModel) IncrMemberCount(_ context.Context, _ string, _ int) error {
	s.nIncrMemberCount.Add(1)
	return nil
}

func newGroupHarness(t *testing.T) (*stubGroupModel, GroupModel, *miniredis.Miniredis, goredis.UniversalClient) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	stub := newStubGroupModel()
	return stub, NewCachedGroupModel(stub, rdb, syncx.NewSingleFlight()), mr, rdb
}

func TestCachedGroup_FindMembersByIDs(t *testing.T) {
	stub, cached, _, rdb := newGroupHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	now := time.Now()
	stub.members["g1|u1"] = &model.GroupMember{GroupID: "g1", UserID: "u1", UpdatedAt: now}
	stub.members["g1|u2"] = &model.GroupMember{GroupID: "g1", UserID: "u2", UpdatedAt: now}

	members, err := cached.FindMembersByIDs(ctx, "g1", []string{"u1", "u2", "u3"})
	assert.NoError(t, err)
	assert.Len(t, members, 2)
	assert.Equal(t, int32(1), stub.nFindMembersByID.Load(), "未命中成员合并为一次批量查询")
	assert.Equal(t, int32(0), stub.nFindMember.Load(), "不应逐个成员打 DB")

	members, err = cached.FindMembersByIDs(ctx, "g1", []string{"u1", "u2", "u3"})
	assert.NoError(t, err)
	assert.Len(t, members, 2)
	assert.Equal(t, int32(1), stub.nFindMembersByID.Load(), "第二轮应全部命中缓存/空值标记")
	assert.Equal(t, int32(0), stub.nFindMember.Load())
}

// IncrMemberCount 改动的是群文档上的 member_count，群信息缓存必须同步失效。
func TestCachedGroup_IncrMemberCountInvalidatesGroupInfo(t *testing.T) {
	_, cached, mr, rdb := newGroupHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	infoKey := GetGroupInfoKey("g1")
	countKey := GetGroupMemberCountKey("g1")

	_, err := sredis.CacheSetCASString(ctx, rdb, infoKey, "cached", 1, 600)
	assert.NoError(t, err)
	_, err = sredis.CacheSetCASString(ctx, rdb, countKey, "3", 1, 600)
	assert.NoError(t, err)
	assert.True(t, mr.Exists(infoKey))
	assert.True(t, mr.Exists(countKey))

	assert.NoError(t, cached.IncrMemberCount(ctx, "g1", 1))
	assert.False(t, mr.Exists(infoKey), "群信息缓存必须失效")
	assert.False(t, mr.Exists(countKey), "成员数缓存必须失效")
}
