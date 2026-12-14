package versionlog

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PaperMan11/goim/pkg/storage/model"
	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/zeromicro/go-zero/core/syncx"
	"go.mongodb.org/mongo-driver/v2/bson"
)

type stubVersionLogModel struct {
	VersionLogModel // 未实现的方法不参与测试
	data            *model.VersionLog
	nGet            atomic.Int32
}

func (s *stubVersionLogModel) GetVersionLog(context.Context, string) (*model.VersionLog, error) {
	s.nGet.Add(1)
	cp := *s.data
	cp.Logs = append([]model.VersionLogElem(nil), s.data.Logs...)
	cp.LogLen = len(cp.Logs)
	return &cp, nil
}

func (s *stubVersionLogModel) IncrVersionLog(context.Context, string, string, int32) (*model.VersionLog, error) {
	s.nGet.Add(1)
	s.data.Version++
	s.data.Logs = append(s.data.Logs, model.VersionLogElem{Version: s.data.Version, State: model.VersionStateUpdate})
	s.data.LastUpdate = time.Now()
	cp := *s.data
	return &cp, nil
}

func newVersionLogHarness(t *testing.T) (*stubVersionLogModel, VersionLogModel, goredis.UniversalClient) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := goredis.NewUniversalClient(&goredis.UniversalOptions{Addrs: []string{mr.Addr()}})

	now := time.Now()
	stub := &stubVersionLogModel{data: &model.VersionLog{
		ID:         bson.NewObjectID(),
		DID:        "group_1",
		Version:    10,
		Deleted:    2,
		LastUpdate: now,
		Logs: []model.VersionLogElem{
			{EID: "A", State: model.VersionStateInsert, Version: 3, LastUpdate: now},
			{EID: "B", State: model.VersionStateDelete, Version: 5, LastUpdate: now},
			{EID: "C", State: model.VersionStateUpdate, Version: 9, LastUpdate: now},
		},
	}}
	return stub, NewCachedVersionLogModel(stub, rdb, syncx.NewSingleFlight()), rdb
}

// FindChangeLog 必须走缓存；第二次同参数查询不能再回源 DB。
func TestCachedVersionLog_FindChangeLogCached(t *testing.T) {
	stub, cached, rdb := newVersionLogHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	res, err := cached.FindChangeLog(ctx, "group_1", 4, 10)
	assert.NoError(t, err)
	assert.Equal(t, uint(10), res.Version)
	assert.Len(t, res.Logs, 2, "只应返回 version > 4 的两条变更")
	assert.Equal(t, "B", res.Logs[0].EID)
	assert.Equal(t, "C", res.Logs[1].EID)
	assert.Equal(t, int32(1), stub.nGet.Load())

	res, err = cached.FindChangeLog(ctx, "group_1", 4, 10)
	assert.NoError(t, err)
	assert.Len(t, res.Logs, 2)
	assert.Equal(t, int32(1), stub.nGet.Load(), "第二次应命中缓存")
}

func TestCachedVersionLog_FindChangeLogSemantics(t *testing.T) {
	_, cached, rdb := newVersionLogHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	// 客户端游标落在已清理水位线之前 → Logs 清空（走全量）
	res, err := cached.FindChangeLog(ctx, "group_1", 1, 10)
	assert.NoError(t, err)
	assert.Empty(t, res.Logs)

	// 变更数 2 > limit 1 → 全有或全无 → Logs 清空
	res, err = cached.FindChangeLog(ctx, "group_1", 4, 1)
	assert.NoError(t, err)
	assert.Empty(t, res.Logs)

	// 游标已追平最新版本 → 无新变更
	res, err = cached.FindChangeLog(ctx, "group_1", 10, 10)
	assert.NoError(t, err)
	assert.Empty(t, res.Logs)
	assert.Equal(t, uint(10), res.Version)
}

// 客户端游标超前（异常）→ 清空 logs 让客户端全量。
func TestCachedVersionLog_FindChangeLogClientAhead(t *testing.T) {
	_, cached, rdb := newVersionLogHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	res, err := cached.FindChangeLog(ctx, "group_1", 11, 10)
	assert.NoError(t, err)
	assert.Empty(t, res.Logs)
}

// 写路径必须失效缓存，否则增量同步会一直拿到旧日志。
func TestCachedVersionLog_IncrInvalidatesCache(t *testing.T) {
	stub, cached, rdb := newVersionLogHarness(t)
	defer rdb.Close()
	ctx := context.Background()

	_, err := cached.FindChangeLog(ctx, "group_1", 4, 10)
	assert.NoError(t, err)
	assert.Equal(t, int32(1), stub.nGet.Load())

	_, err = cached.IncrVersionLog(ctx, "group_1", "D", model.VersionStateInsert)
	assert.NoError(t, err)
	assert.Equal(t, int32(2), stub.nGet.Load())

	res, err := cached.FindChangeLog(ctx, "group_1", 4, 10)
	assert.NoError(t, err)
	assert.Equal(t, uint(11), res.Version)
	assert.Equal(t, int32(3), stub.nGet.Load(), "写后应重新回源")
}
