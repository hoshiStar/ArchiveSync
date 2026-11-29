-- P2-A1：遥测本地统计（拍板 a：服务端本地聚合，客户端默认关）。
-- 事件表按 roadmap §6 白名单收事件；字段红线：不上传文件名、路径、内容哈希，
-- 大小用桶、target 用哈希（客户端侧保证，服务端只存 fields_json）。
-- 单用户自建场景，量级极小；90 天清理由终态指令清理同款周期任务顺带做（P2-A2 调度）。
CREATE TABLE IF NOT EXISTS telemetry_events (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  ts           INTEGER NOT NULL,
  user_id      TEXT NOT NULL,
  device_id    TEXT NOT NULL,
  platform     TEXT NOT NULL DEFAULT '',
  app_version  TEXT NOT NULL DEFAULT '',
  name         TEXT NOT NULL,
  fields_json  TEXT NOT NULL DEFAULT '{}'
);

CREATE INDEX IF NOT EXISTS idx_telemetry_name_ts ON telemetry_events (name, ts);
CREATE INDEX IF NOT EXISTS idx_telemetry_user_ts ON telemetry_events (user_id, ts);
