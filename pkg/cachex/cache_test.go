package cachex

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/PaperMan11/goim/pkg/localcache"
	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
)

func newTestLocalCache(t *testing.T, mr *miniredis.Miniredis) localcache.LocalCache {
	t.Helper()
	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	lc := localcache.MustNewLocalCache(localcache.CacheConfig{
		Expire: time.Minute,
		Limit:  100,
		Name:   t.Name(),
	}, rdb)
	lc.Start()
	return lc
}

// counter 返回带调用次数的 fetch，便于断言是否回源。
func counter(values ...any) (func() (any, error), *int) {
	calls := 0
	return func() (any, error) {
		value := values[calls]
		calls++
		return value, nil
	}, &calls
}

func TestTakeCachesValue(t *testing.T) {
	mr := miniredis.RunT(t)
	lc := newTestLocalCache(t, mr)
	defer lc.Close()

	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	defer rdb.Close()
	cache := New(lc, rdb, Config{Enabled: true})
	ctx := context.Background()

	key := "goim:test:take"
	fetch, calls := counter("v1", "v2")

	value, err := cache.Take(ctx, MethodUserGetUserInfo, key, EntityUser, fetch)
	assert.NoError(t, err)
	assert.Equal(t, "v1", value)
	assert.Equal(t, 1, *calls)

	value, err = cache.Take(ctx, MethodUserGetUserInfo, key, EntityUser, fetch)
	assert.NoError(t, err)
	assert.Equal(t, "v1", value)
	assert.Equal(t, 1, *calls, "第二次读取应命中本地缓存")
}

func TestInvalidateRefetches(t *testing.T) {
	mr := miniredis.RunT(t)
	lc := newTestLocalCache(t, mr)
	defer lc.Close()

	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	defer rdb.Close()
	cache := New(lc, rdb, Config{Enabled: true})
	ctx := context.Background()

	key := "goim:test:invalidate"
	fetch, calls := counter("v1", "v2")

	_, err := cache.Take(ctx, MethodUserGetUserInfo, key, EntityUser, fetch)
	assert.NoError(t, err)
	assert.Equal(t, 1, *calls)

	err = cache.Invalidate(ctx, EntityUser, []string{key})
	assert.NoError(t, err)

	value, err := cache.Take(ctx, MethodUserGetUserInfo, key, EntityUser, fetch)
	assert.NoError(t, err)
	assert.Equal(t, "v2", value)
	assert.Equal(t, 2, *calls, "失效后必须回源")

	version, getErr := mr.Get(VersionKey(key))
	assert.NoError(t, getErr)
	assert.Equal(t, "1", version, "失效时必须递增版本号")
}

// 模拟其它实例失效时广播丢失：只有版本号变化，本地条目必须被识别为陈旧并回源。
func TestVersionMismatchSelfHeals(t *testing.T) {
	mr := miniredis.RunT(t)
	lc := newTestLocalCache(t, mr)
	defer lc.Close()

	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	defer rdb.Close()
	cache := New(lc, rdb, Config{Enabled: true})
	ctx := context.Background()

	key := "goim:test:version"
	fetch, calls := counter("v1", "v2")

	_, err := cache.Take(ctx, MethodUserGetUserInfo, key, EntityUser, fetch)
	assert.NoError(t, err)
	assert.Equal(t, 1, *calls)

	// 模拟其它实例已经写入数据并递增版本号，但广播消息丢失
	mr.Set(VersionKey(key), "1")

	value, err := cache.Take(ctx, MethodUserGetUserInfo, key, EntityUser, fetch)
	assert.NoError(t, err)
	assert.Equal(t, "v2", value)
	assert.Equal(t, 2, *calls, "版本号不一致时必须回源自愈")
}

func TestMethodDisabledBypassesCache(t *testing.T) {
	mr := miniredis.RunT(t)
	lc := newTestLocalCache(t, mr)
	defer lc.Close()

	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	defer rdb.Close()
	cfg := Config{
		Enabled: true,
		Rules: map[string]MethodRule{
			MethodUserGetUserInfo: {Enabled: false},
		},
	}
	cache := New(lc, rdb, cfg)
	ctx := context.Background()

	assert.False(t, cache.Enabled(MethodUserGetUserInfo), "方法级开关应关闭")
	assert.True(t, cache.Enabled(MethodMsgGetServerTime), "未配置的方法默认开启")

	key := "goim:test:disabled"
	fetch, calls := counter("v1", "v2")

	_, err := cache.Take(ctx, MethodUserGetUserInfo, key, EntityUser, fetch)
	assert.NoError(t, err)
	_, err = cache.Take(ctx, MethodUserGetUserInfo, key, EntityUser, fetch)
	assert.NoError(t, err)
	assert.Equal(t, 2, *calls, "方法关闭时每次都必须透传")

	_, ok := cache.Get(ctx, MethodUserGetUserInfo, key, EntityUser)
	assert.False(t, ok)
}

func TestGlobalDisabledBypassesCache(t *testing.T) {
	mr := miniredis.RunT(t)
	lc := newTestLocalCache(t, mr)
	defer lc.Close()

	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	defer rdb.Close()
	cache := New(lc, rdb, Config{Enabled: false})
	ctx := context.Background()

	assert.False(t, cache.Enabled(MethodUserGetUserInfo))

	key := "goim:test:global-disabled"
	fetch, calls := counter("v1", "v2")

	_, err := cache.Take(ctx, MethodUserGetUserInfo, key, EntityUser, fetch)
	assert.NoError(t, err)
	_, err = cache.Take(ctx, MethodUserGetUserInfo, key, EntityUser, fetch)
	assert.NoError(t, err)
	assert.Equal(t, 2, *calls)
}

func TestGetSetWithExpire(t *testing.T) {
	mr := miniredis.RunT(t)
	lc := newTestLocalCache(t, mr)
	defer lc.Close()

	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	defer rdb.Close()
	cache := New(lc, rdb, Config{Enabled: true})
	ctx := context.Background()

	key := "goim:test:ttl"
	cache.SetWithExpire(ctx, MethodMsgGetServerTime, key, EntityMsg, "value", time.Second)

	value, ok := cache.Get(ctx, MethodMsgGetServerTime, key, EntityMsg)
	assert.True(t, ok)
	assert.Equal(t, "value", value)

	// 底层 collection.Cache 的时间轮精度为 1s，过期清理最多延后一个 tick
	time.Sleep(2500 * time.Millisecond)
	_, ok = cache.Get(ctx, MethodMsgGetServerTime, key, EntityMsg)
	assert.False(t, ok, "超过 TTL 后应失效")
}

// 跨实例：一个实例失效后，另一个实例通过订阅收到广播并删除本地条目。
func TestInvalidateBroadcastsToOtherInstance(t *testing.T) {
	mr := miniredis.RunT(t)
	lc1 := newTestLocalCache(t, mr)
	defer lc1.Close()
	lc2 := newTestLocalCache(t, mr)
	defer lc2.Close()

	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	defer rdb.Close()
	cache1 := New(lc1, rdb, Config{Enabled: true})
	cache2 := New(lc2, rdb, Config{Enabled: true})
	ctx := context.Background()

	key := "goim:test:broadcast"
	cache1.SetWithExpire(ctx, MethodUserGetUserInfo, key, EntityUser, "v1", 0)
	cache2.SetWithExpire(ctx, MethodUserGetUserInfo, key, EntityUser, "v1", 0)

	_, ok := cache2.Get(ctx, MethodUserGetUserInfo, key, EntityUser)
	assert.True(t, ok)

	assert.NoError(t, cache1.Invalidate(ctx, EntityUser, []string{key}))

	assert.Eventually(t, func() bool {
		_, ok := cache2.Get(ctx, MethodUserGetUserInfo, key, EntityUser)
		return !ok
	}, time.Second, 10*time.Millisecond, "其它实例应收到失效广播")
}

func TestInvalidateSkipsEmptyKeys(t *testing.T) {
	mr := miniredis.RunT(t)
	lc := newTestLocalCache(t, mr)
	defer lc.Close()

	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	defer rdb.Close()
	cache := New(lc, rdb, Config{Enabled: true})
	ctx := context.Background()

	assert.NoError(t, cache.Invalidate(ctx, EntityUser, nil))
	assert.NoError(t, cache.Invalidate(ctx, EntityUser, []string{"", ""}))
}

func TestNewWithNilLocalCache(t *testing.T) {
	assert.Nil(t, New(nil, nil, Config{}))
}

func TestRuleTTL(t *testing.T) {
	mr := miniredis.RunT(t)
	lc := newTestLocalCache(t, mr)
	defer lc.Close()

	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	defer rdb.Close()
	cfg := Config{
		Enabled:    true,
		DefaultTTL: time.Minute,
		Rules: map[string]MethodRule{
			MethodMsgGetServerTime: {Enabled: true, TTL: 20 * time.Second},
		},
	}
	cache := New(lc, rdb, cfg).(*cache)
	ctx := context.Background()

	key := "goim:test:rule-ttl"
	cache.SetWithExpire(ctx, MethodMsgGetServerTime, key, EntityMsg, "value", 0)
	_, ok := cache.Get(ctx, MethodMsgGetServerTime, key, EntityMsg)
	assert.True(t, ok)

	// 未配置规则的方法使用默认 TTL，配置了规则的方法使用规则 TTL
	assert.Equal(t, time.Minute, cache.ttl(MethodUserGetUserInfo))
	assert.Equal(t, 20*time.Second, cache.ttl(MethodMsgGetServerTime))
}

func BenchmarkTake(b *testing.B) {
	mr := miniredis.RunT(b)
	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})
	defer rdb.Close()
	lc := localcache.MustNewLocalCache(localcache.CacheConfig{Expire: time.Minute, Limit: 100}, rdb)
	cache := New(lc, rdb, Config{Enabled: true})
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, err := cache.Take(ctx, MethodUserGetUserInfo, "bench-key", EntityUser, func() (any, error) {
			return fmt.Sprintf("value-%d", i), nil
		})
		if err != nil {
			b.Fatal(err)
		}
	}
}
