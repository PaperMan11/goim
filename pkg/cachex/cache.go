package cachex

import (
	"context"
	"time"

	"github.com/PaperMan11/goim/pkg/localcache"
	"github.com/PaperMan11/goim/pkg/metrics"
	"github.com/redis/go-redis/v9"
)

// Cache 统一的本地缓存补丁层：屏蔽 key 规则、方法开关、失效广播与版本号兜底。
type Cache interface {
	// Enabled 判断指定方法是否启用缓存
	Enabled(method string) bool
	// Take 读缓存，未命中时调用 fetch 并回填
	Take(ctx context.Context, method, key, entity string, fetch func() (any, error)) (any, error)
	// Get 读缓存，未命中（含版本不一致）返回 false
	Get(ctx context.Context, method, key, entity string) (any, bool)
	// SetWithExpire 回填缓存，ttl<=0 时使用方法级/默认 TTL
	SetWithExpire(ctx context.Context, method, key, entity string, value any, ttl time.Duration)
	// Invalidate 失效一组 key：删本地、递增版本号并广播其它实例
	Invalidate(ctx context.Context, entity string, keys []string) error
}

type cache struct {
	local    localcache.LocalCache
	redisCli redis.UniversalClient
	cfg      Config
}

// New 创建缓存补丁层。local 为空时返回 nil，调用方据此直通 RPC。
func New(local localcache.LocalCache, redisCli redis.UniversalClient, cfg Config) Cache {
	if local == nil {
		return nil
	}
	if cfg.DefaultTTL <= 0 {
		cfg.DefaultTTL = 5 * time.Minute
	}
	return &cache{
		local:    local,
		redisCli: redisCli,
		cfg:      cfg,
	}
}

func (c *cache) Enabled(method string) bool {
	if !c.cfg.Enabled {
		return false
	}
	if rule, ok := c.cfg.Rules[method]; ok {
		return rule.Enabled
	}
	return true
}

func (c *cache) ttl(method string) time.Duration {
	if rule, ok := c.cfg.Rules[method]; ok && rule.TTL > 0 {
		return rule.TTL
	}
	return c.cfg.DefaultTTL
}

func (c *cache) Take(ctx context.Context, method, key, entity string, fetch func() (any, error)) (any, error) {
	if !c.Enabled(method) {
		return fetch()
	}
	if value, ok := c.Get(ctx, method, key, entity); ok {
		return value, nil
	}
	value, err := fetch()
	if err != nil {
		return nil, err
	}
	c.store(ctx, method, key, value, 0)
	return value, nil
}

func (c *cache) Get(ctx context.Context, method, key, entity string) (any, bool) {
	if !c.Enabled(method) {
		return nil, false
	}
	raw, ok := c.local.Get(key)
	if !ok {
		return nil, false
	}
	item, ok := raw.(entry)
	if !ok {
		// 非本包写入的条目（历史数据）视为未命中，下次回源后按新格式覆盖
		return nil, false
	}
	version, reliable := c.currentVersion(ctx, method, key)
	if !reliable {
		// 版本号不可读时降级为纯 TTL 语义
		return item.value, true
	}
	if item.version != version {
		// 条目版本落后说明广播丢失，回源自愈
		metrics.CachexVersionMismatchTotal.Inc(method)
		return nil, false
	}
	return item.value, true
}

func (c *cache) SetWithExpire(ctx context.Context, method, key, entity string, value any, ttl time.Duration) {
	if !c.Enabled(method) {
		return
	}
	c.store(ctx, method, key, value, ttl)
}

func (c *cache) store(ctx context.Context, method, key string, value any, ttl time.Duration) {
	if value == nil {
		return
	}
	if ttl <= 0 {
		ttl = c.ttl(method)
	}
	version, _ := c.currentVersion(ctx, method, key)
	c.local.SetWithExpire(key, entry{value: value, version: version}, ttl)
}

func (c *cache) Invalidate(ctx context.Context, entity string, keys []string) error {
	validKeys := make([]string, 0, len(keys))
	for _, key := range keys {
		if key != "" {
			validKeys = append(validKeys, key)
		}
	}
	if len(validKeys) == 0 {
		return nil
	}
	// 先删本实例，保证当前进程立即读到新值
	for _, key := range validKeys {
		c.local.Del(key)
	}
	// 再递增版本号，即便广播丢失，其它实例下次读取也会因版本不一致而回源
	c.bumpVersions(ctx, validKeys)
	return c.local.PublishEvent(entity, validKeys)
}
