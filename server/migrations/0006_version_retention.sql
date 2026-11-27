-- 0006_version_retention.sql — 保留策略与冲突策略字段（P0-2.2）
--
-- 依据：设计文档 v1.4 第 14 节第 6 条「版本与回收站」、第 190 行（Folder 含
-- version_retention / conflict_policy）、第 191 行（ObjectVersion 含 pinned /
-- checkpoint_kind）。任务拆解见 docs/P0-任务卡-2026-11-27.md P0-2.2。
--
-- folders：目录行记住这个目标按什么策略裁剪、冲突怎么处置。
--   - version_retention：count（文档类，最近 5 版）| tiered（存档类，分层保留）；
--   - conflict_policy：keep_both（文档类默认）| lww | handoff（存档类分级处置）。
-- object_versions：
--   - pinned：手动固定（pin）或恢复前保护的版本不参与分层裁剪；
--   - pin_expires_at：pin 的到期时刻（Unix 毫秒），NULL 表示永久；
--   - checkpoint_kind：recent（写入默认）/ ten_minute / hourly / daily /
--     manual（手动 pin）/ pre_restore（恢复前快照），由裁剪计划回填。
--
-- 回填：ALTER TABLE ... ADD COLUMN 带 NOT NULL DEFAULT 时，SQLite 会给存量行
-- 直接读默认值——现有 folder 即 count / keep_both，现有版本即 recent / 未固定，
-- 不需要也不写单独的 UPDATE（写了反而会在重复执行时覆盖用户已改的策略值）。
--
-- 不新增索引：版本查询沿用 0001 的 (object_id, created_at DESC)。
--
-- 可重复执行：与 0002 / 0004 / 0005 的约定一致——迁移脚本由 metadata.migrate
-- 按 schema_migrations 记录执行、同一库上不重复跑；脚本本身以幂等语句为主，
-- ALTER TABLE 在 SQLite 中不支持 IF NOT EXISTS，因此重复执行的保护在执行器层
-- （schema_migrations），并有测试锁定「同一数据目录二次 Open 不重复执行」。

ALTER TABLE folders ADD COLUMN version_retention TEXT NOT NULL DEFAULT 'count';
ALTER TABLE folders ADD COLUMN conflict_policy    TEXT NOT NULL DEFAULT 'keep_both';

ALTER TABLE object_versions ADD COLUMN pinned          INTEGER NOT NULL DEFAULT 0;
ALTER TABLE object_versions ADD COLUMN pin_expires_at  INTEGER;
ALTER TABLE object_versions ADD COLUMN checkpoint_kind TEXT NOT NULL DEFAULT 'recent';
