package main

import (
	"embed"
	"os"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"

	"OssManager/internal/singleinstance"
)

//go:embed all:frontend/dist
var assets embed.FS

func main() {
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

	err = wails.Run(&options.App{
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
	})

	if err != nil {
		println("Error:", err.Error())
	}
}
