package metrics

import "github.com/zeromicro/go-zero/core/metric"

var (
	// CachexVersionMismatchTotal 版本号不一致导致回源的次数。
	// 该指标持续增长通常意味着失效广播丢失，此时依靠版本号兜底自愈。
	CachexVersionMismatchTotal = metric.NewCounterVec(
		&metric.CounterVecOpts{
			Name:   "cachex_version_mismatch_total",
			Help:   "Total number of cache entries invalidated because of version mismatch",
			Labels: []string{"method"},
		},
	)

	// CachexVersionErrorTotal 版本号读写失败次数，读取失败时降级为纯 TTL 语义。
	CachexVersionErrorTotal = metric.NewCounterVec(
		&metric.CounterVecOpts{
			Name:   "cachex_version_error_total",
			Help:   "Total number of cache version read/write errors",
			Labels: []string{"op"},
		},
	)
)
