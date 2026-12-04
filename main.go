package main

import (
	"embed"
	"os"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"

	"OssManager/internal/config"
	"OssManager/internal/singleinstance"
)

//go:embed all:frontend/dist
var assets embed.FS

func main() {
	// 旧版本把日志、状态与缓存直接写在程序目录下，这里先归入分类子目录，之后各处按新路径读写。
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
		println("Error:", err.Error())
		return
	}
	if !acquired {
		singleinstance.Activate("OssManager")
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
		println("Error:", err.Error())
	}
}
