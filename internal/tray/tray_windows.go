//go:build windows

// Package tray 提供后台挂载进程的系统托盘入口。
// 托盘使用 Win32 Shell_NotifyIcon 实现，不依赖第三方库；菜单可查看挂载状态、
// 重新挂载失败项、卸载单个盘符、切换开机自启和退出后台。
package tray

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	wmApp        = 0x8000
	wmTray       = wmApp + 1
	wmCommand    = 0x0111
	wmDestroy    = 0x0002
	wmClose      = 0x0010
	wmNull       = 0x0000
	wmRButtonUp  = 0x0205
	wmLButtonUp  = 0x0202
	wmLButtonDbl = 0x0203

	nimAdd    = 0
	nimModify = 1
	nimDelete = 2

	nifMessage = 0x00000001
	nifIcon    = 0x00000002
	nifTip     = 0x00000004

	mfString    = 0x00000000
	mfGrayed    = 0x00000001
	mfChecked   = 0x00000008
	mfSeparator = 0x00000800

	tpmRightButton = 0x0002
	tpmReturnCmd   = 0x0100

	idiApplication = 32512
)

// Item 是托盘菜单中的一条挂载状态。
type Item struct {
	Drive  string
	Remote string
	State  string
	Error  string
}

// Callbacks 是托盘菜单需要调用的宿主函数。
type Callbacks struct {
	Open            func()
	Exit            func()
	Items           func() []Item
	Unmount         func(drive string)
	Remount         func()
	Autostart       func() bool
	ToggleAutostart func() bool
}

var (
	user32  = windows.NewLazySystemDLL("user32.dll")
	shell32 = windows.NewLazySystemDLL("shell32.dll")

	procRegisterClassExW = user32.NewProc("RegisterClassExW")
	procCreateWindowExW  = user32.NewProc("CreateWindowExW")
	procDefWindowProcW   = user32.NewProc("DefWindowProcW")
	procDestroyWindow    = user32.NewProc("DestroyWindow")
	procGetMessageW      = user32.NewProc("GetMessageW")
	procTranslateMessage = user32.NewProc("TranslateMessage")
	procDispatchMessageW = user32.NewProc("DispatchMessageW")
	procPostQuitMessage  = user32.NewProc("PostQuitMessage")
	procPostMessageW     = user32.NewProc("PostMessageW")
	procGetModuleHandleW = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetModuleHandleW")
	procLoadIconW        = user32.NewProc("LoadIconW")
	procExtractIconExW   = shell32.NewProc("ExtractIconExW")
	procCreatePopupMenu  = user32.NewProc("CreatePopupMenu")
	procAppendMenuW      = user32.NewProc("AppendMenuW")
	procDestroyMenu      = user32.NewProc("DestroyMenu")
	procTrackPopupMenu   = user32.NewProc("TrackPopupMenu")
	procSetForeground    = user32.NewProc("SetForegroundWindow")
	procGetCursorPos     = user32.NewProc("GetCursorPos")
	procShellNotifyIcon  = shell32.NewProc("Shell_NotifyIconW")

	className = syscall.StringToUTF16Ptr("OssManagerTrayWindow")

	mu        sync.Mutex
	current   *Callbacks
	hwnd      uintptr
	icon      uintptr
	menuItems []Item
	stopped   bool
	wndProcCB = windows.NewCallback(wndProc)
)

type wndClassExW struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   uintptr
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	SmallIcon  uintptr
}

type point struct {
	X int32
	Y int32
}

type msgW struct {
	Hwnd     uintptr
	Message  uint32
	WParam   uintptr
	LParam   uintptr
	Time     uint32
	Pt       point
	LPrivate uint32
}

type notifyIconDataW struct {
	Size             uint32
	Wnd              uintptr
	ID               uint32
	Flags            uint32
	CallbackMessage  uint32
	Icon             uintptr
	Tip              [128]uint16
	State            uint32
	StateMask        uint32
	Info             [256]uint16
	TimeoutOrVersion uint32
	InfoTitle        [64]uint16
	InfoFlags        uint32
	GuidItem         windows.GUID
	BalloonIcon      uintptr
}

// Run 创建托盘图标并进入 Windows 消息循环；调用线程会被锁定。
func Run(cb Callbacks) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	mu.Lock()
	current = &cb
	stopped = false
	mu.Unlock()

	hInstance, _, _ := procGetModuleHandleW.Call(0)
	class := wndClassExW{
		Size:      uint32(unsafe.Sizeof(wndClassExW{})),
		WndProc:   wndProcCB,
		Instance:  hInstance,
		ClassName: className,
	}
	atom, _, err := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&class)))
	if atom == 0 {
		return fmt.Errorf("注册托盘窗口失败：%v", err)
	}
	window, _, err := procCreateWindowExW.Call(
		0, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(className)),
		0, 0, 0, 0, 0, 0, 0, hInstance, 0,
	)
	if window == 0 {
		return fmt.Errorf("创建托盘窗口失败：%v", err)
	}
	mu.Lock()
	hwnd = window
	icon = loadIcon()
	mu.Unlock()

	data := notifyData()
	if ok, _, err := procShellNotifyIcon.Call(nimAdd, uintptr(unsafe.Pointer(&data))); ok == 0 {
		return fmt.Errorf("添加托盘图标失败：%v", err)
	}
	updateTip()

	var msg msgW
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}
	removeIcon()
	return nil
}

// Stop 请求托盘退出消息循环。
func Stop() {
	mu.Lock()
	h := hwnd
	stopped = true
	mu.Unlock()
	if h != 0 {
		procPostMessageW.Call(h, wmClose, 0, 0)
	}
}

// Update 刷新托盘提示文字，在挂载状态变化后调用。
func Update() {
	updateTip()
}

func loadIcon() uintptr {
	exe, err := os.Executable()
	if err == nil {
		path, _ := syscall.UTF16PtrFromString(exe)
		var large, small uintptr
		count, _, _ := procExtractIconExW.Call(uintptr(unsafe.Pointer(path)), 0,
			uintptr(unsafe.Pointer(&large)), uintptr(unsafe.Pointer(&small)), 1)
		if count > 0 && large != 0 {
			return large
		}
	}
	icon, _, _ := procLoadIconW.Call(0, idiApplication)
	return icon
}

func notifyData() notifyIconDataW {
	mu.Lock()
	h := hwnd
	ic := icon
	mu.Unlock()
	data := notifyIconDataW{
		Wnd:             h,
		ID:              1,
		Flags:           nifMessage | nifIcon | nifTip,
		CallbackMessage: wmTray,
		Icon:            ic,
	}
	data.Size = uint32(unsafe.Sizeof(data))
	copyString(data.Tip[:], tipText())
	return data
}

func updateTip() {
	mu.Lock()
	h := hwnd
	mu.Unlock()
	if h == 0 {
		return
	}
	data := notifyData()
	procShellNotifyIcon.Call(nimModify, uintptr(unsafe.Pointer(&data)))
}

func removeIcon() {
	mu.Lock()
	h := hwnd
	hwnd = 0
	mu.Unlock()
	if h == 0 {
		return
	}
	data := notifyIconDataW{Wnd: h, ID: 1}
	data.Size = uint32(unsafe.Sizeof(data))
	procShellNotifyIcon.Call(nimDelete, uintptr(unsafe.Pointer(&data)))
	procDestroyWindow.Call(h)
}

func tipText() string {
	mu.Lock()
	cb := current
	mu.Unlock()
	if cb == nil || cb.Items == nil {
		return "OssManager 后台挂载"
	}
	items := cb.Items()
	if len(items) == 0 {
		return "OssManager 后台挂载\n当前没有挂载"
	}
	var builder strings.Builder
	builder.WriteString("OssManager 后台挂载")
	for _, item := range items {
		builder.WriteString("\n")
		builder.WriteString(item.Drive)
		if item.Remote != "" {
			builder.WriteString(" ")
			builder.WriteString(item.Remote)
		}
		switch item.State {
		case "mounted":
			builder.WriteString(" 已挂载")
		case "error":
			builder.WriteString(" 挂载失败")
		default:
			builder.WriteString(" 等待挂载")
		}
	}
	return truncate(builder.String(), 127)
}

func wndProc(hwnd, msg, wparam, lparam uintptr) uintptr {
	switch msg {
	case wmTray:
		switch uint32(lparam) & 0xffff {
		case wmRButtonUp:
			showMenu(hwnd)
		case wmLButtonUp, wmLButtonDbl:
			runOpen()
		}
		return 0
	case wmCommand:
		handleCommand(int(wparam & 0xffff))
		return 0
	case wmClose:
		procDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, msg, wparam, lparam)
	return ret
}

func showMenu(hwnd uintptr) {
	mu.Lock()
	cb := current
	mu.Unlock()
	if cb == nil {
		return
	}
	items := []Item{}
	if cb.Items != nil {
		items = cb.Items()
	}
	mu.Lock()
	menuItems = items
	mu.Unlock()
	menu, _, _ := procCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer procDestroyMenu.Call(menu)
	appendItem(menu, mfString, 1, "打开 OssManager")
	appendItem(menu, mfSeparator, 0, "")
	if len(items) == 0 {
		appendItem(menu, mfString|mfGrayed, 0, "当前没有挂载")
	}
	mounted := 0
	for _, item := range items {
		label := item.Drive + " " + item.Remote
		switch item.State {
		case "mounted":
			label += "（已挂载）"
			mounted++
		case "error":
			label += "（失败）"
		default:
			label += "（等待挂载）"
		}
		appendItem(menu, mfString|mfGrayed, 0, label)
	}
	if mounted > 0 {
		appendItem(menu, mfSeparator, 0, "")
		for index, item := range items {
			if item.State != "mounted" {
				continue
			}
			appendItem(menu, mfString, uintptr(100+index), "卸载 "+item.Drive)
		}
	}
	appendItem(menu, mfSeparator, 0, "")
	appendItem(menu, mfString, 2, "重新挂载失败的盘符")
	autostart := false
	if cb.Autostart != nil {
		autostart = cb.Autostart()
	}
	flags := uintptr(mfString)
	if autostart {
		flags |= mfChecked
	}
	appendItem(menu, flags, 3, "开机自动启动后台挂载")
	appendItem(menu, mfSeparator, 0, "")
	appendItem(menu, mfString, 4, "退出后台")

	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	procSetForeground.Call(hwnd)
	cmd, _, _ := procTrackPopupMenu.Call(menu, tpmRightButton|tpmReturnCmd, uintptr(pt.X), uintptr(pt.Y), 0, hwnd, 0)
	procPostMessageW.Call(hwnd, wmNull, 0, 0)
	if cmd != 0 {
		handleCommand(int(cmd))
	}
}

func appendItem(menu uintptr, flags uintptr, id uintptr, label string) {
	var ptr *uint16
	if label != "" {
		ptr, _ = syscall.UTF16PtrFromString(label)
	}
	procAppendMenuW.Call(menu, flags, id, uintptr(unsafe.Pointer(ptr)))
}

func handleCommand(id int) {
	mu.Lock()
	cb := current
	items := append([]Item(nil), menuItems...)
	mu.Unlock()
	if cb == nil {
		return
	}
	switch id {
	case 1:
		runOpen()
	case 2:
		if cb.Remount != nil {
			cb.Remount()
		}
	case 3:
		if cb.ToggleAutostart != nil {
			cb.ToggleAutostart()
		}
	case 4:
		if cb.Exit != nil {
			cb.Exit()
		}
	default:
		if id >= 100 && id-100 < len(items) && cb.Unmount != nil {
			cb.Unmount(items[id-100].Drive)
		}
	}
}

func runOpen() {
	mu.Lock()
	cb := current
	mu.Unlock()
	if cb != nil && cb.Open != nil {
		cb.Open()
	}
}

func copyString(dst []uint16, value string) {
	src := syscall.StringToUTF16(value)
	if len(src) > len(dst) {
		src = src[:len(dst)]
		src[len(src)-1] = 0
	}
	copy(dst, src)
}

func truncate(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}
