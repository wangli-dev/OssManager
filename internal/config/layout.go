package config

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 旧版本把日志、状态与缓存直接写在程序目录下，文件多且难分辨；
// 新版本按用途归入 logs、data、cache 三个子目录，程序目录只保留 exe 与配置文件。

// LogDir 返回日志目录（程序目录下的 logs），不存在时创建。
func LogDir() string {
	return ensureDir("logs")
}

// StateDir 返回运行时状态目录（程序目录下的 data），不存在时创建。
func StateDir() string {
	return ensureDir("data")
}

// CacheDir 返回运行时缓存目录（程序目录下的 cache），不存在时创建。
func CacheDir() string {
	return ensureDir("cache")
}

// ensureDir 返回程序目录下指定名称的子目录，不存在时创建；
// 创建失败时仍返回路径，由实际读写文件的操作报错。
// @param name 子目录名称
// @return 子目录的完整路径
func ensureDir(name string) string {
	dir := filepath.Join(DataDir(), name)
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

// legacyLogFiles 是旧版本直接写在程序目录下的日志文件（含轮转出来的 .1）。
var legacyLogFiles = []string{
	"go.log", "go.log.1",
	"mount-daemon.log", "mount-daemon.log.1",
	"mount-rclone.log", "mount-rclone.log.1",
	"rclone-lib.log", "rclone-lib.log.1",
}

// legacyStateFiles 是旧版本直接写在程序目录下的状态与记录文件。
var legacyStateFiles = []string{
	"downloads.json", "transfer-state.json", "mount-status.json",
	"mounts.txt", "window.json", "connection-order.txt",
	"rclone-mounts.txt", "mount-refresh.txt", "mount-refresh.claim",
	"export-config.tmp",
}

// legacyCacheDirs 是旧版本直接写在程序目录下的缓存目录（挂载缓存单独处理）。
var legacyCacheDirs = []string{"preview", "drag-cache", "clipboard", "edit"}

// MigrateLayout 把旧版本散落在程序目录的日志、状态与缓存移入 logs、data、cache 子目录，
// 在程序读写这些文件之前调用，可重复执行。目标文件已存在时保留目标并删除旧文件；
// 文件被占用导致移动失败时跳过，下次启动再试，程序照常使用新目录。
func MigrateLayout() {
	base := DataDir()
	for _, name := range legacyLogFiles {
		moveFile(filepath.Join(base, name), filepath.Join(LogDir(), name))
	}
	for _, name := range legacyStateFiles {
		moveFile(filepath.Join(base, name), filepath.Join(StateDir(), name))
	}
	for _, name := range legacyCacheDirs {
		moveDir(filepath.Join(base, name), filepath.Join(CacheDir(), name))
	}
	migrateMountCache(base)
	removeOldLogs(LogDir())
	removeOldFiles(filepath.Join(CacheDir(), "preview"))
}

// migrateMountCache 把旧版本放在程序目录的挂载缓存（vfs、vfsMeta）整体移到 cache 下，
// 只有两个目录都完整移动后才把设置切到新目录；移动失败时保持旧设置，下次启动重试，
// 避免未上传的缓存文件被留在旧目录里。
// @param base 程序目录
func migrateMountCache(base string) {
	settings := LoadSettings()
	if !samePath(settings.CacheDirectory, base) {
		return
	}
	fromVFS := filepath.Join(base, "vfs")
	fromMeta := filepath.Join(base, "vfsMeta")
	toVFS := filepath.Join(CacheDir(), "vfs")
	toMeta := filepath.Join(CacheDir(), "vfsMeta")
	if !moveDirChecked(fromVFS, toVFS) {
		return
	}
	if !moveDirChecked(fromMeta, toMeta) {
		// vfsMeta 没移走时把 vfs 移回，保证两个目录仍在同一处。
		_ = os.Rename(toVFS, fromVFS)
		return
	}
	settings.CacheDirectory = CacheDir()
	_ = SaveSettings(settings)
}

// moveFile 把文件移到目标路径，目标已存在时保留目标并删除旧文件；
// 移动失败（被占用或跨卷）时改为复制后删除，复制也失败则放弃，下次启动再试。
// @param from 旧路径
// @param to 新路径
func moveFile(from, to string) {
	info, err := os.Stat(from)
	if err != nil || info.IsDir() {
		return
	}
	if _, err := os.Stat(to); err == nil {
		_ = os.Remove(from)
		return
	}
	if os.Rename(from, to) == nil {
		return
	}
	data, err := os.ReadFile(from)
	if err != nil || os.WriteFile(to, data, info.Mode().Perm()) != nil {
		return
	}
	_ = os.Remove(from)
}

// moveDir 把旧目录整体移到目标位置；目标已存在或整体移动失败时合并其中的文件。
// @param from 旧目录
// @param to 新目录
func moveDir(from, to string) {
	if info, err := os.Stat(from); err != nil || !info.IsDir() {
		return
	}
	if _, err := os.Stat(to); err == nil {
		mergeDir(from, to)
		return
	}
	if os.Rename(from, to) == nil {
		return
	}
	mergeDir(from, to)
}

// moveDirChecked 尝试整体移动目录，返回是否可以继续把设置切到新目录。
// 旧目录不存在或目标已存在时视为完成；整体移动失败返回 false，由调用方保持旧设置。
// @param from 旧目录
// @param to 新目录
// @return 新目录是否可以用来替代旧目录
func moveDirChecked(from, to string) bool {
	if info, err := os.Stat(from); err != nil || !info.IsDir() {
		return true
	}
	if _, err := os.Stat(to); err == nil {
		return true
	}
	return os.Rename(from, to) == nil
}

// mergeDir 把旧目录里的内容逐项移到新目录，同名文件保留已有目标。
// @param from 旧目录
// @param to 新目录
func mergeDir(from, to string) {
	entries, err := os.ReadDir(from)
	if err != nil {
		return
	}
	_ = os.MkdirAll(to, 0o755)
	for _, entry := range entries {
		src := filepath.Join(from, entry.Name())
		dst := filepath.Join(to, entry.Name())
		if entry.IsDir() {
			moveDir(src, dst)
		} else {
			moveFile(src, dst)
		}
	}
	// 只有内容全部移走后目录才会变空，非空时删除失败正好保留。
	_ = os.Remove(from)
}

// samePath 比较两个路径是否指向同一目录，忽略大小写与结尾分隔符。
// @param a 第一个路径
// @param b 第二个路径
// @return 两个路径是否相同
func samePath(a, b string) bool {
	clean := func(value string) string {
		return strings.TrimRight(strings.ToLower(filepath.Clean(value)), `\/`)
	}
	return clean(a) == clean(b)
}

// removeOldLogs 删除 logs 目录里超过保留期的轮转日志（.log.1），当前日志不动。
// @param dir 日志目录
func removeOldLogs(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	deadline := time.Now().Add(-7 * 24 * time.Hour)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".log.1") {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(deadline) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, entry.Name()))
	}
}

// removeOldFiles 删除目录里超过 7 天的普通文件（主要是预览缓存），
// 正在被程序使用的文件删除失败时跳过，不影响预览。
// @param dir 缓存目录
func removeOldFiles(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	deadline := time.Now().Add(-7 * 24 * time.Hour)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(deadline) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, entry.Name()))
	}
}
