//go:build android

// Package mobile 提供 gomobile bind 可用的最小 Android 桥接 API（S-A1 PoC 骨架）。
//
// 目标：在 Kotlin 侧通过自动生成绑定完成 ① 查询平台能力与数据目录、② 注入
// VpnService fd、③ 启动本机回环 HTTP 服务供 WebView 加载共享 SPA。
// A-C4 阶段将把 StartWeb 与 cmd/clash-core 的网关装配逻辑统一，避免重复维护。
package mobile

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Muzi2333/clash-core/internal/api"
	"github.com/Muzi2333/clash-core/internal/api/legacy"
	"github.com/Muzi2333/clash-core/internal/helper"
	"github.com/Muzi2333/clash-core/internal/platform"
	"github.com/Muzi2333/clash-core/internal/version"
	androidplatform "github.com/Muzi2333/clash-core/platform/android"
)

var (
	serverMu   sync.Mutex
	server     *http.Server
	listenAddr string
)

// Version 返回 Core 版本号（用于 Kotlin 侧与 App 版本同步核对）。
func Version() string { return version.Get() }

// SetFilesDir 把 Kotlin 的 Context.filesDir 注入 Go 进程环境，确保
// platform/android.Paths() 指向应用私有目录（gomobile 无法直接读 Java System.getProperty）。
func SetFilesDir(dir string) {
	if dir != "" {
		_ = os.Setenv("CORE_FILES_DIR", dir)
	}
}

// SetVpnFd 注入 VpnService.Builder.establish() 所得 fd 与 MTU；fd < 0 表示断开。
func SetVpnFd(fd, mtu int) { androidplatform.SetVpnFd(fd, mtu) }

// SocketProtector 由 Kotlin 实现：Protect(fd) 内部调用 VpnService.protect(fd)。
// 命名接口（非 alias）以便 gomobile 生成对应的 Java 接口；方法集与
// platform/android 的实现接口一致，可直接互传。
type SocketProtector interface {
	Protect(fd int) bool
}

// SetSocketProtector 注册出站 socket 保护回调（VPN 断开后传 nil）。
func SetSocketProtector(p SocketProtector) {
	if p == nil {
		androidplatform.SetSocketProtector(nil)
		return
	}
	androidplatform.SetSocketProtector(p)
}

// ClearSocketProtector 清除保护回调（gomobile 生成的 Java 参数不可为 null，
// Kotlin 断开 VPN 时调用本方法清空）。
func ClearSocketProtector() { androidplatform.SetSocketProtector(nil) }

// StartCore 以库形态启动嵌入式 Mihomo 内核（消费已注入的 tun fd）。
// configPath 传 etc/config.yaml；不存在时由 Go 侧写入空配置兜底。
func StartCore(configPath string, fd, mtu int) error {
	return androidplatform.StartKernel(configPath, fd, mtu)
}

// StopKernel 停止嵌入式内核并释放 TUN/listener。
func StopKernel() error { return androidplatform.StopKernel() }

// KernelRunning 报告嵌入式内核是否在运行。
func KernelRunning() bool { return androidplatform.KernelRunning() }

// ClearVpnFd 断开 VPN 时清除 fd。
func ClearVpnFd() { androidplatform.ClearVpnFd() }

// VpnFd 返回当前 tun fd（未注入时为 -1）。
func VpnFd() int {
	fd, _ := androidplatform.VpnFd()
	return fd
}

// VpnMtu 返回当前 tun MTU（未注入时为 0）。
func VpnMtu() int {
	_, mtu := androidplatform.VpnFd()
	return mtu
}

// CapabilitiesJSON 返回 /api/runtime 使用的能力字段表 JSON。
func CapabilitiesJSON() string {
	adapter, err := platform.Current()
	if err != nil {
		return "{}"
	}
	caps := adapter.Capabilities()
	fields := map[string]bool{
		"appIcons":                  caps.AppIcons,
		"appUpdates":                caps.AppUpdates,
		"hostProxyEnvironment":      caps.HostProxyEnvironment,
		"nativeFolderAuthorization": caps.FolderAuth,
		"externalCore":              caps.ExternalCore,
		"tun":                       caps.Tun,
		"bypassRouter":              caps.BypassRouter,
		"installedApps":             caps.InstalledApps,
		"foreground":                caps.Foreground,
		"autoStart":                 caps.AutoStart,
		"deepLink":                  caps.DeepLink,
		"proxyAuth":                 caps.ProxyAuth,
		"uiLanguage":                caps.UILanguage,
	}
	body, _ := json.Marshal(fields)
	return string(body)
}

// PathsJSON 返回 Android 平台数据目录布局 JSON（filesDir/etc、filesDir/var 等）。
func PathsJSON() string {
	adapter, err := platform.Current()
	if err != nil {
		return "{}"
	}
	body, _ := json.Marshal(adapter.Paths())
	return string(body)
}

// defaultReleaseRepo 是 App 的 GitHub 发布仓库。Android 壳启动 Web 服务时
// 不额外注入环境变量，若不提供默认值，网关会认为未绑定发布仓库，
// /api/app/check-update 恒返回 sourceConfigured=false，应用内更新提示与安装永远不可用。
const defaultReleaseRepo = "Muzixy/Clash-App"

// mobileReleaseRepo 返回应用内更新检查使用的仓库：CORE_RELEASE_REPO 覆盖，缺省用 App 发布仓库。
func mobileReleaseRepo() string {
	if value := strings.TrimSpace(os.Getenv("CORE_RELEASE_REPO")); value != "" {
		return value
	}
	return defaultReleaseRepo
}

// StartWeb 在 Android 应用进程内启动本机回环 HTTP 服务，供 WebView 加载共享 SPA。
// 重复调用直接返回当前监听地址（幂等）；listen 传入 "127.0.0.1:0" 时由系统分配端口，
// 返回值即实际监听地址（如 "127.0.0.1:17890"），Kotlin 侧据此加载 WebView。
func StartWeb(listen, publicDir string) (string, error) {
	serverMu.Lock()
	defer serverMu.Unlock()
	if server != nil {
		return listenAddr, nil
	}
	adapter, err := platform.Current()
	if err != nil {
		return "", err
	}
	if listen == "" {
		listen = "127.0.0.1:17890"
	}
	paths := adapter.Paths()
	if publicDir == "" {
		publicDir = os.Getenv("CORE_PUBLIC_DIR")
	}
	if publicDir == "" {
		publicDir = filepath.Join(paths.AppDir, "public")
	}
	if err := os.MkdirAll(paths.ConfigDir, 0o700); err != nil {
		return "", fmt.Errorf("创建配置目录失败: %w", err)
	}
	if err := os.MkdirAll(paths.StateDir, 0o700); err != nil {
		return "", fmt.Errorf("创建状态目录失败: %w", err)
	}

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return "", fmt.Errorf("监听 %s 失败: %w", listen, err)
	}
	caps := adapter.Capabilities()
	// A-C4 嵌入式运行时（第一阶段）：在进程内实例化与独立 helper 相同的
	// internal/helper.Server，legacy 网关经 privileged.Client 的内存传输通道
	// 直接调用其端点，不再依赖 Unix socket（Android 上不存在）。
	// A-C4 嵌入式运行时：进程内 helper + 库形态内核控制，
	// legacy 网关的启停端点直接驱动进程内内核，不再 exec 外部二进制。
	helperSrv, err := helper.New(adapter, helper.Options{
		Version:        version.Get(),
		EmbeddedKernel: embeddedKernelControl{},
	})
	if err != nil {
		return "", fmt.Errorf("初始化嵌入式 helper 失败: %w", err)
	}
	gw := legacy.New(legacy.Options{
		Platform:         string(platform.Android),
		ConfigDir:        paths.ConfigDir,
		StateDir:         paths.StateDir,
		PublicDir:        publicDir,
		ListenAddr:       ln.Addr().String(),
		AuthUser:         "admin",
		LocalTrusted:     true,
		PrivilegedSocket: "",
		EmbeddedHelper:   helperSrv,
		EmbeddedKernel:   true,
		SetEmbeddedMode:  androidplatform.SetEmbeddedMode,
		ReleaseRepo:      mobileReleaseRepo(),
		Capabilities: map[string]bool{
			"appIcons":                  caps.AppIcons,
			"appUpdates":                caps.AppUpdates,
			"hostProxyEnvironment":      caps.HostProxyEnvironment,
			"nativeFolderAuthorization": caps.FolderAuth,
			"externalCore":              caps.ExternalCore,
			"tun":                       caps.Tun,
			"bypassRouter":              caps.BypassRouter,
			"installedApps":             caps.InstalledApps,
			"foreground":                caps.Foreground,
			"autoStart":                 caps.AutoStart,
			"deepLink":                  caps.DeepLink,
			"proxyAuth":                 caps.ProxyAuth,
			"uiLanguage":                caps.UILanguage,
		},
	})
	handler := api.New(api.Deps{Platform: adapter, Legacy: gw.Handler()}).Handler()
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	server = srv
	listenAddr = ln.Addr().String()
	bg, cancel := context.WithCancel(context.Background())
	gw.Start(bg)
	go func() {
		_ = srv.Serve(ln)
		cancel()
		gw.Shutdown(context.Background())
		helperSrv.Close()
		serverMu.Lock()
		if server == srv {
			server = nil
			listenAddr = ""
		}
		serverMu.Unlock()
	}()
	return listenAddr, nil
}

// StopWeb 停止本机 HTTP 服务并释放监听端口。
func StopWeb() error {
	serverMu.Lock()
	srv := server
	server = nil
	serverMu.Unlock()
	if srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return srv.Shutdown(ctx)
}

// ListenAddr 返回当前 HTTP 服务实际监听地址，未启动时返回空串。
func ListenAddr() string {
	serverMu.Lock()
	defer serverMu.Unlock()
	return listenAddr
}

// embeddedKernelControl 把 helper.KernelControl 桥接到 platform/android 的内核实现。
type embeddedKernelControl struct{}

func (embeddedKernelControl) Start(ctx context.Context, configPath string) error {
	return androidplatform.StartEmbeddedKernel(ctx, configPath)
}

func (embeddedKernelControl) Stop(ctx context.Context) error {
	return androidplatform.StopEmbeddedKernel(ctx)
}

func (embeddedKernelControl) Running() bool { return androidplatform.EmbeddedKernelRunning() }

func (embeddedKernelControl) Validate(ctx context.Context, configPath string) error {
	return androidplatform.ValidateEmbeddedKernel(ctx, configPath)
}
