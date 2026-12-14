package cachex

import (
	"context"
	"strconv"
	"time"

	"github.com/PaperMan11/goim/pkg/metrics"
	sredis "github.com/PaperMan11/goim/pkg/storage/redis"
	"github.com/redis/go-redis/v9"
	"github.com/zeromicro/go-zero/core/logx"
)

const (
	// versionKeyPrefix 版本号 key 前缀，与业务 key 一一对应。
	// 业务 key 已带 KeyPrefix，此处复用拼接，组合后形如 goim:cache:ver:user_tokens:4:5，
	// 避免 goim: 双前缀。
	versionKeyPrefix = sredis.KeyPrefix + "cache:ver:"
	// versionKeyTTL 版本号保留时长，远大于缓存 TTL 即可
	versionKeyTTL = 24 * time.Hour
)

// VersionKey 返回业务 key 对应的版本号 key。
func VersionKey(key string) string {
	return versionKeyPrefix + key
}

// entry 本地缓存条目。除业务值外携带写入时的版本号，
// 用于识别失效广播丢失（例如发布订阅断连）后的陈旧数据。
type entry struct {
	value   any
	version int64
}

// currentVersion 读取业务 key 的当前版本号。
// 第二个返回值为 false 表示版本号不可读（Redis 异常或脏数据），
// 调用方应降级为纯 TTL 语义，保证缓存层故障不影响业务可用性。
func (c *cache) currentVersion(ctx context.Context, method, key string) (int64, bool) {
	if c.redisCli == nil {
		return 0, false
	}
	raw, err := c.redisCli.Get(ctx, VersionKey(key)).Result()
	if err != nil {
		if err == redis.Nil {
			// 从未失效过的 key 版本号即 0
			return 0, true
		}
		metrics.CachexVersionErrorTotal.Inc("get")
		logx.Errorf("[cachex] read version failed, method=%s, key=%s, err=%v", method, key, err)
		return 0, false
	}
	version, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		metrics.CachexVersionErrorTotal.Inc("parse")
		logx.Errorf("[cachex] invalid version value, method=%s, key=%s, value=%s, err=%v", method, key, raw, err)
		return 0, false
	}
	return version, true
}

// bumpVersions 递增版本号并续期，使所有实例上的旧条目在下次读取时自动失效。
func (c *cache) bumpVersions(ctx context.Context, keys []string) {
	if c.redisCli == nil {
		return
	}
	pipe := c.redisCli.Pipeline()
	for _, key := range keys {
		versionKey := VersionKey(key)
		pipe.Incr(ctx, versionKey)
		pipe.Expire(ctx, versionKey, versionKeyTTL)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		// 版本号写失败时仍会广播删除消息，其它实例靠广播失效，最坏退化为 TTL 兜底
		metrics.CachexVersionErrorTotal.Inc("incr")
		logx.Errorf("[cachex] bump version failed, keys=%d, err=%v", len(keys), err)
	}
}
