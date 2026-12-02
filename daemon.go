package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows/registry"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/log"

	"OssManager/internal/config"
	"OssManager/internal/mount"
	"OssManager/internal/singleinstance"
	"OssManager/internal/vault"
)

// 后台挂载进程：独立于主窗口运行，轮询 mounts.txt 并维护盘符，
// 这样关闭主界面后挂载仍然可用。使用独立互斥体，可与主程序同时运行。
const mountDaemonMutex = "OssManagerMountDaemon"

func daemonLogf(format string, args ...interface{}) {
	_ = os.MkdirAll(config.DataDir(), 0o755)
	file, err := os.OpenFile(filepath.Join(config.DataDir(), "mount-daemon.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer file.Close()
	fmt.Fprintf(file, "%s %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
}

// runMountDaemon 是无界面后台挂载循环；主程序通过 mounts.txt 增删挂载记录。
func runMountDaemon() {
	acquired, err := singleinstance.Acquire(mountDaemonMutex)
	if err != nil || !acquired {
		return
	}
	rotateLog(filepath.Join(config.DataDir(), "mount-daemon.log"), 2<<20)
	settings := config.LoadSettings()
	// rclone 库日志落盘：盘符里的写入失败、目录读取错误只出现在库日志里，
	// 后台进程没有控制台，不落盘就无法排查挂载问题。级别用 INFO，避免逐个操作的调试日志撑爆磁盘。
	ctx := context.Background()
	rotateLog(filepath.Join(config.DataDir(), "mount-rclone.log"), 2<<20)
	log.Opt.File = filepath.Join(config.DataDir(), "mount-rclone.log")
	// 两层都要设置：fs.Debugf 入口按 fs.Config.LogLevel 过滤，slog handler 按 SetLevel 过滤。
	fs.GetConfig(ctx).LogLevel = fs.LogLevelInfo
	log.InitLogging()
	log.Handler.SetLevel(fs.LogLevelToSlog(fs.LogLevelInfo))
	// 外面再包一层过滤：缓存空闲统计、挂载时的一次性提示等已知无害的日志行不写入文件，
	// 免得每分钟刷屏把真正的读写错误淹没。
	fs.SetLogger(mount.QuietLogHandler(log.Handler))
	if err := vault.Init(config.DataDir()); err != nil {
		daemonLogf("vault init err=%v", err)
	}
	if vault.Unlocked() {
		if err := vault.EnsureConfigEncrypted(settings.RcloneConfig); err != nil {
			daemonLogf("encrypt config err=%v", err)
		}
	} else {
		daemonLogf("credentials locked: waiting for unlock in main window")
	}
	manager := mount.NewManager()
	lastAttempt := map[string]time.Time{}
	lastProblem := map[string]string{}
	idleSince := time.Now()
	daemonLogf("start conf=%s", settings.RcloneConfig)

	for {
		// 启用主密码时，后台进程通过主界面解锁后留下的会话文件获取配置密码。
		if !vault.Unlocked() {
			if vault.TrySession() {
				daemonLogf("credentials unlocked by session")
				if err := vault.EnsureConfigEncrypted(settings.RcloneConfig); err != nil {
					daemonLogf("encrypt config err=%v", err)
				}
			} else {
				time.Sleep(2 * time.Second)
				continue
			}
		}
		records := config.ReadMountRecords()
		desired := map[string]config.MountRecord{}
		for _, record := range records {
			if record.Detached {
				continue // 卸载保留的记忆盘符不自动挂载；盘符仍在管理列表时会因不在 desired 被卸载
			}
			desired[strings.ToUpper(record.Drive)] = record
		}
		// 记录被删除或换了连接时卸载；并行执行，单个慢卸载（句柄占用）不拖累其他盘符。
		var uwg sync.WaitGroup
		for drive, remote := range manager.List() {
			key := strings.ToUpper(drive)
			record, ok := desired[key]
			if ok && strings.EqualFold(config.NormalizeRemote(record.Remote), remote) {
				continue
			}
			uwg.Add(1)
			go func(drive, remote string) {
				defer uwg.Done()
				if err := manager.Unmount(drive); err != nil {
					daemonLogf("unmount %s err=%v", drive, err)
				} else {
					daemonLogf("unmount %s (%s)", drive, remote)
				}
			}(drive, remote)
		}
		uwg.Wait()
		// 挂载缺失的记录；失败后 30 秒重试，避免日志刷屏。
		// 多个盘并行挂载：单个远端（如外网 VPS）连接超时不拖累其他盘符（Manager.Mount 并发安全）。
		mounted := manager.List()
		var wg sync.WaitGroup
		var mu sync.Mutex // 保护 lastAttempt/lastProblem 两个 map
		for drive, record := range desired {
			if _, ok := mounted[drive]; ok {
				continue
			}
			if mount.DrivePresent(drive) {
				problem := "盘符被其他程序占用"
				mu.Lock()
				if lastProblem[drive] != problem {
					daemonLogf("skip %s %s: %s", record.Remote, drive, problem)
					lastProblem[drive] = problem
				}
				mu.Unlock()
				continue
			}
			mu.Lock()
			if last, ok := lastAttempt[drive]; ok && time.Since(last) < 30*time.Second {
				mu.Unlock()
				continue
			}
			lastAttempt[drive] = time.Now()
			mu.Unlock()
			wg.Add(1)
			go func(drive string, record config.MountRecord) {
				defer wg.Done()
				settings := config.LoadSettings()
				options := mountOptionsFor(settings, record.Remote)
				if record.VolumeName != "" {
					options.VolumeName = record.VolumeName
				} else {
					options.VolumeName = config.RemoteName(record.Remote)
				}
				if err := manager.Mount(ctx, settings.RcloneConfig, record.Remote, drive, options); err != nil {
					problem := err.Error()
					mu.Lock()
					if lastProblem[drive] != problem {
						daemonLogf("mount %s %s err=%v", record.Remote, drive, err)
						lastProblem[drive] = problem
					}
					mu.Unlock()
				} else {
					mu.Lock()
					delete(lastProblem, drive)
					mu.Unlock()
					daemonLogf("mount %s %s ok volume=%s network=%v", record.Remote, drive, options.VolumeName, options.NetworkMode)
				}
			}(drive, record)
		}
		// 等本轮并行挂载全部结束再写状态，避免状态跨轮竞态。
		wg.Wait()
		// 主界面里上传、删除、改名后会留下刷新请求：丢弃对应盘符的目录缓存，
		// 让资源管理器下次访问时读到最新的远端目录。
		for _, name := range mount.TakeRefreshRequests(config.DataDir()) {
			if count := manager.Refresh(name); count > 0 {
				daemonLogf("刷新目录缓存 %s（%d 个盘符）", name, count)
			}
		}
		// 把当前挂载结果写到状态文件，主界面据此展示失败原因。
		mounted = manager.List()
		statuses := make([]mount.Status, 0, len(desired))
		for drive, record := range desired {
			volume := record.VolumeName
			if volume == "" {
				volume = config.RemoteName(record.Remote)
			}
			if _, ok := mounted[drive]; ok {
				statuses = append(statuses, mount.NewStatus(drive, record.Remote, volume, "mounted", ""))
			} else if problem, ok := lastProblem[drive]; ok && problem != "" {
				statuses = append(statuses, mount.NewStatus(drive, record.Remote, volume, "error", problem))
			} else if mount.DrivePresent(drive) {
				statuses = append(statuses, mount.NewStatus(drive, record.Remote, volume, "error", "盘符被其他程序占用"))
			} else {
				statuses = append(statuses, mount.NewStatus(drive, record.Remote, volume, "pending", ""))
			}
		}
		mount.WriteStatus(statuses)
		// 没有挂载需求时退出，避免长期占着 exe；
		// 开机自启只影响是否随登录启动，后台进程本身不常驻。
		if len(desired) == 0 && len(manager.List()) == 0 {
			if time.Since(idleSince) > 60*time.Second {
				daemonLogf("exit idle")
				return
			}
		} else {
			idleSince = time.Now()
		}
		time.Sleep(2 * time.Second)
	}
}

// ensureMountDaemon 启动后台挂载进程；已有实例时新进程会因互斥体直接退出。
func ensureMountDaemon() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	command := exec.Command(exe, "--mount-daemon")
	command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return command.Start()
}

// syncAutoStart 在 HKCU\...\Run 写入或移除后台挂载服务，登录后无需打开主窗口。
func syncAutoStart(enabled bool) {
	key, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Run`, registry.SET_VALUE)
	if err != nil {
		logf("autostart open key err=%v", err)
		return
	}
	defer key.Close()
	if !enabled {
		_ = key.DeleteValue("OssManager")
		return
	}
	exe, err := os.Executable()
	if err != nil {
		logf("autostart exe err=%v", err)
		return
	}
	value := fmt.Sprintf("\"%s\" --mount-daemon", exe)
	if err := key.SetStringValue("OssManager", value); err != nil {
		logf("autostart set err=%v", err)
		return
	}
	logf("autostart set %s", value)
}

func waitForDrives(drives []string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		ready := true
		for _, drive := range drives {
			if !mount.DrivePresent(drive) {
				ready = false
				break
			}
		}
		if ready {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func waitForDrivesGone(drives []string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		gone := true
		for _, drive := range drives {
			if mount.DrivePresent(drive) {
				gone = false
				break
			}
		}
		if gone {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
}
