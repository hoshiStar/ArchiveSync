-- 0007_device_commands.sql — 设备指令队列（P1-2.1）
--
-- 依据：设计文档 v1.4 第 8 节（指令队列契约单独定义，不混入 MVP 端点）、
-- docs/P1-任务卡-2026-11-28.md P1-2.1、server/docs/api-contract.md §4.5
-- （契约先行，已按 2026-11-28 契约评审修订 2 对齐）。
--
-- 设计要点：
--   - seq 用 AUTOINCREMENT 保证单调且不复用（与 0001 的 changelog 同款），
--     游标一律用 seq；id 是随机串（cmd_ + 24 hex），只做标识不做排序。
--   - type 的 CHECK 单值起步（restore_request），后续指令类型随需求加值，
--     加值属于契约变更，先改 api-contract.md 再改这里。
--   - 时间列一律 Unix 毫秒，与既有表口径一致；payload / result 存 JSON 文本
--     （v1 的 payload 为 {object_id, version_id}，result 为 {previous_version_id}）。
--   - source/target 设备指向 devices(id)：设备撤销是标记（revoked_at）而非物理删除，
--     指令行需要长期保留对端 ID 供轮询方读到联动取消结果，因此不做 ON DELETE SET NULL。
--
-- 可重复执行：建表与索引全部 IF NOT EXISTS；同一库上不重复执行的保证在执行器层
-- （schema_migrations，见 metadata.migrate），并有测试锁定「带 P0 数据的库上执行
-- 成功且二次 Open 不重复执行」——与 0002 / 0004 / 0005 / 0006 的约定一致。

CREATE TABLE IF NOT EXISTS device_commands (
    seq              INTEGER PRIMARY KEY AUTOINCREMENT,
    id               TEXT NOT NULL UNIQUE,
    user_id          TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    source_device_id TEXT NOT NULL REFERENCES devices(id),
    target_device_id TEXT NOT NULL REFERENCES devices(id),
    type             TEXT NOT NULL CHECK (type IN ('restore_request')),
    status           TEXT NOT NULL DEFAULT 'queued'
                     CHECK (status IN ('queued', 'running', 'done', 'failed', 'canceled', 'expired')),
    payload          TEXT NOT NULL,
    result           TEXT,
    error_code       TEXT,
    created_at       INTEGER NOT NULL,
    accepted_at      INTEGER,
    finished_at      INTEGER,
    expires_at       INTEGER NOT NULL
);

-- 执行方（target）按设备 + 状态拉取待执行 / 执行中的指令。
CREATE INDEX IF NOT EXISTS idx_device_commands_target_status
    ON device_commands(target_device_id, status);

-- 发起方（source）按设备 + 时间查看自己发出的指令。
CREATE INDEX IF NOT EXISTS idx_device_commands_source_created
    ON device_commands(source_device_id, created_at);
