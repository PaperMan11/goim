package redis

// KeyPrefix 是 goim 项目所有业务 Redis key 的统一前缀，用于在多项目/多环境共享
// 同一个 Redis 实例时标明 key 归属并便于排查。
//
// 约定：
//   - 所有写入 Redis 的业务 key（缓存、序列号、token、锁、验证码、投递记录等）都必须带上该前缀；
//   - 新增 key 时统一使用 KeyPrefix（常量拼接）或 Key() 构造，禁止裸写业务 key。
const KeyPrefix = "goim:"

// Key 返回带项目前缀的完整 Redis key，入参为去掉项目前缀的业务 key。
func Key(key string) string {
	return KeyPrefix + key
}
