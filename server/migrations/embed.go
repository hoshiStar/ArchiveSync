// Package migrations 只做一件事：把 migrations 目录里的 .sql 文件编译进二进制。
//
// 这样服务端部署成单个 exe 后不需要把 SQL 文件一起拷过去，安装脚本也就少一个
// 「SQL 文件放错目录导致建表失败」的失败面（设计文档第 14 节第 9 条要求 Windows
// 压缩包 + PowerShell 脚本安装，单文件最省事）。
package migrations

import "embed"

// FS 保存按文件名排序的迁移脚本，0001_init.sql 是初始 schema。
//
//go:embed *.sql
var FS embed.FS
