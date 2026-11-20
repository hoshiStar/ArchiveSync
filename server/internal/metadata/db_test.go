package metadata

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// wantTables 是设计文档第 5 节「服务端 SQLite」要求的逻辑实体对应的物理表。
// 实体与表的对应关系：
//
//	User / Credential → users, credentials
//	Device            → devices
//	Folder            → folders
//	Object            → objects
//	ObjectVersion     → object_versions
//	ChangeLog         → changelog
//	UploadSession     → upload_sessions
var wantTables = []string{
	"changelog",
	"credentials",
	"devices",
	"folders",
	"object_versions",
	"objects",
	"upload_sessions",
	"users",
}

// TestOpenCreatesSchema 验证 QA 第 4 条：数据目录下真的生成了 SQLite 文件，
// 且迁移建出了第 5 节要求的全部实体表。
func TestOpenCreatesSchema(t *testing.T) {
	dir := t.TempDir()

	db, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	defer db.Close()

	// 数据库文件真实存在，且路径落在传入的数据目录下。
	if db.Path() != filepath.Join(dir, DBFileName) {
		t.Errorf("Path() = %q，期望 %q", db.Path(), filepath.Join(dir, DBFileName))
	}
	// 结束时 WAL 文件可能还在，用 > 0 判断主库文件已落盘。
	info, err := os.Stat(db.Path())
	if err != nil {
		t.Fatalf("数据库文件不存在: %v", err)
	}
	if info.Size() <= 0 {
		t.Errorf("数据库文件大小 = %d，期望 > 0", info.Size())
	}

	tables, err := db.Tables(context.Background())
	if err != nil {
		t.Fatalf("Tables 失败: %v", err)
	}
	got := append([]string(nil), tables...)
	sort.Strings(got)

	if len(got) != len(wantTables) {
		t.Fatalf("表数量 = %d，期望 %d。实际表: %v", len(got), len(wantTables), got)
	}
	for i, want := range wantTables {
		if got[i] != want {
			t.Errorf("第 %d 张表 = %q，期望 %q（实际全部: %v）", i+1, got[i], want, got)
		}
	}
}

// TestOpenIsIdempotent 验证重复打开不会重复执行迁移、不会报错。
// 服务重启是常态，这条路径必须稳。
func TestOpenIsIdempotent(t *testing.T) {
	dir := t.TempDir()

	first, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatalf("第一次 Open 失败: %v", err)
	}
	firstTables, _ := first.Tables(context.Background())
	first.Close()

	second, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatalf("第二次 Open 失败: %v", err)
	}
	defer second.Close()

	secondTables, err := second.Tables(context.Background())
	if err != nil {
		t.Fatalf("第二次 Tables 失败: %v", err)
	}
	if len(firstTables) != len(secondTables) {
		t.Errorf("两次打开的表数量不一致: %d vs %d", len(firstTables), len(secondTables))
	}

	// schema_migrations 的记录数应该正好等于迁移脚本数（每个脚本一条），
	// 而不是「1」——脚本会随里程碑增加，写死数字会让这条测试在每次加迁移时
	// 假失败，掩盖真正的重复应用问题。
	files, err := loadMigrations()
	if err != nil {
		t.Fatalf("读取迁移清单失败: %v", err)
	}
	var applied int
	if err := second.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("查询 schema_migrations 失败: %v", err)
	}
	if applied != len(files) {
		t.Errorf("schema_migrations 记录数 = %d，期望 %d（应等于迁移脚本数，重复 Open 不应重复应用）",
			applied, len(files))
	}
}

// TestSchemaCriticalColumns 抽查设计文档明确点名的关键列：
// 删除墓碑、变更序号、哈希。这些列消失说明 schema 偏离了第 5 节。
func TestSchemaCriticalColumns(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	defer db.Close()

	cases := []struct {
		table  string
		column string
	}{
		{"objects", "tombstoned_at"},        // 第 129 行「删除墓碑」
		{"object_versions", "content_hash"}, // 第 130 行「哈希」
		{"object_versions", "storage_key"},  // 磁盘路径与用户文件名解耦
		{"changelog", "seq"},                // 第 131 行「单调变更序号」
		{"upload_sessions", "byte_offset"},  // 第 132 行「分片/偏移」
		{"upload_sessions", "expires_at"},   // 第 132 行「有效期」
		{"credentials", "secret_hash"},      // 第 127 行「秘密材料存哈希」
		{"devices", "revoked_at"},           // 第 128 行「撤销状态」
	}

	for _, c := range cases {
		t.Run(c.table+"."+c.column, func(t *testing.T) {
			cols, err := columnsOf(db, c.table)
			if err != nil {
				t.Fatalf("读取 %s 的列失败: %v", c.table, err)
			}
			for _, got := range cols {
				if got == c.column {
					return
				}
			}
			t.Errorf("表 %s 缺少列 %s（实际列: %v）", c.table, c.column, cols)
		})
	}
}

// columnsOf 用 PRAGMA table_info 取表的列名。
func columnsOf(db *DB, table string) ([]string, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	return names, rows.Err()
}

// TestForeignKeysEnforced 验证 DSN 里的 foreign_keys(1) 真的生效——
// 这是我们为防止「删了对象留下孤儿版本」做的关键设置，必须确认落地。
func TestForeignKeysEnforced(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	defer db.Close()

	var on int
	if err := db.QueryRow(`PRAGMA foreign_keys`).Scan(&on); err != nil {
		t.Fatalf("查询 PRAGMA foreign_keys 失败: %v", err)
	}
	if on != 1 {
		t.Fatalf("foreign_keys = %d，期望 1", on)
	}

	// 插入一条不存在的 object 的版本，应被外键约束拒绝。
	_, err = db.Exec(
		`INSERT INTO object_versions (id, object_id, storage_key, content_hash, size, created_at)
		 VALUES ('v1', 'no-such-object', 'objects/x/y', 'hash', 1, 0)`)
	if err == nil {
		t.Error("向不存在的 object 插入版本竟然成功了，外键约束没生效")
	}
}
