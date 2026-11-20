-- 0003：放宽 changelog.operation 的 CHECK 约束，加入 prune 与 purge。
--
-- 为什么要新迁移而不是绕过约束：
--   0001_init.sql:103 把 operation 限定为 ('create','update','delete','restore')。
--   里程碑 5 的版本裁剪要记 op=prune（裁掉超出版本上限的旧版本），
--   回收站 30 天清理要记 op=purge（墓碑超期被硬删）。
--   这两个语义无法用已有的四种 op 表达：
--     - delete 表示「进入回收站」（可恢复），而 purge 是物理删除（不可恢复）；
--     - update 表示「内容变了」，而 prune 是「旧版本被丢弃」，两者客户端处置完全不同。
--   若不放宽约束就写这两个值，SQLite 会在 CHECK 上失败，且默认会被包成
--   "写入变更记录失败" 的 500——那是最糟的形态：功能静默坏掉。
--
-- SQLite 不支持 ALTER TABLE ... DROP CONSTRAINT，只能重建表。
-- 重建时逐列抄写，seq 显式带过去以保证历史变更序号不变
-- （客户端手里的游标是 seq，序号一变就会漏拉或重拉）。

CREATE TABLE IF NOT EXISTS changelog_new (
    seq             INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    entity_type     TEXT NOT NULL CHECK (entity_type IN ('folder', 'object', 'version')),
    entity_id       TEXT NOT NULL,
    operation       TEXT NOT NULL CHECK (operation IN ('create', 'update', 'delete', 'restore', 'prune', 'purge')),
    version_id      TEXT,
    device_id       TEXT REFERENCES devices(id) ON DELETE SET NULL,
    created_at      INTEGER NOT NULL
);

INSERT INTO changelog_new (seq, user_id, entity_type, entity_id, operation, version_id, device_id, created_at)
SELECT seq, user_id, entity_type, entity_id, operation, version_id, device_id, created_at
FROM changelog;

DROP TABLE changelog;

ALTER TABLE changelog_new RENAME TO changelog;

-- 索引跟着旧表一起被 DROP 掉了，重建。
CREATE INDEX IF NOT EXISTS idx_changelog_user_seq ON changelog(user_id, seq);
CREATE INDEX IF NOT EXISTS idx_changelog_entity   ON changelog(entity_type, entity_id);

-- 重建后校正 AUTOINCREMENT 计数器。
-- 显式插入 seq 会让 SQLite 把 sqlite_sequence 推到 max(seq)，
-- 但 DROP TABLE + RENAME 之后这一行可能落在旧表名下，这里显式对齐，
-- 确保下一个 seq 一定大于任何历史值（序号复用会让客户端游标失效）。
UPDATE sqlite_sequence
SET seq = (SELECT COALESCE(MAX(seq), 0) FROM changelog)
WHERE name = 'changelog';
