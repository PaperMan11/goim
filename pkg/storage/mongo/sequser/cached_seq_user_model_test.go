package sequser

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

type stubSeqUserModel struct {
	SeqUserModel // 未实现的方法不参与测试

	mu   sync.Mutex
	rows map[string]*model.SeqUser

	nBatch  atomic.Int32
	nSingle atomic.Int32
	nSet    atomic.Int32
}

func newStubSeqUserModel() *stubSeqUserModel {
	return &stubSeqUserModel{rows: make(map[string]*model.SeqUser)}
}

func (s *stubSeqUserModel) BatchGetUserSeqs(_ context.Context, userID string, convIDs []string) (map[string]*model.SeqUser, error) {
	s.nBatch.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make(map[string]*model.SeqUser, len(convIDs))
	for _, convID := range convIDs {
		if row, ok := s.rows[userID+"|"+convID]; ok {
			cp := *row
			result[convID] = &cp
		}
	}
	return result, nil
}

func (s *stubSeqUserModel) GetUserSeq(_ context.Context, userID, convID string) (*model.SeqUser, error) {
	s.nSingle.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[userID+"|"+convID]
	if !ok {
		return nil, ErrSeqUserNotFound
	}
	cp := *row
	return &cp, nil
}

func (s *stubSeqUserModel) SetUserReadSeq(_ context.Context, userID, convID string, readSeq int64) error {
	s.nSet.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[userID+"|"+convID]
	if !ok {
		row = &model.SeqUser{UserID: userID, ConversationID: convID}
		s.rows[userID+"|"+convID] = row
	}
	row.ReadSeq = readSeq
	row.UpdatedAt = time.Now()
	return nil
}

func newSeqUserHarness(t *testing.T) (*stubSeqUserModel, SeqUserModel, goredis.UniversalClient) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	stub := newStubSeqUserModel()
	return stub, NewCachedSeqUserModel(stub, rdb, syncx.NewSingleFlight()), rdb
}

func TestCachedSeqUser_BatchGetUserSeqs(t *testing.T) {
	stub, cached, rdb := newSeqUserHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	now := time.Now()
	stub.rows["u1|c1"] = &model.SeqUser{UserID: "u1", ConversationID: "c1", ReadSeq: 5, MaxSeq: 10, UpdatedAt: now}
	stub.rows["u1|c2"] = &model.SeqUser{UserID: "u1", ConversationID: "c2", ReadSeq: 2, MaxSeq: 8, UpdatedAt: now}

	seqs, err := cached.BatchGetUserSeqs(ctx, "u1", []string{"c1", "c2", "c3"})
	assert.NoError(t, err)
	assert.Len(t, seqs, 2)
	assert.Equal(t, int32(1), stub.nBatch.Load())

	seqs, err = cached.BatchGetUserSeqs(ctx, "u1", []string{"c1", "c2", "c3"})
	assert.NoError(t, err)
	assert.Len(t, seqs, 2)
	assert.Equal(t, int32(1), stub.nBatch.Load(), "第二轮应全部命中缓存/空值标记")

	// 批量已读 seq 复用同一个缓存，不应再回源
	readSeqs, err := cached.BatchGetUserReadSeqs(ctx, "u1", []string{"c1", "c2"})
	assert.NoError(t, err)
	assert.Equal(t, int64(5), readSeqs["c1"])
	assert.Equal(t, int64(2), readSeqs["c2"])
	assert.Equal(t, int32(1), stub.nBatch.Load())
}

func TestCachedSeqUser_SetInvalidatesCache(t *testing.T) {
	stub, cached, rdb := newSeqUserHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	now := time.Now()
	stub.rows["u1|c1"] = &model.SeqUser{UserID: "u1", ConversationID: "c1", ReadSeq: 1, MaxSeq: 10, UpdatedAt: now}

	_, err := cached.BatchGetUserSeqs(ctx, "u1", []string{"c1"})
	assert.NoError(t, err)
	assert.Equal(t, int32(1), stub.nBatch.Load())

	assert.NoError(t, cached.SetUserReadSeq(ctx, "u1", "c1", 9))

	seq, err := cached.GetUserSeq(ctx, "u1", "c1")
	assert.NoError(t, err)
	assert.Equal(t, int64(9), seq.ReadSeq)
	assert.Equal(t, int32(1), stub.nSingle.Load(), "写后 GetUserSeq 必须重新回源")
}
