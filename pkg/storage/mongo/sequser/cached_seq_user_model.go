package sequser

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

type cachedSeqUserModel struct {
	SeqUserModel
	redis   goredis.UniversalClient
	barrier syncx.SingleFlight
}

func NewCachedSeqUserModel(inner SeqUserModel, rdb goredis.UniversalClient, barrier syncx.SingleFlight) SeqUserModel {
	return &cachedSeqUserModel{
		SeqUserModel: inner,
		redis:        rdb,
		barrier:      barrier,
	}
}

func (m *cachedSeqUserModel) jitterTTL(baseSeconds int) int {
	return randx.JitterInt(baseSeconds, ttlJitterRatioPct)
}

func (m *cachedSeqUserModel) SetUserReadSeq(ctx context.Context, userID, conversationID string, readSeq int64) error {
	err := m.SeqUserModel.SetUserReadSeq(ctx, userID, conversationID, readSeq)
	if err != nil {
		return err
	}
	sredis.CacheDelDouble(ctx, m.redis, GetSeqUserKey(userID, conversationID))
	return nil
}

func (m *cachedSeqUserModel) SetUserMaxSeq(ctx context.Context, userID, conversationID string, maxSeq int64) error {
	err := m.SeqUserModel.SetUserMaxSeq(ctx, userID, conversationID, maxSeq)
	if err != nil {
		return err
	}
	sredis.CacheDelDouble(ctx, m.redis, GetSeqUserKey(userID, conversationID))
	return nil
}

func (m *cachedSeqUserModel) SetUserMinSeq(ctx context.Context, userID, conversationID string, minSeq int64) error {
	err := m.SeqUserModel.SetUserMinSeq(ctx, userID, conversationID, minSeq)
	if err != nil {
		return err
	}
	sredis.CacheDelDouble(ctx, m.redis, GetSeqUserKey(userID, conversationID))
	return nil
}

func (m *cachedSeqUserModel) BatchGetUserSeqs(ctx context.Context, userID string, conversationIDs []string) (map[string]*model.SeqUser, error) {
	if m.redis == nil {
		return m.SeqUserModel.BatchGetUserSeqs(ctx, userID, conversationIDs)
	}

	result := make(map[string]*model.SeqUser, len(conversationIDs))
	if len(conversationIDs) == 0 {
		return result, nil
	}

	missIDs := make([]string, 0, len(conversationIDs))
	for _, convID := range conversationIDs {
		var seq model.SeqUser
		found, err := sredis.CacheGet(ctx, m.redis, GetSeqUserKey(userID, convID), &seq)
		if err != nil {
			return nil, err
		}
		if found {
			// found 且 UserID 为空表示空值标记：确认该用户在此会话无 seq 记录
			if seq.UserID != "" {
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
	sum := sha1.Sum([]byte(userID + "," + strings.Join(missIDs, ",")))
	sfKey := sfKeyPrefixSeqUserBatch + hex.EncodeToString(sum[:])

	_, err := m.barrier.Do(sfKey, func() (any, error) {
		realMiss := make([]string, 0, len(missIDs))
		for _, convID := range missIDs {
			var seq model.SeqUser
			found, errLoad := sredis.CacheGet(ctx, m.redis, GetSeqUserKey(userID, convID), &seq)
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

		dbSeqs, errDB := m.SeqUserModel.BatchGetUserSeqs(ctx, userID, realMiss)
		if errDB != nil {
			return nil, errDB
		}
		for _, convID := range realMiss {
			seq, ok := dbSeqs[convID]
			if !ok || seq == nil {
				_, _ = sredis.CacheSetCAS(ctx, m.redis, GetSeqUserKey(userID, convID), nil, 0, m.jitterTTL(userSeqNilExpireSeconds))
				continue
			}
			version := seq.UpdatedAt.UnixMilli()
			if version <= 0 {
				version = timex.UnixMilli()
			}
			_, _ = sredis.CacheSetCAS(ctx, m.redis, GetSeqUserKey(userID, convID), seq, version, m.jitterTTL(userSeqDefaultExpireSeconds))
		}
		return struct{}{}, nil
	})
	if err != nil {
		return nil, err
	}

	for _, convID := range missIDs {
		var seq model.SeqUser
		found, err2 := sredis.CacheGet(ctx, m.redis, GetSeqUserKey(userID, convID), &seq)
		if err2 != nil {
			return nil, err2
		}
		if found && seq.UserID != "" {
			result[convID] = &seq
		}
	}

	return result, nil
}

func (m *cachedSeqUserModel) BatchGetUserReadSeqs(ctx context.Context, userID string, conversationIDs []string) (map[string]int64, error) {
	seqs, err := m.BatchGetUserSeqs(ctx, userID, conversationIDs)
	if err != nil {
		return nil, err
	}
	result := make(map[string]int64, len(seqs))
	for convID, seq := range seqs {
		result[convID] = seq.ReadSeq
	}
	return result, nil
}

func (m *cachedSeqUserModel) GetUserSeq(ctx context.Context, userID, conversationID string) (*model.SeqUser, error) {
	if m.redis == nil {
		return m.SeqUserModel.GetUserSeq(ctx, userID, conversationID)
	}

	var seq model.SeqUser
	key := GetSeqUserKey(userID, conversationID)
	found, err := sredis.CacheGet(ctx, m.redis, key, &seq)
	if err != nil {
		return nil, err
	}
	if found {
		if seq.UserID == "" {
			return nil, ErrSeqUserNotFound
		}
		return &seq, nil
	}

	sfKey := sfKeyPrefixSeqUser + userID + ":" + conversationID
	v, err := m.barrier.Do(sfKey, func() (any, error) {
		var innerSeq model.SeqUser
		found2, err2 := sredis.CacheGet(ctx, m.redis, key, &innerSeq)
		if err2 != nil {
			return nil, err2
		}
		if found2 {
			if innerSeq.UserID == "" {
				return nil, ErrSeqUserNotFound
			}
			return &innerSeq, nil
		}

		dbSeq, err2 := m.SeqUserModel.GetUserSeq(ctx, userID, conversationID)
		if err2 != nil {
			if errors.Is(err2, ErrSeqUserNotFound) {
				_, _ = sredis.CacheSetCAS(ctx, m.redis, key, nil, 0, m.jitterTTL(userSeqNilExpireSeconds))
			}
			return nil, err2
		}
		version := dbSeq.UpdatedAt.UnixMilli()
		if version <= 0 {
			version = timex.UnixMilli()
		}
		_, _ = sredis.CacheSetCAS(ctx, m.redis, key, dbSeq, version, m.jitterTTL(userSeqDefaultExpireSeconds))
		return dbSeq, nil
	})
	if err != nil {
		if errors.Is(err, ErrSeqUserNotFound) {
			return nil, ErrSeqUserNotFound
		}
		return nil, err
	}
	if v == nil {
		return nil, ErrSeqUserNotFound
	}
	return v.(*model.SeqUser), nil
}
