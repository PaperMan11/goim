package cachex

import "time"

// MethodRule 单个方法的缓存策略，未配置的方法默认开启缓存并使用 DefaultTTL。
type MethodRule struct {
	Enabled bool          `json:",default=true"`
	TTL     time.Duration `json:",optional"`
}

// Config 缓存补丁层配置。
type Config struct {
	// Enabled 全局开关，关闭后所有方法直接透传 RPC
	Enabled bool `json:",default=true"`
	// DefaultTTL 未单独配置 TTL 的方法使用的过期时间
	DefaultTTL time.Duration `json:",default=5m"`
	// Rules 方法级开关与 TTL，键为方法名，如 user.GetUserInfo
	Rules map[string]MethodRule `json:",optional"`
}
