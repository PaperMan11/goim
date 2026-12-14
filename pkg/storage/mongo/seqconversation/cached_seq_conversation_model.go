package seqconversation

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"sort"
	"strings"

	"github.com/PaperMan11/goim/pkg/storage/model"
	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
	"github.com/PaperMan11/goim/pkg/utils/randx"
	"github.com/PaperMan11/goim/pkg/utils/timex"
	goredis "github.com/redis/go-redis/v9"
	"github.com/zeromicro/go-zero/core/syncx"
)

type cachedSeqConversationModel struct {
	SeqConversationModel
	redis   goredis.UniversalClient
	barrier syncx.SingleFlight
}

func NewCachedSeqConversationModel(inner SeqConversationModel, rdb goredis.UniversalClient, barrier syncx.SingleFlight) SeqConversationModel {
	return &cachedSeqConversationModel{
		SeqConversationModel: inner,
		redis:                rdb,
		barrier:              barrier,
	}
}

func (m *cachedSeqConversationModel) jitterTTL(baseSeconds int) int {
	return randx.JitterInt(baseSeconds, ttlJitterRatioPct)
}

func (m *cachedSeqConversationModel) SetConversationMaxSeq(ctx context.Context, conversationID string, maxSeq int64) error {
	err := m.SeqConversationModel.SetConversationMaxSeq(ctx, conversationID, maxSeq)
	if err != nil {
		return err
	}
	sredis.CacheDelDouble(ctx, m.redis, GetSeqConvKey(conversationID))
	return nil
}

func (m *cachedSeqConversationModel) SetConversationMinSeq(ctx context.Context, conversationID string, minSeq int64) error {
	err := m.SeqConversationModel.SetConversationMinSeq(ctx, conversationID, minSeq)
	if err != nil {
		return err
	}
	sredis.CacheDelDouble(ctx, m.redis, GetSeqConvKey(conversationID))
	return nil
}

func (m *cachedSeqConversationModel) BatchGetConversationSeqs(ctx context.Context, conversationIDs []string) (map[string]*model.SeqConversation, error) {
	if m.redis == nil {
		return m.SeqConversationModel.BatchGetConversationSeqs(ctx, conversationIDs)
	}

	result := make(map[string]*model.SeqConversation, len(conversationIDs))
	if len(conversationIDs) == 0 {
		return result, nil
	}

	missIDs := make([]string, 0, len(conversationIDs))
	for _, convID := range conversationIDs {
		var seq model.SeqConversation
		found, err := sredis.CacheGet(ctx, m.redis, GetSeqConvKey(convID), &seq)
		if err != nil {
			return nil, err
		}
		if found {
			// found 且 ConversationID 为空表示空值标记：确认该会话无 seq 记录
			if seq.ConversationID != "" {
				result[convID] = &seq
			}
			continue
		}
		missIDs = append(missIDs, convID)
	}

	if len(missIDs) == 0 {
		return result, nil
	}

	sort.Strings(missIDs)
	sum := sha1.Sum([]byte(strings.Join(missIDs, ",")))
	sfKey := sfKeyPrefixSeqConvBatch + hex.EncodeToString(sum[:])

	_, err := m.barrier.Do(sfKey, func() (any, error) {
		realMiss := make([]string, 0, len(missIDs))
		for _, convID := range missIDs {
			var seq model.SeqConversation
			found, errLoad := sredis.CacheGet(ctx, m.redis, GetSeqConvKey(convID), &seq)
			if errLoad != nil {
				return nil, errLoad
			}
			if !found {
				realMiss = append(realMiss, convID)
			}
		}
		if len(realMiss) == 0 {
			return struct{}{}, nil
		}

		dbSeqs, errDB := m.SeqConversationModel.BatchGetConversationSeqs(ctx, realMiss)
		if errDB != nil {
			return nil, errDB
		}
		for _, convID := range realMiss {
			seq, ok := dbSeqs[convID]
			if !ok || seq == nil {
				_, _ = sredis.CacheSetCAS(ctx, m.redis, GetSeqConvKey(convID), nil, 0, m.jitterTTL(seqNilExpireSeconds))
				continue
			}
			version := seq.UpdatedAt.UnixMilli()
			if version <= 0 {
				version = timex.UnixMilli()
			}
			_, _ = sredis.CacheSetCAS(ctx, m.redis, GetSeqConvKey(convID), seq, version, m.jitterTTL(seqDefaultExpireSeconds))
		}
		return struct{}{}, nil
	})
	if err != nil {
		return nil, err
	}

	for _, convID := range missIDs {
		var seq model.SeqConversation
		found, err2 := sredis.CacheGet(ctx, m.redis, GetSeqConvKey(convID), &seq)
		if err2 != nil {
			return nil, err2
		}
		if found && seq.ConversationID != "" {
			result[convID] = &seq
		}
	}

	return result, nil
}

// GetConversationMaxSeq / GetConversationMinSeq 复用整行缓存：SetConversationMaxSeq/MinSeq
// 每次写入都会失效 key（消息落库路径每条消息都会推进 maxSeq），因此不会读到长期旧值。
func (m *cachedSeqConversationModel) GetConversationMaxSeq(ctx context.Context, conversationID string) (int64, error) {
	seq, err := m.GetSeqConversation(ctx, conversationID)
	if err != nil {
		return 0, err
	}
	return seq.MaxSeq, nil
}

func (m *cachedSeqConversationModel) GetConversationMinSeq(ctx context.Context, conversationID string) (int64, error) {
	seq, err := m.GetSeqConversation(ctx, conversationID)
	if err != nil {
		return 0, err
	}
	return seq.MinSeq, nil
}

func (m *cachedSeqConversationModel) GetSeqConversation(ctx context.Context, conversationID string) (*model.SeqConversation, error) {
	if m.redis == nil {
		return m.SeqConversationModel.GetSeqConversation(ctx, conversationID)
	}

	var seq model.SeqConversation
	key := GetSeqConvKey(conversationID)
	found, err := sredis.CacheGet(ctx, m.redis, key, &seq)
	if err != nil {
		return nil, err
	}
	if found {
		if seq.ConversationID == "" {
			return nil, ErrSeqConversationNotFound
		}
		return &seq, nil
	}

	sfKey := sfKeyPrefixSeqConv + conversationID
	v, err := m.barrier.Do(sfKey, func() (any, error) {
		var innerSeq model.SeqConversation
		found2, err2 := sredis.CacheGet(ctx, m.redis, key, &innerSeq)
		if err2 != nil {
			return nil, err2
		}
		if found2 {
			if innerSeq.ConversationID == "" {
				return nil, ErrSeqConversationNotFound
			}
			return &innerSeq, nil
		}

		dbSeq, err2 := m.SeqConversationModel.GetSeqConversation(ctx, conversationID)
		if err2 != nil {
			if errors.Is(err2, ErrSeqConversationNotFound) {
				_, _ = sredis.CacheSetCAS(ctx, m.redis, key, nil, 0, m.jitterTTL(seqNilExpireSeconds))
			}
			return nil, err2
		}
		version := dbSeq.UpdatedAt.UnixMilli()
		if version <= 0 {
			version = timex.UnixMilli()
		}
		_, _ = sredis.CacheSetCAS(ctx, m.redis, key, dbSeq, version, m.jitterTTL(seqDefaultExpireSeconds))
		return dbSeq, nil
	})
	if err != nil {
		if errors.Is(err, ErrSeqConversationNotFound) {
			return nil, ErrSeqConversationNotFound
		}
		return nil, err
	}
	if v == nil {
		return nil, ErrSeqConversationNotFound
	}
	return v.(*model.SeqConversation), nil
}
