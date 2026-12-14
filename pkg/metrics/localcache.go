package metrics

import "github.com/zeromicro/go-zero/core/metric"

var (
	// LocalCacheInvalidatePublishTotal 本地缓存失效广播发布计数
	LocalCacheInvalidatePublishTotal = metric.NewCounterVec(
		&metric.CounterVecOpts{
			Name:   "localcache_invalidate_publish_total",
			Help:   "Total number of local cache invalidation messages published",
			Labels: []string{"topic", "status"},
		},
	)

	// LocalCacheInvalidateReceiveTotal 本地缓存失效广播接收计数
	LocalCacheInvalidateReceiveTotal = metric.NewCounterVec(
		&metric.CounterVecOpts{
			Name:   "localcache_invalidate_receive_total",
			Help:   "Total number of local cache invalidation messages received",
			Labels: []string{"topic", "status"},
		},
	)
)
