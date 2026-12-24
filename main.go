package main

import (
	"embed"
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/windows"

	"OssManager/internal/config"
	"OssManager/internal/singleinstance"
)

//go:embed all:frontend/dist
var assets embed.FS

// showError 用 Windows 消息框显示启动错误；GUI 程序没有控制台，println 用户看不到。
// @param title 消息框标题
// @param text 错误内容
func showError(title, text string) {
	titlePtr, err := syscall.UTF16PtrFromString(title)
	if err != nil {
		return
	}
	textPtr, err := syscall.UTF16PtrFromString(text)
	if err != nil {
		return
	}
	user32 := syscall.NewLazyDLL("user32.dll")
	proc := user32.NewProc("MessageBoxW")
	// MB_ICONERROR | MB_SETFOREGROUND | MB_TOPMOST，保证用户能看到启动失败原因。
	proc.Call(0, uintptr(unsafe.Pointer(textPtr)), uintptr(unsafe.Pointer(titlePtr)), 0x00000010|0x00010000|0x00040000)
}

func main() {
	defer func() {
		if recovered := recover(); recovered != nil {
			logf("panic %v", recovered)
			showError("OssManager 启动失败", fmt.Sprintf("程序启动异常：%v", recovered))
		}
	}()
	// 旧版本把日志、状态与缓存写在数据目录根下，旧便携版写在 exe 同目录；
	// 这里统一把数据迁入用户数据目录，之后各处按新路径读写。
	config.MigrateLayout()
	if len(os.Args) > 1 && os.Args[1] == "--autotest" {
		runAutotest()
		return
	}
	// 后台挂载进程：不启动 Wails 界面，仅按 mounts.txt 维护盘符。
	if len(os.Args) > 1 && os.Args[1] == "--mount-daemon" {
		runMountDaemon()
		return
	}
	acquired, err := singleinstance.Acquire("OssManager")
	if err != nil {
		logf("single instance err=%v", err)
		showError("OssManager 启动失败", "无法创建单实例锁："+err.Error())
		return
	}
	if !acquired {
		if !singleinstance.Activate("OssManager") {
			showError("OssManager", "OssManager 已在运行，但未找到主窗口。\n请在任务管理器中结束 OssManager.exe 后重试。")
		}
		return
	}
	app := NewApp()

	appOptions := &options.App{
		Title:     "OssManager",
		Frameless: true,
		Width:     1120,
		Height:    760,
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		BackgroundColour: &options.RGBA{R: 27, G: 38, B: 54, A: 1},
		OnStartup:        app.startup,
		OnShutdown:       app.shutdown,
		DragAndDrop: &options.DragAndDrop{
			EnableFileDrop: true,
		},
		// 缺少 WebView2 运行库时给出中文提示，避免新环境里只看到英文或不理解为什么打不开。
		Windows: &windows.Options{
			Messages: &windows.Messages{
				InstallationRequired: "运行 OssManager 需要 Microsoft Edge WebView2 运行库。\n点击「确定」将自动下载并静默安装，请稍候。",
				UpdateRequired:       "WebView2 运行库版本过旧，需要更新。\n点击「确定」将自动下载并静默安装，请稍候。",
				MissingRequirements:  "缺少运行环境",
				Webview2NotInstalled: "未安装 WebView2 运行库",
				Error:                "启动失败",
				FailedToInstall:      "WebView2 运行库安装失败，请检查网络后重试，或手动安装 Microsoft Edge WebView2 Runtime。",
				DownloadPage:         "运行 OssManager 需要 WebView2 运行库，最低版本：",
				PressOKToInstall:     "",
				ContactAdmin:         "运行 OssManager 需要 WebView2 运行库，请联系系统管理员安装。",
				InvalidFixedWebview2: "指定的 WebView2 运行库路径无效。",
				WebView2ProcessCrash: "WebView2 进程异常退出，请重新启动 OssManager。",
			},
		},
		Bind: []interface{}{
			app,
		},
	}
	// 按上次保存的尺寸创建窗口：界面启动后再调整，窗口会先按默认尺寸出现再跳变。
	if size, ok := config.LoadWindowSize(); ok {
		appOptions.Width = size.Width
		appOptions.Height = size.Height
	}

	err = wails.Run(appOptions)

	if err != nil {
		logf("wails run err=%v", err)
		message := "程序启动失败：\n" + err.Error()
		if strings.Contains(strings.ToLower(err.Error()), "webview2") {
			message += "\n\n请安装 Microsoft Edge WebView2 运行库后重试。"
		}
		showError("OssManager 启动失败", message)
	}
}
