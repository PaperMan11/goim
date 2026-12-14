package msg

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

type stubMsgModel struct {
	MsgModel // 未实现的方法不参与测试

	mu    sync.Mutex
	infos map[int64]*model.MsgInfoModel

	nInfo   atomic.Int32
	nRevoke atomic.Int32
}

func newStubMsgModel() *stubMsgModel {
	return &stubMsgModel{infos: make(map[int64]*model.MsgInfoModel)}
}

func (s *stubMsgModel) FindInfoBySeq(_ context.Context, _ string, seq int64) (*model.MsgInfoModel, error) {
	s.nInfo.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.infos[seq]
	if !ok {
		return nil, ErrMsgNotFound
	}
	cp := *row
	if row.Msg != nil {
		msg := *row.Msg
		cp.Msg = &msg
	}
	if row.Revoke != nil {
		revoke := *row.Revoke
		cp.Revoke = &revoke
	}
	return &cp, nil
}

func (s *stubMsgModel) UpdateRevoke(_ context.Context, _ string, seq int64, revoke *model.RevokeModel) error {
	s.nRevoke.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if row, ok := s.infos[seq]; ok {
		cp := *revoke
		row.Revoke = &cp
	}
	return nil
}

func newMsgHarness(t *testing.T) (*stubMsgModel, MsgModel, goredis.UniversalClient) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	stub := newStubMsgModel()
	return stub, NewCachedMsgModel(stub, rdb, syncx.NewSingleFlight()), rdb
}

func TestCachedMsg_FindInfoBySeq(t *testing.T) {
	stub, cached, rdb := newMsgHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	stub.infos[5] = &model.MsgInfoModel{
		Msg: &model.MsgDataModel{ServerMsgID: "s5", Seq: 5, SendTime: time.Now().UnixMilli()},
	}

	info, err := cached.FindInfoBySeq(ctx, "c1", 5)
	assert.NoError(t, err)
	assert.Equal(t, "s5", info.Msg.ServerMsgID)
	assert.Equal(t, int32(1), stub.nInfo.Load())

	info, err = cached.FindInfoBySeq(ctx, "c1", 5)
	assert.NoError(t, err)
	assert.Equal(t, "s5", info.Msg.ServerMsgID)
	assert.Equal(t, int32(1), stub.nInfo.Load(), "第二次应命中缓存")

	// 撤回后完整槽位缓存必须失效
	assert.NoError(t, cached.UpdateRevoke(ctx, "c1", 5, &model.RevokeModel{UserID: "u1", Time: time.Now().UnixMilli()}))
	assert.Equal(t, int32(1), stub.nRevoke.Load())

	info, err = cached.FindInfoBySeq(ctx, "c1", 5)
	assert.NoError(t, err)
	assert.NotNil(t, info.Revoke, "撤回后应读到新的槽位")
	assert.Equal(t, int32(2), stub.nInfo.Load())

	// 不存在的 seq：第一次回源并写空值标记，第二次不再回源
	_, err = cached.FindInfoBySeq(ctx, "c1", 6)
	assert.ErrorIs(t, err, ErrMsgNotFound)
	_, err = cached.FindInfoBySeq(ctx, "c1", 6)
	assert.ErrorIs(t, err, ErrMsgNotFound)
	assert.Equal(t, int32(3), stub.nInfo.Load(), "空值标记应挡住回源")
}
