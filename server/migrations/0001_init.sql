-- 0001_init.sql — ArchiveSync 服务端初始 schema
-- 依据：设计文档 v1.2 第 5 节「服务端 SQLite」。
-- 迁移按文件名数字前缀顺序执行，每个文件在一个事务内跑完，执行记录写入 schema_migrations。

PRAGMA foreign_keys = ON;

-- 用户身份与凭据。设计文档第 127 行：「秘密材料不明文存储（存哈希）」。
-- 表名用 users / credentials（SQLite 无「User / Credential」这种带斜杠的实体名，
-- 每个逻辑实体落一张物理表，对应关系见 deploy/README.md）。
CREATE TABLE IF NOT EXISTS users (
    id              TEXT PRIMARY KEY,
    display_name    TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL
);

-- 凭据：会话令牌哈希、配对码哈希都存这里，绝不存明文（第 127/170 行）。
-- kind 区分凭据类型；secret_hash 只存哈希；revoked_at 非空即失效。
CREATE TABLE IF NOT EXISTS credentials (
    id              TEXT PRIMARY KEY,
    user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device_id       TEXT,
    kind            TEXT NOT NULL CHECK (kind IN ('session_token', 'pairing_code')),
    secret_hash     TEXT NOT NULL,
    expires_at      INTEGER,
    revoked_at      INTEGER,
    created_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_credentials_user   ON credentials(user_id);
CREATE UNIQUE INDEX IF NOT EXISTS ux_credentials_secret_hash ON credentials(secret_hash);

-- 设备登记与撤销。设计文档第 128 行：设备 ID、所属用户、名称、撤销状态、最后活动时间。
CREATE TABLE IF NOT EXISTS devices (
    id              TEXT PRIMARY KEY,
    user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    display_name    TEXT NOT NULL DEFAULT '',
    platform        TEXT NOT NULL DEFAULT '',
    revoked_at      INTEGER,
    last_seen_at    INTEGER,
    created_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_devices_user ON devices(user_id);

-- 逻辑目录。设计文档第 129 行把「Folder / Object」合并描述，这里拆成两张表。
-- sync_mode 对齐第 5 节客户端的 inherit/sync/localOnly 三态（第 116 行）。
CREATE TABLE IF NOT EXISTS folders (
    id              TEXT PRIMARY KEY,
    user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    parent_id       TEXT REFERENCES folders(id) ON DELETE CASCADE,
    logical_path    TEXT NOT NULL,
    name            TEXT NOT NULL,
    sync_mode       TEXT NOT NULL DEFAULT 'inherit'
                    CHECK (sync_mode IN ('inherit', 'sync', 'localOnly')),
    deleted_at      INTEGER,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS ux_folders_user_path ON folders(user_id, logical_path);
CREATE INDEX IF NOT EXISTS idx_folders_parent ON folders(parent_id);

-- 对象（一个逻辑文件）。tombstoned_at 即设计文档第 129 行的「删除墓碑」，
-- 回收站 30 天由业务层按该字段判断（第 60 行、第 130 行）。
-- 注意：磁盘上的物理文件名以 id/内容哈希为准，绝不用用户文件名，
-- 否则 Windows 的非法字符、结尾点空格、设备名会静默吞掉数据（见 deploy/README.md）。
CREATE TABLE IF NOT EXISTS objects (
    id              TEXT PRIMARY KEY,
    user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    folder_id       TEXT REFERENCES folders(id) ON DELETE SET NULL,
    logical_path    TEXT NOT NULL,
    name            TEXT NOT NULL,
    current_version_id TEXT,
    size            INTEGER NOT NULL DEFAULT 0,
    content_hash    TEXT NOT NULL DEFAULT '',
    tombstoned_at   INTEGER,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_objects_user   ON objects(user_id);
CREATE INDEX IF NOT EXISTS idx_objects_folder ON objects(folder_id);
CREATE INDEX IF NOT EXISTS idx_objects_tombstone ON objects(tombstoned_at);

-- 对象版本。设计文档第 130 行：每对象保留最近 5 个版本，超出后按时间清理最旧版本。
-- storage_key 是磁盘上的相对路径（objects/<object_id>/<version_id>），
-- 与用户可见文件名无关。
CREATE TABLE IF NOT EXISTS object_versions (
    id              TEXT PRIMARY KEY,
    object_id       TEXT NOT NULL REFERENCES objects(id) ON DELETE CASCADE,
    storage_key     TEXT NOT NULL,
    content_hash    TEXT NOT NULL,
    size            INTEGER NOT NULL,
    device_id       TEXT REFERENCES devices(id) ON DELETE SET NULL,
    created_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_object_versions_object ON object_versions(object_id, created_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS ux_object_versions_storage_key ON object_versions(storage_key);

-- 单调变更序号，供客户端 /changes?since={cursor} 增量拉取（第 131/180 行）。
-- seq 用 AUTOINCREMENT 保证单调且不复用（普通 INTEGER PRIMARY KEY 删除后会复用 rowid）。
CREATE TABLE IF NOT EXISTS changelog (
    seq             INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    entity_type     TEXT NOT NULL CHECK (entity_type IN ('folder', 'object', 'version')),
    entity_id       TEXT NOT NULL,
    operation       TEXT NOT NULL CHECK (operation IN ('create', 'update', 'delete', 'restore')),
    version_id      TEXT,
    device_id       TEXT REFERENCES devices(id) ON DELETE SET NULL,
    created_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_changelog_user_seq ON changelog(user_id, seq);
CREATE INDEX IF NOT EXISTS idx_changelog_entity   ON changelog(entity_type, entity_id);

-- 上传会话与断点续传。设计文档第 132 行：分片/偏移、有效期、校验及完成状态。
-- 分块 8 MB、单文件上限 4 GB 为初值（第 172 行），落库以便后续调整。
CREATE TABLE IF NOT EXISTS upload_sessions (
    id              TEXT PRIMARY KEY,
    user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    object_id       TEXT REFERENCES objects(id) ON DELETE CASCADE,
    device_id       TEXT REFERENCES devices(id) ON DELETE SET NULL,
    idempotency_key TEXT NOT NULL,
    total_size      INTEGER NOT NULL,
    chunk_size      INTEGER NOT NULL DEFAULT 8388608,
    byte_offset     INTEGER NOT NULL DEFAULT 0,
    expected_hash   TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'open'
                    CHECK (status IN ('open', 'completed', 'aborted', 'expired')),
    expires_at      INTEGER NOT NULL,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS ux_upload_sessions_idem ON upload_sessions(user_id, idempotency_key);
CREATE INDEX IF NOT EXISTS idx_upload_sessions_object ON upload_sessions(object_id);
