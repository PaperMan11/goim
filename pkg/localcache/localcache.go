package localcache

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/PaperMan11/goim/pkg/metrics"
	"github.com/redis/go-redis/v9"
	"github.com/zeromicro/go-zero/core/collection"
	"github.com/zeromicro/go-zero/core/logx"
)

// 缓存实体，失效广播按实体分主题投递，避免所有服务全量接收无关消息。
const (
	EntityUser         = "user"
	EntityGroup        = "group"
	EntityRelation     = "relation"
	EntityConversation = "conversation"
	EntityMsg          = "msg"
)

const eventTopicPrefix = "goim:cache:event:"

// EventTopic 返回实体对应的失效广播主题。
func EventTopic(entity string) string {
	return eventTopicPrefix + entity
}

// DefaultEventTopics 返回默认订阅的全部实体失效广播主题。
func DefaultEventTopics() []string {
	return []string{
		EventTopic(EntityUser),
		EventTopic(EntityGroup),
		EventTopic(EntityRelation),
		EventTopic(EntityConversation),
		EventTopic(EntityMsg),
	}
}

// event 结构化失效消息，滚动发布期间仍需兼容旧版 []string 格式。
type event struct {
	Entity string   `json:"entity"`
	Keys   []string `json:"keys"`
}

type LocalCache interface {
	Start()
	Del(key string)
	Get(key string) (any, bool)
	Set(key string, value any)
	SetWithExpire(key string, value any, expire time.Duration)
	Take(key string, fetch func() (any, error)) (any, error)
	PublishEvent(entity string, keys []string) error
	Close() error
}

type CacheConfig struct {
	Expire time.Duration `json:",default=5m"`
	Limit  int           `json:",default=1000"`
	Name   string        `json:",default=rpccache"`
	// Topic 旧版失效广播主题，保留用于滚动发布期间兼容老实例
	Topic string `json:",default=goim:rpccache"`
	// Topics 按实体拆分的失效广播主题，为空时默认订阅全部实体主题
	Topics []string `json:",optional"`
}

type localCache struct {
	cfg       CacheConfig
	cache     *collection.Cache
	ctx       context.Context
	cancel    context.CancelFunc
	redis     redis.UniversalClient
	mu        sync.Mutex
	running   bool
	observers sync.Map
	closed    bool
}

func NewLocalCache(cfg CacheConfig, redis redis.UniversalClient) (*localCache, error) {
	opts := []collection.CacheOption{}
	if cfg.Limit > 0 {
		opts = append(opts, collection.WithLimit(cfg.Limit))
	}
	if cfg.Name != "" {
		opts = append(opts, collection.WithName(cfg.Name))
	}
	cache, err := collection.NewCache(cfg.Expire, opts...)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &localCache{
		cfg:     cfg,
		cache:   cache,
		redis:   redis,
		ctx:     ctx,
		cancel:  cancel,
		running: false,
	}, nil
}

func MustNewLocalCache(cfg CacheConfig, redis redis.UniversalClient) *localCache {
	cache, err := NewLocalCache(cfg, redis)
	if err != nil {
		panic(err)
	}
	return cache
}

func (c *localCache) Start() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running || c.closed {
		return
	}
	c.running = true
	if c.redis != nil {
		go c.runSubscriber()
	}
}

// subscriptionTopics 汇总需要订阅的主题：旧版公共主题 + 实体主题。
func (c *localCache) subscriptionTopics() []string {
	topics := make([]string, 0, len(c.cfg.Topics)+1)
	seen := make(map[string]struct{}, len(c.cfg.Topics)+1)
	add := func(topic string) {
		if topic == "" {
			return
		}
		if _, ok := seen[topic]; ok {
			return
		}
		seen[topic] = struct{}{}
		topics = append(topics, topic)
	}

	add(c.cfg.Topic)
	if len(c.cfg.Topics) == 0 {
		for _, topic := range DefaultEventTopics() {
			add(topic)
		}
		return topics
	}
	for _, topic := range c.cfg.Topics {
		add(topic)
	}
	return topics
}

func (c *localCache) runSubscriber() {
	pubsub := c.redis.Subscribe(c.ctx, c.subscriptionTopics()...)
	defer pubsub.Close()

	for {
		select {
		case <-c.ctx.Done():
			return
		case msg, ok := <-pubsub.Channel():
			if !ok {
				return
			}
			c.handleEvent(msg.Channel, msg.Payload)
		}
	}
}

// handleEvent 处理失效消息：优先按结构化格式解析，失败后兼容旧版 []string 格式。
func (c *localCache) handleEvent(topic, payload string) {
	var evt event
	if err := json.Unmarshal([]byte(payload), &evt); err == nil && evt.Entity != "" {
		metrics.LocalCacheInvalidateReceiveTotal.Inc(topic, "ok")
		for _, key := range evt.Keys {
			c.cache.Del(key)
		}
		return
	}

	var keys []string
	if err := json.Unmarshal([]byte(payload), &keys); err != nil {
		metrics.LocalCacheInvalidateReceiveTotal.Inc(topic, "invalid")
		logx.Errorf("[localcache] invalidate payload is invalid, topic=%s, payload=%s, err=%v", topic, payload, err)
		return
	}

	metrics.LocalCacheInvalidateReceiveTotal.Inc(topic, "ok")
	for _, key := range keys {
		c.cache.Del(key)
	}
}

func (c *localCache) Del(key string) {
	c.cache.Del(key)
}

func (c *localCache) Get(key string) (any, bool) {
	return c.cache.Get(key)
}

func (c *localCache) Set(key string, value any) {
	c.cache.Set(key, value)
}

func (c *localCache) SetWithExpire(key string, value any, expire time.Duration) {
	c.cache.SetWithExpire(key, value, expire)
}

func (c *localCache) Take(key string, fetch func() (any, error)) (any, error) {
	return c.cache.Take(key, fetch)
}

// PublishEvent 删除本地缓存并向实体主题广播失效消息。
func (c *localCache) PublishEvent(entity string, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	for _, key := range keys {
		c.cache.Del(key)
	}

	if c.redis == nil {
		return nil
	}

	topic := EventTopic(entity)
	payload, err := json.Marshal(event{Entity: entity, Keys: keys})
	if err != nil {
		return err
	}

	err = c.redis.Publish(c.ctx, topic, payload).Err()
	if err != nil {
		// 广播失败时只有本进程删除了缓存，其它实例需依赖版本号/TTL 兜底，必须留痕
		metrics.LocalCacheInvalidatePublishTotal.Inc(topic, "error")
		logx.Errorf("[localcache] publish invalidate failed, topic=%s, keys=%d, err=%v", topic, len(keys), err)
		return err
	}
	metrics.LocalCacheInvalidatePublishTotal.Inc(topic, "ok")
	return nil
}

func (c *localCache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	c.running = false
	c.cancel()
	if c.redis != nil {
		return c.redis.Close()
	}
	return nil
}
