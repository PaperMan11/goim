package conversation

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

type stubConversationModel struct {
	ConversationModel // 未实现的方法不参与测试

	mu   sync.Mutex
	rows map[string]*model.Conversation

	nFind      atomic.Int32
	nFindBatch atomic.Int32
	nUpdate    atomic.Int32
}

func newStubConversationModel() *stubConversationModel {
	return &stubConversationModel{rows: make(map[string]*model.Conversation)}
}

func convRowKey(owner, convID string) string { return owner + "|" + convID }

func (s *stubConversationModel) put(conv *model.Conversation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *conv
	s.rows[convRowKey(conv.OwnerUserID, conv.ConversationID)] = &cp
}

func (s *stubConversationModel) FindConversation(_ context.Context, owner, convID string) (*model.Conversation, error) {
	s.nFind.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[convRowKey(owner, convID)]
	if !ok {
		return nil, ErrConversationNotFound
	}
	cp := *row
	return &cp, nil
}

func (s *stubConversationModel) FindConversationsByIDs(_ context.Context, owner string, convIDs []string) ([]*model.Conversation, error) {
	s.nFindBatch.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]*model.Conversation, 0, len(convIDs))
	for _, convID := range convIDs {
		if row, ok := s.rows[convRowKey(owner, convID)]; ok {
			cp := *row
			result = append(result, &cp)
		}
	}
	return result, nil
}

func (s *stubConversationModel) UpdateConversation(_ context.Context, owner, convID string, updates map[string]any) error {
	s.nUpdate.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if row, ok := s.rows[convRowKey(owner, convID)]; ok {
		if v, ok2 := updates["attached_info"].(string); ok2 {
			row.AttachedInfo = v
		}
		row.UpdatedAt = time.Now()
	}
	return nil
}

func newConversationHarness(t *testing.T) (*stubConversationModel, ConversationModel, *miniredis.Miniredis, goredis.UniversalClient) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	stub := newStubConversationModel()
	return stub, NewCachedConversationModel(stub, rdb, syncx.NewSingleFlight()), mr, rdb
}

// 同一 conversationID 在单聊双方名下各有一条记录，缓存必须按 owner 隔离，
// 否则 A 写入后 B 会读到自己不存在的错误结果。
func TestCachedConversation_OwnerIsolation(t *testing.T) {
	stub, cached, _, rdb := newConversationHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	stub.put(&model.Conversation{OwnerUserID: "A", ConversationID: "si_A_B", AttachedInfo: "a-view"})
	stub.put(&model.Conversation{OwnerUserID: "B", ConversationID: "si_A_B", AttachedInfo: "b-view"})

	convA, err := cached.FindConversation(ctx, "A", "si_A_B")
	assert.NoError(t, err)
	assert.Equal(t, "a-view", convA.AttachedInfo)

	convB, err := cached.FindConversation(ctx, "B", "si_A_B")
	assert.NoError(t, err)
	assert.Equal(t, "b-view", convB.AttachedInfo, "B 不应读到 A 的缓存")
	assert.Equal(t, int32(2), stub.nFind.Load())

	// 双方第二次查询都命中各自缓存
	_, err = cached.FindConversation(ctx, "A", "si_A_B")
	assert.NoError(t, err)
	_, err = cached.FindConversation(ctx, "B", "si_A_B")
	assert.NoError(t, err)
	assert.Equal(t, int32(2), stub.nFind.Load(), "owner 维度缓存应各自命中")
}

func TestCachedConversation_FindByIDsOwnerScoped(t *testing.T) {
	stub, cached, _, rdb := newConversationHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	stub.put(&model.Conversation{OwnerUserID: "A", ConversationID: "sg_g1", AttachedInfo: "a-view"})
	stub.put(&model.Conversation{OwnerUserID: "B", ConversationID: "sg_g1", AttachedInfo: "b-view"})

	convs, err := cached.FindConversationsByIDs(ctx, "B", []string{"sg_g1"})
	assert.NoError(t, err)
	assert.Len(t, convs, 1)
	assert.Equal(t, "B", convs[0].OwnerUserID)
	assert.Equal(t, "b-view", convs[0].AttachedInfo)

	convs, err = cached.FindConversationsByIDs(ctx, "B", []string{"sg_g1"})
	assert.NoError(t, err)
	assert.Len(t, convs, 1)
	assert.Equal(t, int32(1), stub.nFind.Load(), "第二轮应全部命中缓存")
	assert.Equal(t, int32(0), stub.nFindBatch.Load())
}

func TestCachedConversation_UpdateInvalidatesOwnerKey(t *testing.T) {
	stub, cached, _, rdb := newConversationHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	stub.put(&model.Conversation{OwnerUserID: "A", ConversationID: "si_A_B", AttachedInfo: "old"})

	_, err := cached.FindConversation(ctx, "A", "si_A_B")
	assert.NoError(t, err)

	err = cached.UpdateConversation(ctx, "A", "si_A_B", map[string]any{"attached_info": "new"})
	assert.NoError(t, err)

	conv, err := cached.FindConversation(ctx, "A", "si_A_B")
	assert.NoError(t, err)
	assert.Equal(t, "new", conv.AttachedInfo)
	assert.Equal(t, int32(2), stub.nFind.Load(), "更新后必须重新回源")
}
