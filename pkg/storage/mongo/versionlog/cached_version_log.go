package versionlog

import (
	"context"
	"errors"

	"github.com/PaperMan11/goim/pkg/storage/model"
	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
	"github.com/PaperMan11/goim/pkg/utils/randx"
	"github.com/PaperMan11/goim/pkg/utils/timex"
	goredis "github.com/redis/go-redis/v9"
	"github.com/zeromicro/go-zero/core/syncx"
)

type cachedVersionLogModel struct {
	VersionLogModel
	redis   goredis.UniversalClient
	barrier syncx.SingleFlight
}

// NewCachedVersionLogModel 包装一个带 Redis 缓存的版本日志模型。
// 若 rdb 为 nil 则退化为直读内层模型。
func NewCachedVersionLogModel(inner VersionLogModel, rdb goredis.UniversalClient, barrier syncx.SingleFlight) VersionLogModel {
	return &cachedVersionLogModel{
		VersionLogModel: inner,
		redis:           rdb,
		barrier:         barrier,
	}
}

func (m *cachedVersionLogModel) jitterTTL(baseSeconds int) int {
	return randx.JitterInt(baseSeconds, ttlJitterRatioPct)
}

func (m *cachedVersionLogModel) IncrVersionLog(ctx context.Context, did, eid string, state int32) (*model.VersionLog, error) {
	ver, err := m.VersionLogModel.IncrVersionLog(ctx, did, eid, state)
	if err != nil {
		return nil, err
	}
	sredis.CacheDelDouble(ctx, m.redis, GetVersionLogKey(did))
	return ver, nil
}

func (m *cachedVersionLogModel) IncrVersionLogBatch(ctx context.Context, did string, eids []string, state int32) (*model.VersionLog, error) {
	ver, err := m.VersionLogModel.IncrVersionLogBatch(ctx, did, eids, state)
	if err != nil {
		return nil, err
	}
	sredis.CacheDelDouble(ctx, m.redis, GetVersionLogKey(did))
	return ver, nil
}

func (m *cachedVersionLogModel) IncrVersionLogBatchDIDs(ctx context.Context, dids []string, eid string, state int32) error {
	if err := m.VersionLogModel.IncrVersionLogBatchDIDs(ctx, dids, eid, state); err != nil {
		return err
	}
	// 精确失效每个被写入的 DID 缓存（重复 did 的重复删除无副作用）
	for _, did := range dids {
		sredis.CacheDelDouble(ctx, m.redis, GetVersionLogKey(did))
	}
	return nil
}

func (m *cachedVersionLogModel) GetVersionLog(ctx context.Context, did string) (*model.VersionLog, error) {
	if m.redis == nil {
		return m.VersionLogModel.GetVersionLog(ctx, did)
	}

	var ver model.VersionLog
	key := GetVersionLogKey(did)
	found, err := sredis.CacheGet(ctx, m.redis, key, &ver)
	if err != nil {
		return nil, err
	}
	if found {
		if ver.DID == "" {
			return nil, ErrVersionLogNotFound
		}
		return &ver, nil
	}

	sfKey := sfKeyPrefixVersion + did
	v, err := m.barrier.Do(sfKey, func() (any, error) {
		var innerVer model.VersionLog
		found2, err2 := sredis.CacheGet(ctx, m.redis, key, &innerVer)
		if err2 != nil {
			return nil, err2
		}
		if found2 {
			if innerVer.DID == "" {
				return nil, ErrVersionLogNotFound
			}
			return &innerVer, nil
		}

		dbVer, err2 := m.VersionLogModel.GetVersionLog(ctx, did)
		if err2 != nil {
			if errors.Is(err2, ErrVersionLogNotFound) {
				_, _ = sredis.CacheSetCAS(ctx, m.redis, key, nil, 0, m.jitterTTL(nilExpireSeconds))
			}
			return nil, err2
		}
		version := dbVer.LastUpdate.UnixMilli()
		if version <= 0 {
			version = timex.UnixMilli()
		}
		_, _ = sredis.CacheSetCAS(ctx, m.redis, key, dbVer, version, m.jitterTTL(defaultExpireSeconds))
		return dbVer, nil
	})
	if err != nil {
		if errors.Is(err, ErrVersionLogNotFound) {
			return nil, ErrVersionLogNotFound
		}
		return nil, err
	}
	if v == nil {
		return nil, ErrVersionLogNotFound
	}
	return v.(*model.VersionLog), nil
}

func (m *cachedVersionLogModel) FindChangeLog(ctx context.Context, did string, clientVersion uint, limit int) (*model.VersionLog, error) {
	if m.redis == nil {
		return m.VersionLogModel.FindChangeLog(ctx, did, clientVersion, limit)
	}

	// 复用 GetVersionLog 的整文档缓存，在客户端内存里完成"按 clientVersion 过滤"，
	// 避免每个游标版本单独建缓存 key 带来的 key 爆炸与失效困难。
	ver, err := m.GetVersionLog(ctx, did)
	if err != nil {
		if errors.Is(err, ErrVersionLogNotFound) {
			return m.VersionLogModel.FindChangeLog(ctx, did, clientVersion, limit)
		}
		return nil, err
	}

	// 与 DB 侧 fast path 语义保持一致：首次全量同步直接返回完整日志。
	if clientVersion == 0 && limit == 0 {
		return ver, nil
	}
	return filterChangeLog(ver, clientVersion, limit), nil
}

// filterChangeLog 在内存中复刻 version_log.go FindChangeLog 聚合管道的过滤语义：
//   - clientVersion 落在已清理水位线之前或超过当前版本 → Logs 置空（客户端走全量）
//   - 仅保留 version > clientVersion 的条目
//   - limit > 0 且变更数超限 → Logs 置空（全有或全无策略）
func filterChangeLog(ver *model.VersionLog, clientVersion uint, limit int) *model.VersionLog {
	out := &model.VersionLog{
		ID:         ver.ID,
		DID:        ver.DID,
		Version:    ver.Version,
		Deleted:    ver.Deleted,
		LastUpdate: ver.LastUpdate,
		Logs:       make([]model.VersionLogElem, 0, len(ver.Logs)),
	}

	if ver.Deleted >= clientVersion || clientVersion > ver.Version {
		out.Logs = []model.VersionLogElem{}
		return out
	}

	for _, elem := range ver.Logs {
		if elem.Version > clientVersion {
			out.Logs = append(out.Logs, elem)
		}
	}
	if limit > 0 && len(out.Logs) > limit {
		out.Logs = []model.VersionLogElem{}
	}
	out.LogLen = len(out.Logs)
	return out
}

func (m *cachedVersionLogModel) DeleteVersionLog(ctx context.Context, did string) error {
	err := m.VersionLogModel.DeleteVersionLog(ctx, did)
	if err != nil {
		return err
	}
	sredis.CacheDelDouble(ctx, m.redis, GetVersionLogKey(did))
	return nil
}
