// cleanup_duplicate_conversations.js
//
// 清理 im_conversations 集合中 (owner_user_id, conversation_id) 维度的重复文档。
// 保留规则：每组重复里保留 updated_at 最大的那条；updated_at 相同则 _id 最大（稳定）。
// 清理完成后自动创建唯一索引 uniq_owner_conv 防止再次产生重复。
//
// 用法（mongosh）：
//   # 1) 预览（默认 dry-run，不写任何数据）
//   mongosh <db> --file scripts/cleanup_duplicate_conversations.js
//
//   # 2) 先把要删除的文档转移到备份集合（推荐，留滚回余地），再删
//   mongosh <db> --eval 'BACKUP_BEFORE_DELETE = true' --file scripts/cleanup_duplicate_conversations.js
//
//   # 3) 确认 dry-run 结果 OK，真正执行
//   mongosh <db> --eval 'APPLY = true' --file scripts/cleanup_duplicate_conversations.js
//
//   # 4) 真正执行 + 备份
//   mongosh <db> --eval 'APPLY = true; BACKUP_BEFORE_DELETE = true' --file scripts/cleanup_duplicate_conversations.js
//
// 参数（通过 --eval 注入）：
//   APPLY                = false    为 true 才真的写库；默认 dry-run 只打印统计
//   BACKUP_BEFORE_DELETE = false    为 true 时把要删的文档 upsert 到 im_conversations_duplicates_bak_<时间戳>
//   COLL                 = "im_conversations"
//
// 回滚（备份后后悔）：
//   const src = "im_conversations_duplicates_bak_xxx";
//   const dst = "im_conversations";
//   db[src].find().forEach(doc => {
//     db[dst].updateOne({ _id: doc._id }, { $set: doc }, { upsert: true });
//   });

(function () {
  const APPLY                = typeof APPLY !== "undefined" ? APPLY : false;
  const BACKUP_BEFORE_DELETE = typeof BACKUP_BEFORE_DELETE !== "undefined" ? BACKUP_BEFORE_DELETE : false;
  const COLL                 = typeof COLL !== "undefined" ? COLL : "im_conversations";

  if (db[COLL].countDocuments({}) === 0) {
    print(`[skip] collection ${COLL} is empty`);
    return;
  }

  // 先看看唯一索引是否已经存在 — 如果在，说明之前就做过，再跑只是幂等的 no-op
  const existingIdx = db[COLL].getIndexes().find(i => i.name === "uniq_owner_conv");
  if (existingIdx) {
    print("[info] unique index uniq_owner_conv already exists, this run is a no-op");
    return;
  }

  // --- Phase 1: 找出重复组
  // 聚合结果：{ owner_user_id, conversation_id, cnt, keep: _id, drop: [_id, ...] }
  // keep 规则：先比 updated_at（ISODate desc），再比 _id（desc）。
  // 旧文档 updated_at 可能是 null/缺省，用 ISODate("1970") 兜底（被排在最后，不会被 keep）。
  const duplicateGroups = db[COLL].aggregate([
    { $group: {
        _id: { owner_user_id: "$owner_user_id", conversation_id: "$conversation_id" },
        docs: { $push: {
            _id: "$_id",
            _ts: { $ifNull: [ "$updated_at", ISODate("1970-01-01T00:00:00Z") ] }
        }},
        cnt: { $sum: 1 }
    }},
    { $match: { cnt: { $gt: 1 } } },
    { $project: {
        _id: 0,
        owner_user_id: "$_id.owner_user_id",
        conversation_id: "$_id.conversation_id",
        cnt: 1,
        docs_sorted: { $sortArray: { input: "$docs", sortBy: { _ts: -1, _id: -1 } } }
    }},
    { $project: {
        owner_user_id: 1, conversation_id: 1, cnt: 1,
        keep: { $arrayElemAt: [ "$docs_sorted._id", 0 ] },
        drop: { $slice: [ "$docs_sorted._id", 1 ] }   // 从 index=1 开始直到末尾
    }}
  ]).toArray();

  const totalDuplicates = duplicateGroups.length;
  const totalDrop = duplicateGroups.reduce((s, g) => s + g.drop.length, 0);

  print(`[phase1] duplicate groups: ${totalDuplicates}, extra docs to drop: ${totalDrop}`);
  if (totalDuplicates === 0) {
    print("[done] no duplicates, nothing to clean");
  }

  // --- Phase 2: dry-run 展示前 10 组样本
  const sample = duplicateGroups.slice(0, 10);
  sample.forEach(g => printjson(g));

  if (!APPLY) {
    print("[dry-run] APPLY=false, exiting without any writes.");
    print("           加 --eval 'APPLY=true' 再跑才真的删。");
    return;
  }

  // --- Phase 3（APPLY=true）：可选备份 + 删除重复文档
  if (totalDuplicates > 0) {
    if (BACKUP_BEFORE_DELETE) {
      const bakName = `${COLL}_duplicates_bak_${Date.now()}`;
      print(`[phase3a] backing up dropped docs to ${bakName} ...`);
      let ops = [];
      for (const g of duplicateGroups) {
        const cursor = db[COLL].find({
          owner_user_id: g.owner_user_id,
          conversation_id: g.conversation_id,
          _id: { $in: g.drop }
        });
        cursor.forEach(doc => {
          ops.push({ replaceOne: { filter: { _id: doc._id }, replacement: doc, upsert: true } });
        });
      }
      if (ops.length > 0) {
        const r = db[bakName].bulkWrite(ops);
        print(`[phase3a] backed up ${r.modifiedCount + r.insertedCount} docs to ${bakName}`);
      }
    }

    let deleted = 0;
    for (const g of duplicateGroups) {
      const r = db[COLL].deleteMany({
        owner_user_id: g.owner_user_id,
        conversation_id: g.conversation_id,
        _id: { $in: g.drop }
      });
      deleted += r.deletedCount;
    }
    print(`[phase3b] deleted ${deleted} duplicate docs`);
  }

  // --- Phase 4: 建唯一索引（清理完成后才跑得过）
  print("[phase4] creating unique index uniq_owner_conv ...");
  try {
    db[COLL].createIndex(
      { owner_user_id: 1, conversation_id: 1 },
      { unique: true, name: "uniq_owner_conv" }
    );
    print("[phase4] uniq_owner_conv ready");
  } catch (e) {
    if (e && (e.codeName === "IndexOptionsConflict" || e.codeName === "IndexKeySpecsConflict")) {
      print(`[phase4] index already exists or equivalent: ${e.codeName}`);
    } else {
      print(`[phase4] ERROR creating index: ${e}`);
      throw e;
    }
  }

  print("[done] cleanup finished.");
})();
