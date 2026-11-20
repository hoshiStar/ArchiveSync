-- 0002_upload_targets.sql — 上传会话补齐「目标对象」与「提交结果」两列
--
-- 为什么需要新增列（而不是把目标信息塞进已有的 object_id）：
-- upload_sessions.object_id 有外键 REFERENCES objects(id)，新文件在第一次分块上传
-- 之前 objects 行还不存在，插不进去。若为了满足外键先去建一条 current_version_id
-- 为 NULL 的 objects 行，一旦用户中途放弃上传就会留下永远没有内容的空对象，
-- 而「中断不留半成品」正是本卡的硬要求。
--
-- 所以拆成两处：
--   target_*   会话期间保存目标位置（可能指向尚未创建的对象），提交时才落 objects
--   object_id  提交成功后再填真实对象 ID，保持原外键语义与索引可用
--
-- result_version_id 用于「重复 complete 幂等」：已完成的会话直接回同一个版本，
-- 不能因为客户端网络重试就再追加一个版本行（版本只增不改，重复追加等于污染历史）。

ALTER TABLE upload_sessions ADD COLUMN target_object_id   TEXT NOT NULL DEFAULT '';
ALTER TABLE upload_sessions ADD COLUMN target_folder_id   TEXT NOT NULL DEFAULT '';
ALTER TABLE upload_sessions ADD COLUMN target_logical_path TEXT NOT NULL DEFAULT '';
ALTER TABLE upload_sessions ADD COLUMN target_name        TEXT NOT NULL DEFAULT '';
ALTER TABLE upload_sessions ADD COLUMN result_version_id  TEXT NOT NULL DEFAULT '';

-- 断点续传要按会话查「这个对象还有没有未完成的上传」，顺手补一个索引。
CREATE INDEX IF NOT EXISTS idx_upload_sessions_status ON upload_sessions(user_id, status);
