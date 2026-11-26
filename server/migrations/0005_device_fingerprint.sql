-- 0005_device_fingerprint.sql — 设备稳定指纹（B3）
--
-- 背景：此前配对每次都新建一条设备行，客户端不带任何稳定标识，重装 App、
-- 清会话、脚本重跑都会在设备管理里堆出一串同名重复条目。指纹是客户端本地
-- 持久化的匿名随机 UUID（不读设备序列号、不读用户名），配对时上报：
--   - 同用户 + 同指纹 + 未撤销的身份行存在 → 复用该行，轮换令牌；
--   - 指纹为空（旧客户端 / 手工 curl）→ 维持原行为，新建一行；
--   - 命中的是已撤销身份 → 不复用，被撤销的设备不能凭旧指纹复活。
--
-- 唯一索引只约束非空指纹：存量行与不上报指纹的条目 fingerprint=''，不参与
-- 唯一性判断，避免给历史数据套上本不存在的身份约束。

ALTER TABLE devices ADD COLUMN fingerprint TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_devices_user_fp ON devices(user_id, fingerprint);

-- 唯一约束只覆盖未撤销行：被撤销的身份不参与复用，也不该挡住同一指纹
-- 之后新建一条活跃行。若把撤销行也纳入唯一索引，复用被拒后无法补建。
CREATE UNIQUE INDEX IF NOT EXISTS idx_devices_fp_unique ON devices(user_id, fingerprint)
WHERE fingerprint <> '' AND revoked_at IS NULL;
