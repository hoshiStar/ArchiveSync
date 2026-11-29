-- P2-A5：session_end 检查点的会话透传。
-- 上传开会话请求体新增 checkpoint_kind（仅接受空或 session_end），随会话保存，
-- complete 时落到版本行。空串 = 既有行为（object_versions.checkpoint_kind DDL
-- 默认 'recent'，见 0006）。列加在 upload_sessions 而不是版本行上，是因为
-- kind 在开会话那一刻就确定了，跟会话走比跟分块走简单。
ALTER TABLE upload_sessions ADD COLUMN checkpoint_kind TEXT NOT NULL DEFAULT '';
