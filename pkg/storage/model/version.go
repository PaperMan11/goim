package model

import (
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// 版本日志状态
const (
	VersionStateInsert = iota + 1 // 1 新增
	VersionStateDelete            // 2 删除
	VersionStateUpdate            // 3 更新
)

// 版本日志EID常量
// VersionGroupChangeID 表示群组信息变更（非成员变更）
// VersionSortChangeID 表示排序变更
const (
	VersionGroupChangeID = "__GROUP_CHANGE__"
	VersionSortChangeID  = "__SORT_CHANGE__"
)

const (
	FirstVersion         = 1
	DefaultDeleteVersion = 0
)

// DID 命名空间前缀。
// 同一 userID 的好友、黑名单、加入群、会话变更必须存储在不同的 VersionLogTable 文档中，
// 否则 logs 数组会混杂不同类型的 EID，导致 ClassifyIncrementalLogs 分类混乱和 EID 跨命名空间冲突。
// 群成员版本日志的 DID = groupID（不与 userID 冲突，无需前缀）。
const (
	VersionDIDFriend       = "friend:"    // 好友版本日志：DID = friend: + userID
	VersionDIDBlack        = "black:"     // 黑名单版本日志：DID = black: + userID
	VersionDIDJoinGroup    = "joingroup:" // 加入群版本日志：DID = joingroup: + userID
	VersionDIDConversation = "conv:"      // 会话版本日志：DID = conv: + userID
)

// FriendDID 构造好友版本日志的 DID
func FriendDID(userID string) string { return VersionDIDFriend + userID }

// BlackDID 构造黑名单版本日志的 DID
func BlackDID(userID string) string { return VersionDIDBlack + userID }

// JoinGroupDID 构造加入群版本日志的 DID
func JoinGroupDID(userID string) string { return VersionDIDJoinGroup + userID }

// ConversationDID 构造会话版本日志的 DID
func ConversationDID(userID string) string { return VersionDIDConversation + userID }

// VersionLogElem 单条版本日志，记录一次变更
type VersionLogElem struct {
	EID        string    `bson:"e_id"`        // 实体ID（成员变更=用户ID，群组信息变更=VersionGroupChangeID）
	State      int32     `bson:"state"`       // 变更状态（1-新增，2-删除，3-更新）
	Version    uint      `bson:"version"`     // 该条变更对应的版本号
	LastUpdate time.Time `bson:"last_update"` // 该条变更的时间
}

// VersionLogTable 版本日志表，存储某个DID（群ID或用户ID）的完整变更链
type VersionLogTable struct {
	ID         bson.ObjectID    `bson:"_id"`         // MongoDB 文档ID，对外作为 versionID 返回
	DID        string           `bson:"d_id"`        // 群成员同步=groupID，加入群同步=userID
	Logs       []VersionLogElem `bson:"logs"`        // 变更日志链
	Version    uint             `bson:"version"`     // 当前最新版本号
	Deleted    uint             `bson:"deleted"`     // 累计删除数量
	LastUpdate time.Time        `bson:"last_update"` // 最后更新时间
}

// VersionLog 返回带 LogLen 字段的版本日志视图
func (v *VersionLogTable) VersionLog() *VersionLog {
	if v == nil {
		return nil
	}
	return &VersionLog{
		ID:         v.ID,
		DID:        v.DID,
		Logs:       v.Logs,
		Version:    v.Version,
		Deleted:    v.Deleted,
		LastUpdate: v.LastUpdate,
		LogLen:     len(v.Logs),
	}
}

// VersionLog 与 VersionLogTable 相同，额外提供 LogLen 字段方便消费端读取
type VersionLog struct {
	ID         bson.ObjectID    `bson:"_id"`
	DID        string           `bson:"d_id"`
	Logs       []VersionLogElem `bson:"logs"`
	Version    uint             `bson:"version"`
	Deleted    uint             `bson:"deleted"`
	LastUpdate time.Time        `bson:"last_update"`
	LogLen     int              `bson:"log_len"`
}

// 查询最新 sort version
func (v *VersionLog) GetSortVersion() uint {
	sortVersion := uint(0)
	for _, log := range v.Logs {
		if log.EID == VersionSortChangeID && log.Version > sortVersion {
			sortVersion = log.Version
		}
	}
	return sortVersion
}

func (v *VersionLogTable) CollectionName() string {
	return CollectionGroupVersion
}

// IncrementalChange 增量变更分类结果，由 ClassifyIncrementalLogs 输出。
// 各 RPC 的增量同步方法（GetIncrementalGroupMember / GetIncrementalFriends 等）共用此结构。
type IncrementalChange struct {
	InsertIDs    []string // State==Insert 的 EID 列表
	UpdateIDs    []string // State==Update 的 EID 列表
	DeleteIDs    []string // State==Delete 的 EID 列表
	SortChanged  bool     // 是否存在排序变更（VersionSortChangeID）
	SortVersion  uint64   // 排序变更日志中的最大版本号
	GroupChanged bool     // 是否存在群组信息变更（VersionGroupChangeID）
}

// ClassifyIncrementalLogs 对版本日志数组进行分类处理，返回增量变更结果。
// 同一 EID 多次操作只保留最后一次（日志数组中靠后的条目覆盖靠前的）。
//
// 分类规则：
//   - EID == VersionGroupChangeID → GroupChanged = true
//   - EID == VersionSortChangeID  → SortChanged = true, SortVersion = max(version)
//   - 普通 EID 按 State 归入 InsertIDs / UpdateIDs / DeleteIDs
//
// 由于 IncrVersionLogBatch 的 $filter 去重已保证每个 EID 在 logs 中只保留最新一条，
// 正常情况下同一 EID 不会同时出现在多个列表中。
func ClassifyIncrementalLogs(logs []VersionLogElem) IncrementalChange {
	var c IncrementalChange
	seen := make(map[string]int32) // EID → 最后一次 State（后者覆盖前者）
	for _, log := range logs {
		switch log.EID {
		case VersionGroupChangeID:
			c.GroupChanged = true
			continue
		case VersionSortChangeID:
			c.SortChanged = true
			if uint64(log.Version) > c.SortVersion {
				c.SortVersion = uint64(log.Version)
			}
			continue
		}
		seen[log.EID] = log.State
	}
	for eid, state := range seen {
		switch state {
		case VersionStateInsert:
			c.InsertIDs = append(c.InsertIDs, eid)
		case VersionStateDelete:
			c.DeleteIDs = append(c.DeleteIDs, eid)
		case VersionStateUpdate:
			c.UpdateIDs = append(c.UpdateIDs, eid)
		}
	}
	return c
}

// NeedFullSync 判断实体增量同步是否必须回退全量。
//
// 仅当客户端游标无法用增量补齐时返回 true：
//   - 首次同步（clientVersion == 0）；
//   - versionID 不一致：版本日志文档被重建，增量基线不可信；
//   - 游标落后于清理水位（旧日志已裁剪）；
//   - 游标超前于当前版本（异常）；
//   - 游标落后但 Logs 为空：变更数超过 limit，被全有或全无策略清空。
//
// 游标已追平当前版本（clientVersion == verLog.Version）且无新变更时 Logs 必然为空，
// 属于“无变更”而非“需全量”，返回 false，避免每次同步都全量下发。
// verLog 必须是 FindChangeLog 的返回值（其 Logs 已按 clientVersion 过滤并做过兼容性清空）。
func NeedFullSync(clientVersion uint, clientVersionID string, verLog *VersionLog) bool {
	if verLog == nil {
		return true
	}
	if clientVersion == 0 {
		return true
	}
	if clientVersionID != "" && clientVersionID != verLog.ID.Hex() {
		return true
	}
	if clientVersion <= verLog.Deleted || clientVersion > verLog.Version {
		return true
	}
	return len(verLog.Logs) == 0 && clientVersion < verLog.Version
}
