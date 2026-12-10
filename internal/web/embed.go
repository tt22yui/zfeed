// Package web 打包前端资源：模板与静态文件全部嵌进二进制，
// 运行镜像里不需要任何外部文件。
package web

import "embed"

// FS 包含 templates/ 与 static/ 两个目录。
//
//go:embed templates static
var FS embed.FS
