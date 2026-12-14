package seqconversation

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

type stubSeqConversationModel struct {
	SeqConversationModel // 未实现的方法不参与测试

	mu   sync.Mutex
	rows map[string]*model.SeqConversation

	nBatch  atomic.Int32
	nSingle atomic.Int32
	nSet    atomic.Int32
}

func newStubSeqConversationModel() *stubSeqConversationModel {
	return &stubSeqConversationModel{rows: make(map[string]*model.SeqConversation)}
}

func (s *stubSeqConversationModel) BatchGetConversationSeqs(_ context.Context, convIDs []string) (map[string]*model.SeqConversation, error) {
	s.nBatch.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make(map[string]*model.SeqConversation, len(convIDs))
	for _, convID := range convIDs {
		if row, ok := s.rows[convID]; ok {
			cp := *row
			result[convID] = &cp
		}
	}
	return result, nil
}

func (s *stubSeqConversationModel) GetSeqConversation(_ context.Context, convID string) (*model.SeqConversation, error) {
	s.nSingle.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[convID]
	if !ok {
		return nil, ErrSeqConversationNotFound
	}
	cp := *row
	return &cp, nil
}

func (s *stubSeqConversationModel) SetConversationMaxSeq(_ context.Context, convID string, maxSeq int64) error {
	s.nSet.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[convID]
	if !ok {
		row = &model.SeqConversation{ConversationID: convID}
		s.rows[convID] = row
	}
	row.MaxSeq = maxSeq
	row.UpdatedAt = time.Now()
	return nil
}

func newSeqConversationHarness(t *testing.T) (*stubSeqConversationModel, SeqConversationModel, goredis.UniversalClient) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	stub := newStubSeqConversationModel()
	return stub, NewCachedSeqConversationModel(stub, rdb, syncx.NewSingleFlight()), rdb
}

func TestCachedSeqConversation_BatchAndMaxSeq(t *testing.T) {
	stub, cached, rdb := newSeqConversationHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	now := time.Now()
	stub.rows["c1"] = &model.SeqConversation{ConversationID: "c1", MaxSeq: 10, MinSeq: 1, UpdatedAt: now}
	stub.rows["c2"] = &model.SeqConversation{ConversationID: "c2", MaxSeq: 20, MinSeq: 1, UpdatedAt: now}

	seqs, err := cached.BatchGetConversationSeqs(ctx, []string{"c1", "c2", "c3"})
	assert.NoError(t, err)
	assert.Len(t, seqs, 2)
	assert.Equal(t, int32(1), stub.nBatch.Load())

	seqs, err = cached.BatchGetConversationSeqs(ctx, []string{"c1", "c2", "c3"})
	assert.NoError(t, err)
	assert.Len(t, seqs, 2)
	assert.Equal(t, int32(1), stub.nBatch.Load(), "第二轮应全部命中缓存/空值标记")

	// GetConversationMaxSeq 复用整行缓存
	maxSeq, err := cached.GetConversationMaxSeq(ctx, "c1")
	assert.NoError(t, err)
	assert.Equal(t, int64(10), maxSeq)
	assert.Equal(t, int32(0), stub.nSingle.Load(), "批量缓存已填充，不应再回源")

	// 写入后必须失效，避免 seq 分配器恢复时读到旧水位
	assert.NoError(t, cached.SetConversationMaxSeq(ctx, "c1", 15))
	maxSeq, err = cached.GetConversationMaxSeq(ctx, "c1")
	assert.NoError(t, err)
	assert.Equal(t, int64(15), maxSeq)
	assert.Equal(t, int32(1), stub.nSingle.Load())
}
