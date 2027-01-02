// Package version 管理 Clash-Core 的版本信息。
//
// 版本号由两处决定：
//   - 发布构建：release.yml 通过 -ldflags "-X main.Version=<ver> -X main.Commit=<sha>"
//     注入，main 启动时调用 Set 覆盖；
//   - 开发构建：回落到 DefaultVersion，其值必须与仓库根 VERSION 文件一致
//     （由 version_test.go 约束）。
package version

import (
	"runtime"
	"strings"
)

// DefaultVersion 是开发构建的默认版本，须与仓库根 VERSION 一致。
const DefaultVersion = "0.1.14"

// DefaultCommit 是未注入 commit 时的占位值。
const DefaultCommit = "unknown"

var (
	curVersion = DefaultVersion
	curCommit  = DefaultCommit
)

// Set 由 main 在启动时调用，传入 -ldflags 注入的值；空值保持原值不变。
func Set(v, c string) {
	if s := strings.TrimSpace(v); s != "" {
		curVersion = s
	}
	if s := strings.TrimSpace(c); s != "" {
		curCommit = s
	}
}

// Get 返回当前版本号。
func Get() string { return curVersion }

// Info 是 version 子命令与诊断输出的版本信息。
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	GoVersion string `json:"goVersion"`
	GOOS      string `json:"goos"`
	GOARCH    string `json:"goarch"`
}

// Current 返回当前构建的版本信息。
func Current() Info {
	return Info{
		Version:   curVersion,
		Commit:    curCommit,
		GoVersion: runtime.Version(),
		GOOS:      runtime.GOOS,
		GOARCH:    runtime.GOARCH,
	}
}
