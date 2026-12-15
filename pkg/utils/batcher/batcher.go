package batcher

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"time"
)

const (
	DefaultWorkerNum   = 10              // 默认工作线程数
	DefaultBatchSize   = 100             // 默认批次大小
	DefaultInterval    = 3 * time.Second // 默认间隔时间
	DefaultDataBufSize = 1000            // 默认每个分片的数据缓冲区大小
	DefaultTimeout     = 5 * time.Second // 默认超时时间
)

var (
	ErrorBatcherClosed = errors.New("batcher is closed")
	ErrorBatcherFull   = errors.New("batcher is full")
	ErrorBatcherEmpty  = errors.New("batcher is empty")
)

type Config struct {
	workerNum   int           // 工作线程数（即分片数）
	batchSize   int           // 批次大小
	interval    time.Duration // 定时触发间隔
	dataBufSize int           // 每个分片的数据缓冲区大小
}

type BatcherOption func(*Config)

// entry 是投递到分片通道的元素：除数据外携带投递时的 ctx（如 trace 上下文），
// 供批次回调继续向下游透传。
type entry[T any] struct {
	ctx  context.Context
	data *T
}

// group 是同一分类键下累积的批次：ctx 取该组第一条数据的 ctx。
// 同组数据来自不同消费链路、各有各的 trace，一次批量回调只能有一个父上下文，
// 因此固定取首条（先到者）作为整批的下游父上下文，其余消息的链路由各自的消费
// span 记录，不重复挂载。
type group[T any] struct {
	ctx   context.Context
	datas []*T
}

type Batcher[T any] struct {
	cfg          Config          // 配置
	dataChs      []chan entry[T] // 按 key hash 分片的通道，保证同 key 路由到同一 worker
	doneCh       chan struct{}   // 完成通道
	wg           sync.WaitGroup  // 等待组，用于等待所有工作线程完成
	keyExtractor func(*T) string // 在 Start 时设置，Push 时用于计算分片

	mu     sync.RWMutex // 保护 closed 与 Push 的投递：保证"检查关闭"与"进入 channel"原子
	closed bool
}

func NewBatcher[T any](opts ...BatcherOption) *Batcher[T] {
	cfg := Config{
		workerNum:   DefaultWorkerNum,
		batchSize:   DefaultBatchSize,
		interval:    DefaultInterval,
		dataBufSize: DefaultDataBufSize,
	}
	for _, opt := range opts {
		opt(&cfg)
	}

	b := &Batcher[T]{
		cfg:    cfg,
		doneCh: make(chan struct{}, 1),
	}

	// 初始化分片通道
	b.dataChs = make([]chan entry[T], cfg.workerNum)
	for i := range b.dataChs {
		b.dataChs[i] = make(chan entry[T], cfg.dataBufSize)
	}

	return b
}

// shardIndex 根据 key 的 hash 值选择分片索引，保证同 key 路由到同一 worker。
func (b *Batcher[T]) shardIndex(key string) int {
	h := fnv.New32a()
	h.Write([]byte(key))
	return int(h.Sum32()) % len(b.dataChs)
}

// Push 投递一条待批量处理的数据，ctx 会透传给批次回调（用于 trace 等上下文传播）。
func (b *Batcher[T]) Push(ctx context.Context, data *T) error {
	if ctx == nil {
		ctx = context.Background()
	}

	// 若 keyExtractor 已设置，按 key hash 路由到固定分片；
	// 否则路由到 0 号分片（Start 之前调用 Push 的场景）。
	var idx int
	if b.keyExtractor != nil {
		idx = b.shardIndex(b.keyExtractor(data))
	}

	// 不能用 select 与 doneCh 竞争判断关闭：Stop 后两个 case 可能同时就绪，
	// select 随机选择会让消息以"成功"假象落入无人消费的死 channel。
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.closed {
		return ErrorBatcherClosed
	}

	timer := time.NewTimer(DefaultTimeout)
	defer timer.Stop()

	select {
	case b.dataChs[idx] <- entry[T]{ctx: ctx, data: data}:
	case <-timer.C:
		return ErrorBatcherFull
	}
	return nil
}

func (b *Batcher[T]) Start(keyExtractor func(*T) string, batchFn func(ctx context.Context, key string, dataList []*T)) error {
	b.keyExtractor = keyExtractor

	b.wg.Add(b.cfg.workerNum)
	for i := 0; i < b.cfg.workerNum; i++ {
		go func(j int, ch <-chan entry[T]) {
			// 兜底防线：正常情况下 batchFn 的 panic 已在 handle 内恢复，不会走到这里；
			// 若 keyExtractor 等处发生 panic，保证 wg 不悬挂并记录现场。
			defer func() {
				b.wg.Done()
				if r := recover(); r != nil {
					fmt.Printf("batcher worker %d panic: %v\n", j, r)
				}
			}()

			b.worker(ch, keyExtractor, batchFn)
		}(i, b.dataChs[i])
	}
	return nil
}

func (b *Batcher[T]) worker(ch <-chan entry[T], keyExtractor func(*T) string, batchFn func(ctx context.Context, key string, dataList []*T)) {
	ticker := time.NewTicker(b.cfg.interval)
	defer ticker.Stop()

	// 按分类键分组存储数据，key 为分类键（如会话 ID），value 为该组的数据列表
	dataGroups := make(map[string]*group[T])

	// handle 恢复单次批次处理中的 panic：worker 继续运行，
	// 避免一个坏批次永久杀死分片导致该 key 的 Push 死锁。失败批次直接丢弃。
	handle := func(ctx context.Context, key string, dataList []*T) {
		defer func() {
			if r := recover(); r != nil {
				fmt.Printf("batcher worker panic, key: %s, batchSize: %d, err: %v\n", key, len(dataList), r)
			}
		}()
		batchFn(ctx, key, dataList)
	}

	flush := func() {
		for key, g := range dataGroups {
			handle(g.ctx, key, g.datas)
		}
		clear(dataGroups)
	}

	// add 将一条数据归入对应分类键的批次，达到批次大小时立即处理
	add := func(e entry[T]) {
		// 提取分类键（如会话 ID），将数据添加到对应的分组中
		key := keyExtractor(e.data)
		g := dataGroups[key]
		if g == nil {
			g = &group[T]{ctx: e.ctx}
			dataGroups[key] = g
		}
		g.datas = append(g.datas, e.data)

		// 如果当前批次大小达到阈值，立即处理
		if len(g.datas) >= b.cfg.batchSize {
			handle(g.ctx, key, g.datas)
			delete(dataGroups, key)
		}
	}

	for {
		select {
		case <-b.doneCh:
			// 停机：先排空分片缓冲中尚未取出的消息（与 Push 并发窗口极小，
			// 调用方应在 Stop 前停止上游投递），再处理残余分组，避免停机丢数据。
			for {
				select {
				case e := <-ch:
					add(e)
				default:
					flush()
					return
				}
			}
		case e := <-ch:
			add(e)
		case <-ticker.C:
			// 定时触发批量处理
			if len(dataGroups) > 0 {
				flush()
			}
		}
	}
}

func (b *Batcher[T]) Stop() error {
	// 先关闭入口再停 worker：closed 置位后 Push 无法再进入 channel，
	// 与 worker 的缓冲排空互斥，停机不丢数据；重复 Stop 幂等。
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		close(b.doneCh)
	}
	b.mu.Unlock()

	b.wg.Wait()
	return nil
}
