// Package metadata 负责服务端元数据存储：打开 SQLite、执行迁移、暴露连接池。
//
// 服务端元数据用 SQLite 是设计文档第 3 节（第 75 行）的冻结选型：单用户自建规模
// 足够，容量/并发增长后的迁移路径属实现细节。这里不做业务查询，只做基础设施。
package metadata

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	// 纯 Go 的 SQLite 驱动。选它而不选 mattn/go-sqlite3 的理由见 deploy/README.md：
	// 不需要 CGO、不需要本机装 gcc，Windows 上解压即用，符合「用户自建、脚本安装」的部署目标。
	_ "modernc.org/sqlite"

	"archivesync/server/migrations"
)

// DBFileName 是数据目录下元数据库的文件名。
const DBFileName = "archivesync.db"

// DB 包住 *sql.DB，让调用方不需要自己记住 DSN 参数。
type DB struct {
	*sql.DB
	path string
}

// Path 返回数据库文件的绝对路径，供日志与诊断信息展示。
func (d *DB) Path() string { return d.path }

// Open 在 dataDir 下打开（不存在则创建）元数据库，然后执行尚未应用的迁移。
//
// dataDir 会被自动创建。数据库文件固定为 DBFileName，便于安装脚本与备份脚本写死路径。
func Open(ctx context.Context, dataDir string) (*DB, error) {
	if dataDir == "" {
		return nil, fmt.Errorf("metadata: 数据目录不能为空")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("metadata: 创建数据目录 %s 失败: %w", dataDir, err)
	}

	path, err := filepath.Abs(filepath.Join(dataDir, DBFileName))
	if err != nil {
		return nil, fmt.Errorf("metadata: 解析数据库路径失败: %w", err)
	}

	// _pragma 参数由 modernc 驱动解析：打开即开外键与 WAL。
	// WAL 让读写不互相阻塞，单用户自建场景下足够；busy_timeout 避免瞬时锁冲突直接报错。
	//
	// _txlock=immediate 让写事务一开就取写锁（BEGIN IMMEDIATE），而不是先读后写、
	// 到写的时候才尝试把读锁升级成写锁。后者正是两台设备同时提交同一个对象时
	// 撞出 SQLITE_BUSY 的原因：比对「当前版本」与「客户端基线」必须和写版本行
	// 在同一个事务里原子完成，先读后写会让第二次升级锁失败。
	// 只读事务（ListChanges 用 sql.TxOptions{ReadOnly: true}）不受影响：
	// 驱动只在非只读事务上拼 "begin immediate"。
	dsn := "file:" + filepath.ToSlash(path) +
		"?_pragma=foreign_keys(1)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=busy_timeout(5000)" +
		"&_txlock=immediate"

	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("metadata: 打开数据库失败: %w", err)
	}
	// SQLite 写入是串行的，连接数放大只会增加锁竞争。2 条足够：
	// 一条给业务读写，一条给迁移/健康检查并发用。
	sqlDB.SetMaxOpenConns(2)
	sqlDB.SetMaxIdleConns(2)
	sqlDB.SetConnMaxLifetime(0)

	if err := sqlDB.PingContext(ctx); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("metadata: 连接数据库失败: %w", err)
	}

	db := &DB{DB: sqlDB, path: path}
	if err := db.migrate(ctx); err != nil {
		sqlDB.Close()
		return nil, err
	}
	return db, nil
}

// migrationFile 描述一个待执行的迁移脚本。
type migrationFile struct {
	name string
	body string
}

// loadMigrations 从嵌入文件系统里按文件名排序取出所有 .sql。
//
// 用文件名数字前缀排序（0001_、0002_…），不用时间戳，保证顺序在任何平台上一致。
func loadMigrations() ([]migrationFile, error) {
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return nil, fmt.Errorf("metadata: 读取迁移目录失败: %w", err)
	}
	var files []migrationFile
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		body, err := fs.ReadFile(migrations.FS, e.Name())
		if err != nil {
			return nil, fmt.Errorf("metadata: 读取迁移脚本 %s 失败: %w", e.Name(), err)
		}
		files = append(files, migrationFile{name: e.Name(), body: string(body)})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })
	if len(files) == 0 {
		return nil, fmt.Errorf("metadata: 没有找到任何 .sql 迁移脚本")
	}
	return files, nil
}

// migrate 按顺序执行尚未应用过的迁移，每个脚本一个事务。
//
// 已应用的脚本名记在 schema_migrations 里，重复启动不会重复执行。
// 迁移失败时该脚本整体回滚，库里不会留下半张表。
func (d *DB) migrate(ctx context.Context) error {
	// schema_migrations 本身不属于业务 schema，所以不用迁移脚本创建，
	// 直接 IF NOT EXISTS，保证第一次启动就能用。
	const createTable = `CREATE TABLE IF NOT EXISTS schema_migrations (
		name       TEXT PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`
	if _, err := d.ExecContext(ctx, createTable); err != nil {
		return fmt.Errorf("metadata: 创建 schema_migrations 失败: %w", err)
	}

	files, err := loadMigrations()
	if err != nil {
		return err
	}

	applied := map[string]bool{}
	rows, err := d.QueryContext(ctx, `SELECT name FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("metadata: 读取已应用迁移失败: %w", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return fmt.Errorf("metadata: 扫描迁移记录失败: %w", err)
		}
		applied[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("metadata: 遍历迁移记录失败: %w", err)
	}

	for _, f := range files {
		if applied[f.name] {
			continue
		}
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("metadata: 开启迁移事务 %s 失败: %w", f.name, err)
		}
		if _, err := tx.ExecContext(ctx, f.body); err != nil {
			tx.Rollback()
			return fmt.Errorf("metadata: 执行迁移 %s 失败: %w", f.name, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations (name, applied_at) VALUES (?, ?)`,
			f.name, time.Now().UnixMilli(),
		); err != nil {
			tx.Rollback()
			return fmt.Errorf("metadata: 记录迁移 %s 失败: %w", f.name, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("metadata: 提交迁移 %s 失败: %w", f.name, err)
		}
	}
	return nil
}

// Tables 返回当前库里的用户表名（不含 SQLite 内部表与 schema_migrations）。
//
// 供 /healthz 之外的诊断命令与测试核对「迁移到底建出了哪些表」。
func (d *DB) Tables(ctx context.Context) ([]string, error) {
	const q = `SELECT name FROM sqlite_master
	           WHERE type = 'table'
	             AND name NOT LIKE 'sqlite_%'
	             AND name <> 'schema_migrations'
	           ORDER BY name`
	rows, err := d.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("metadata: 查询表清单失败: %w", err)
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("metadata: 扫描表名失败: %w", err)
		}
		names = append(names, n)
	}
	return names, rows.Err()
}
