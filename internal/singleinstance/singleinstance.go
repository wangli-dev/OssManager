package singleinstance

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32                  = windows.NewLazySystemDLL("user32.dll")
	procFindWindowW         = user32.NewProc("FindWindowW")
	procShowWindow          = user32.NewProc("ShowWindow")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
)

// Acquire 获取命名互斥体；返回 false 表示已有实例在运行。
func Acquire(name string) (bool, error) {
	handle, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(name))
	if err != nil {
		return false, err
	}
	if windows.GetLastError() == windows.ERROR_ALREADY_EXISTS {
		windows.CloseHandle(handle)
		return false, nil
	}
	return true, nil
}

// Activate 按窗口标题查找已运行实例，恢复并置前；新实例可能仍在创建窗口，短暂重试。
// @param title 主窗口标题
// @return 是否找到并激活已有窗口
func Activate(title string) bool {
	pointer, err := windows.UTF16PtrFromString(title)
	if err != nil {
		return false
	}
	for attempt := 0; attempt < 15; attempt++ {
		handle, _, _ := procFindWindowW.Call(0, uintptr(unsafe.Pointer(pointer)))
		if handle != 0 {
			procShowWindow.Call(handle, 9)
			procSetForegroundWindow.Call(handle)
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}
