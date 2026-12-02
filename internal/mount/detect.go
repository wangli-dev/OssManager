package mount

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// External 描述一条由独立 rclone.exe 进程挂载的盘符。
type External struct {
	Drive  string
	Remote string
	Volume string
	PID    int
}

// hiddenWindow 让子进程不弹出控制台窗口。
func hiddenWindow() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}

// DetectExternal 通过 rclone.exe 进程命令行识别本程序之外的挂载。
// 直接枚举进程读取命令行，不启动 PowerShell，毫秒级完成；没查到或查询失败时返回空列表，不视为错误。
func DetectExternal() []External {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snapshot)
	var entries []External
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err := windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if !strings.EqualFold(windows.UTF16ToString(entry.ExeFile[:]), "rclone.exe") {
			continue
		}
		remote, drive, volume, ok := parseMountCommand(processCommandLine(entry.ProcessID))
		if !ok {
			continue
		}
		entries = append(entries, External{Drive: drive, Remote: remote, Volume: volume, PID: int(entry.ProcessID)})
	}
	return entries
}

// unicodeString 对应 Windows 的 UNICODE_STRING；查询进程命令行时，系统在它后面紧跟着写入字符串本体。
type unicodeString struct {
	Length        uint16
	MaximumLength uint16
	Buffer        uintptr
}

// processCommandLine 返回进程的命令行；进程已退出、无权读取或系统不支持该查询时返回空。
func processCommandLine(pid uint32) string {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(handle)
	// 命令行最长 32767 个字符，一次分配足够，不必按返回长度再查一次。
	const header = int(unsafe.Sizeof(unicodeString{})) / 2
	buffer := make([]uint16, 32768+header)
	var returned uint32
	if err := windows.NtQueryInformationProcess(handle, windows.ProcessCommandLineInformation,
		unsafe.Pointer(&buffer[0]), uint32(len(buffer))*2, &returned); err != nil {
		return ""
	}
	text := (*unicodeString)(unsafe.Pointer(&buffer[0]))
	length := int(text.Length) / 2
	if length == 0 || length > len(buffer)-header {
		return ""
	}
	return windows.UTF16ToString(buffer[header : header+length])
}

// splitArgs 按空格切分命令行，双引号内的空格保留。
func splitArgs(line string) []string {
	var result []string
	var current strings.Builder
	inQuote := false
	for _, char := range line {
		switch {
		case char == '"':
			inQuote = !inQuote
		case char == ' ' && !inQuote:
			if current.Len() > 0 {
				result = append(result, current.String())
				current.Reset()
			}
		default:
			current.WriteRune(char)
		}
	}
	if current.Len() > 0 {
		result = append(result, current.String())
	}
	return result
}

// parseMountCommand 从 rclone mount 命令行解析 remote、盘符与卷标。
func parseMountCommand(line string) (remote, drive, volume string, ok bool) {
	args := splitArgs(line)
	mountIndex := -1
	for index, arg := range args {
		if arg == "mount" {
			mountIndex = index
			break
		}
	}
	if mountIndex < 0 || mountIndex+2 >= len(args) {
		return "", "", "", false
	}
	source := args[mountIndex+1]
	target := args[mountIndex+2]
	colon := strings.Index(source, ":")
	if colon <= 0 || len(target) != 2 || target[1] != ':' {
		return "", "", "", false
	}
	remote = source[:colon]
	drive = strings.ToUpper(target)
	for index, arg := range args {
		if strings.HasPrefix(arg, "--volname=") {
			volume = strings.TrimPrefix(arg, "--volname=")
		} else if arg == "--volname" && index+1 < len(args) {
			volume = args[index+1]
		}
	}
	if volume == "" {
		volume = remote
	}
	return remote, drive, volume, true
}

// StopExternal 结束挂载指定盘符的 rclone.exe 进程。
func StopExternal(drive string) error {
	for _, entry := range DetectExternal() {
		if !strings.EqualFold(entry.Drive, drive) {
			continue
		}
		command := exec.Command("taskkill", "/PID", strconv.Itoa(entry.PID), "/T", "/F")
		command.SysProcAttr = hiddenWindow()
		if output, err := command.CombinedOutput(); err != nil {
			return fmt.Errorf("结束 rclone 进程失败：%v %s", err, strings.TrimSpace(string(output)))
		}
		return nil
	}
	return errors.New("没有找到挂载该盘符的 rclone 进程")
}

// FindExternalByRemote 返回指定连接对应的外部挂载。
func FindExternalByRemote(remote string) (External, bool) {
	target := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(remote)), ":")
	for _, entry := range CachedExternal() {
		if strings.TrimSuffix(strings.ToLower(entry.Remote), ":") == target {
			return entry, true
		}
	}
	return External{}, false
}

// DrivePresent 判断盘符当前是否可访问，超时按不可用处理，避免断开的网络盘卡住界面。
func DrivePresent(drive string) bool {
	done := make(chan bool, 1)
	go func() {
		_, err := os.Stat(drive + `\`)
		done <- err == nil
	}()
	select {
	case value := <-done:
		return value
	case <-time.After(3 * time.Second):
		return false
	}
}

// WaitDriveGone 等待盘符释放，最多等待 timeout。
func WaitDriveGone(drive string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !DrivePresent(drive) {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

var (
	externalMu    sync.Mutex
	externalCache []External
	externalAt    time.Time
)

// CachedExternal 返回缓存的进程外挂载，20 秒内重复刷新界面不再重新枚举进程。
func CachedExternal() []External {
	externalMu.Lock()
	defer externalMu.Unlock()
	if externalCache != nil && time.Since(externalAt) < 20*time.Second {
		return externalCache
	}
	externalCache = DetectExternal()
	externalAt = time.Now()
	return externalCache
}

// InvalidateExternal 清空缓存，在挂载或卸载后调用。
func InvalidateExternal() {
	externalMu.Lock()
	defer externalMu.Unlock()
	externalCache = nil
	externalAt = time.Time{}
}
