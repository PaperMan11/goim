package friend

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PaperMan11/goim/pkg/storage/model"
	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/zeromicro/go-zero/core/syncx"
)

type stubFriendModel struct {
	FriendModel // 未实现的方法不参与测试

	mu     sync.Mutex
	blacks map[string]*model.Black

	nFindBlack  atomic.Int32
	nFindBlacks atomic.Int32
}

func newStubFriendModel() *stubFriendModel {
	return &stubFriendModel{blacks: make(map[string]*model.Black)}
}

func (s *stubFriendModel) FindBlack(_ context.Context, owner, blackID string) (*model.Black, error) {
	s.nFindBlack.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.blacks[owner+"|"+blackID]
	if !ok {
		return nil, ErrBlackNotFound
	}
	cp := *row
	return &cp, nil
}

func (s *stubFriendModel) FindBlacksByIDs(_ context.Context, owner string, ids []string) ([]*model.Black, error) {
	s.nFindBlacks.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]*model.Black, 0, len(ids))
	for _, id := range ids {
		if row, ok := s.blacks[owner+"|"+id]; ok {
			cp := *row
			result = append(result, &cp)
		}
	}
	return result, nil
}

func (s *stubFriendModel) InsertBlack(_ context.Context, black *model.Black) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *black
	cp.UpdatedAt = time.Now()
	s.blacks[black.OwnerUserID+"|"+black.BlackUserID] = &cp
	return nil
}

func (s *stubFriendModel) DeleteBlack(_ context.Context, owner, blackID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.blacks, owner+"|"+blackID)
	return nil
}

func newFriendHarness(t *testing.T) (*stubFriendModel, FriendModel, goredis.UniversalClient) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	stub := newStubFriendModel()
	return stub, NewCachedFriendModel(stub, rdb, syncx.NewSingleFlight()), rdb
}

// IsBlack 是消息发送链路的高频校验，必须复用 FindBlack 的单条缓存（含空值标记）。
func TestCachedFriend_IsBlackCache(t *testing.T) {
	stub, cached, rdb := newFriendHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	_ = stub.InsertBlack(ctx, &model.Black{OwnerUserID: "A", BlackUserID: "B"})

	ok, err := cached.IsBlack(ctx, "A", "B")
	assert.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, int32(1), stub.nFindBlack.Load())

	ok, err = cached.IsBlack(ctx, "A", "B")
	assert.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, int32(1), stub.nFindBlack.Load(), "第二次应命中缓存")

	// 不存在的关系：第一次回源并写空值标记，第二次不再回源
	ok, err = cached.IsBlack(ctx, "A", "C")
	assert.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, int32(2), stub.nFindBlack.Load())

	ok, err = cached.IsBlack(ctx, "A", "C")
	assert.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, int32(2), stub.nFindBlack.Load(), "空值标记应挡住回源")

	// 拉黑后必须立即失效
	assert.NoError(t, cached.InsertBlack(ctx, &model.Black{OwnerUserID: "A", BlackUserID: "C"}))
	ok, err = cached.IsBlack(ctx, "A", "C")
	assert.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, int32(3), stub.nFindBlack.Load(), "写后应重新回源")
}

func TestCachedFriend_FindBlacksByIDs(t *testing.T) {
	stub, cached, rdb := newFriendHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	_ = stub.InsertBlack(ctx, &model.Black{OwnerUserID: "A", BlackUserID: "B"})
	_ = stub.InsertBlack(ctx, &model.Black{OwnerUserID: "A", BlackUserID: "C"})

	blacks, err := cached.FindBlacksByIDs(ctx, "A", []string{"B", "C", "D"})
	assert.NoError(t, err)
	assert.Len(t, blacks, 2)
	assert.Equal(t, int32(1), stub.nFindBlacks.Load())

	blacks, err = cached.FindBlacksByIDs(ctx, "A", []string{"B", "C", "D"})
	assert.NoError(t, err)
	assert.Len(t, blacks, 2)
	assert.Equal(t, int32(1), stub.nFindBlacks.Load(), "第二轮应完全命中缓存/空值标记")
}
