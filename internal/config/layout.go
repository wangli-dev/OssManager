package config

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 数据目录位于用户目录（%LOCALAPPDATA%\OssManager），exe 所在目录只保留程序本身；
// 旧便携版写在 exe 目录的数据在启动时迁移过来，并按用途归入 logs、data、cache 三个子目录。

// LogDir 返回日志目录（数据目录下的 logs），不存在时创建。
func LogDir() string {
	return ensureDir("logs")
}

// StateDir 返回运行时状态目录（数据目录下的 data），不存在时创建。
func StateDir() string {
	return ensureDir("data")
}

// CacheDir 返回运行时缓存目录（数据目录下的 cache），不存在时创建。
func CacheDir() string {
	return ensureDir("cache")
}

// ensureDir 返回数据目录下指定名称的子目录，不存在时创建；
// 创建失败时仍返回路径，由实际读写文件的操作报错。
// @param name 子目录名称
// @return 子目录的完整路径
func ensureDir(name string) string {
	dir := filepath.Join(DataDir(), name)
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

// legacyLogFiles 是旧版本直接写在数据目录根下的日志文件（含轮转出来的 .1）。
var legacyLogFiles = []string{
	"go.log", "go.log.1",
	"mount-daemon.log", "mount-daemon.log.1",
	"mount-rclone.log", "mount-rclone.log.1",
	"rclone-lib.log", "rclone-lib.log.1",
}

// legacyStateFiles 是旧版本直接写在数据目录根下的状态与记录文件。
var legacyStateFiles = []string{
	"downloads.json", "transfer-state.json", "mount-status.json",
	"mounts.txt", "window.json", "connection-order.txt",
	"rclone-mounts.txt", "mount-refresh.txt", "mount-refresh.claim",
	"export-config.tmp",
}

// legacyCacheDirs 是旧版本直接写在数据目录根下的缓存目录（挂载缓存单独处理）。
var legacyCacheDirs = []string{"preview", "drag-cache", "clipboard", "edit"}

// portableConfigFiles 是旧便携版放在 exe 同目录的配置与凭据文件，用于判断两侧数据哪边更新。
var portableConfigFiles = []string{"settings.json", "ossManage.conf", "vault.json", "vault.session"}

// portableRootFiles 是旧便携版需要整体迁入用户数据目录的根文件。
var portableRootFiles = []string{
	"settings.json", "ossManage.conf", "vault.json", "vault.session",
	"update.json", "update.exe", "update.cmd",
}

// MigrateLayout 把旧便携版放在 exe 同目录的数据迁入用户数据目录，并把旧版本散落在数据目录根的
// 日志、状态与缓存移入 logs、data、cache 子目录；在程序读写这些文件之前调用，可重复执行。
// 用户目录已有更新的配置时保留用户目录内容；目标文件已存在时保留较新的一方，来源文件在迁移后清理。
func MigrateLayout() {
	migrateExeDirToDataDir()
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

// migrateExeDirToDataDir 把旧便携版放在 exe 同目录的配置、日志、状态与缓存迁入用户数据目录。
// 用户目录已有更新的配置（例如用户已修改）时不做迁移，直接沿用用户目录的内容。
func migrateExeDirToDataDir() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	from := filepath.Dir(exe)
	base := DataDir()
	if samePath(from, base) {
		return
	}
	// 有配置文件说明整个目录是旧便携版数据目录；没有配置文件时只认散落的旧版已知文件，
	// 避免把 exe 所在目录里同名但无关的 data/logs/cache 等目录当成自己的数据迁走。
	hasConfig := hasPortableConfig(from)
	if !hasConfig && !hasLegacyPortableFiles(from) {
		return
	}
	if !shouldUsePortableData(from, base) {
		return
	}
	if hasConfig {
		for _, name := range portableRootFiles {
			moveFileOverwrite(filepath.Join(from, name), filepath.Join(base, name))
		}
		for _, name := range []string{"logs", "data", "cache"} {
			mergeDirNewer(filepath.Join(from, name), filepath.Join(base, name))
		}
	}
	for _, name := range legacyLogFiles {
		moveFileNewer(filepath.Join(from, name), filepath.Join(LogDir(), name))
	}
	for _, name := range legacyStateFiles {
		moveFileNewer(filepath.Join(from, name), filepath.Join(StateDir(), name))
	}
	for _, name := range legacyCacheDirs {
		mergeDirNewer(filepath.Join(from, name), filepath.Join(CacheDir(), name))
	}
	// 旧版挂载缓存 vfs、vfsMeta 直接并入 cache，之后不再依赖 exe 目录。
	mergeDirNewer(filepath.Join(from, "vfs"), filepath.Join(CacheDir(), "vfs"))
	mergeDirNewer(filepath.Join(from, "vfsMeta"), filepath.Join(CacheDir(), "vfsMeta"))
	if hasConfig {
		rewritePortablePaths(from, base)
		// 内容全部移走后空目录删除才会成功，非空时保留。
		for _, name := range []string{"logs", "data", "cache"} {
			_ = os.Remove(filepath.Join(from, name))
		}
	}
	for _, name := range []string{"vfs", "vfsMeta"} {
		_ = os.Remove(filepath.Join(from, name))
	}
}

// hasPortableConfig 判断 exe 目录是否存在旧便携版的配置文件。
// @param dir exe 所在目录
// @return 是否存在配置文件
func hasPortableConfig(dir string) bool {
	for _, name := range portableConfigFiles {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

// hasLegacyPortableFiles 判断 exe 目录是否存在更早版本散落在根目录的日志或状态文件。
// @param dir exe 所在目录
// @return 是否存在旧版散落文件
func hasLegacyPortableFiles(dir string) bool {
	for _, name := range legacyLogFiles {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && !info.IsDir() {
			return true
		}
	}
	for _, name := range legacyStateFiles {
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

// shouldUsePortableData 判断是否应以 exe 目录的数据为准迁移到用户数据目录。
// 用户目录没有配置时直接迁移；两侧都有配置时比较最近修改时间，用户目录更新的保留用户目录。
// @param from exe 所在目录
// @param base 用户数据目录
// @return 是否需要从 exe 目录迁移
func shouldUsePortableData(from, base string) bool {
	dst := newestPortableConfigTime(base)
	if dst.IsZero() {
		return true
	}
	src := newestPortableConfigTime(from)
	return !src.IsZero() && src.After(dst)
}

// newestPortableConfigTime 返回目录下最近修改的配置文件时间，没有配置时返回零值。
// @param dir 待检查目录
// @return 最近修改时间
func newestPortableConfigTime(dir string) time.Time {
	var newest time.Time
	for _, name := range portableConfigFiles {
		info, err := os.Stat(filepath.Join(dir, name))
		if err == nil && !info.IsDir() && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	return newest
}

// moveFileOverwrite 把文件移到目标路径，目标已存在时覆盖；跨盘或移动失败时流式复制后删除。
// @param from 旧路径
// @param to 新路径
func moveFileOverwrite(from, to string) {
	info, err := os.Stat(from)
	if err != nil || info.IsDir() {
		return
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return
	}
	if os.Rename(from, to) == nil {
		return
	}
	if copyFile(from, to, info.Mode().Perm()) != nil {
		return
	}
	_ = os.Remove(from)
}

// copyFile 流式复制文件，避免大缓存文件一次性读入内存。
// @param from 来源路径
// @param to 目标路径
// @param mode 文件权限
// @return 复制失败时的错误
func copyFile(from, to string, mode os.FileMode) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = os.Remove(to)
		return err
	}
	return dst.Close()
}

// moveFileNewer 按修改时间迁移文件：目标较新时保留目标并丢弃来源，否则覆盖目标。
// @param from 来源路径
// @param to 目标路径
func moveFileNewer(from, to string) {
	srcInfo, err := os.Stat(from)
	if err != nil || srcInfo.IsDir() {
		return
	}
	if dstInfo, err := os.Stat(to); err == nil && !srcInfo.ModTime().After(dstInfo.ModTime()) {
		_ = os.Remove(from)
		return
	}
	moveFileOverwrite(from, to)
}

// mergeDirNewer 把来源目录的内容合并到目标目录，文件按修改时间较新者为准，并清理空的来源目录。
// @param from 来源目录
// @param to 目标目录
func mergeDirNewer(from, to string) {
	info, err := os.Stat(from)
	if err != nil || !info.IsDir() {
		return
	}
	entries, err := os.ReadDir(from)
	if err != nil {
		return
	}
	_ = os.MkdirAll(to, 0o755)
	for _, entry := range entries {
		src := filepath.Join(from, entry.Name())
		dst := filepath.Join(to, entry.Name())
		if entry.IsDir() {
			mergeDirNewer(src, dst)
		} else {
			moveFileNewer(src, dst)
		}
	}
	_ = os.Remove(from)
}

// rewritePortablePaths 修正旧便携版设置里仍指向 exe 目录的默认路径；
// 用户在设置里改到其它位置的连接配置与缓存目录保持不变。
// @param oldDir 旧便携版 exe 所在目录
// @param newBase 用户数据目录
func rewritePortablePaths(oldDir, newBase string) {
	settingsPath := filepath.Join(newBase, "settings.json")
	if data, err := os.ReadFile(settingsPath); err == nil {
		var fields map[string]json.RawMessage
		if json.Unmarshal(data, &fields) == nil {
			changed := false
			if raw, ok := fields["rcloneConfig"]; ok {
				var value string
				if json.Unmarshal(raw, &value) == nil {
					if target, ok := portableConfigTarget(value, oldDir, newBase); ok {
						fields["rcloneConfig"] = jsonString(target)
						changed = true
					}
				}
			}
			if raw, ok := fields["cacheDirectory"]; ok {
				var value string
				if json.Unmarshal(raw, &value) == nil {
					if samePath(value, oldDir) || samePath(value, filepath.Join(oldDir, "cache")) {
						fields["cacheDirectory"] = jsonString(CacheDir())
						changed = true
					}
				}
			}
			if changed {
				if out, err := json.MarshalIndent(fields, "", "  "); err == nil {
					writeFileAtomic(settingsPath, out, 0o600)
				}
			}
		}
	}
	updatePath := filepath.Join(newBase, "update.json")
	if data, err := os.ReadFile(updatePath); err == nil {
		var fields map[string]json.RawMessage
		if json.Unmarshal(data, &fields) == nil {
			if raw, ok := fields["path"]; ok {
				var value string
				if json.Unmarshal(raw, &value) == nil && samePath(value, filepath.Join(oldDir, "update.exe")) {
					fields["path"] = jsonString(filepath.Join(newBase, "update.exe"))
					if out, err := json.MarshalIndent(fields, "", "  "); err == nil {
						_ = os.WriteFile(updatePath, out, 0o644)
					}
				}
			}
		}
	}
}

// portableConfigTarget 返回旧便携版连接配置迁移后的新路径；自定义到其它位置的路径返回 false。
// @param value 设置中保存的连接配置路径
// @param oldDir 旧便携版 exe 所在目录
// @param newBase 用户数据目录
// @return 新路径及是否需要改写
func portableConfigTarget(value, oldDir, newBase string) (string, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", false
	}
	oldOss := filepath.Join(oldDir, "ossManage.conf")
	oldRclone := filepath.Join(oldDir, "rclone.conf")
	if !samePath(value, oldOss) && !samePath(value, oldRclone) {
		return "", false
	}
	target := filepath.Join(newBase, "ossManage.conf")
	// 旧 rclone.conf 也一并迁移为 ossManage.conf，避免路径改写后文件丢失。
	if samePath(value, oldRclone) {
		if _, err := os.Stat(target); os.IsNotExist(err) {
			moveFileOverwrite(value, target)
		}
	}
	return target, true
}

// jsonString 把字符串编码为 JSON 原始值，供改写设置字段使用。
// @param value 字符串值
// @return JSON 编码后的原始值
func jsonString(value string) json.RawMessage {
	data, _ := json.Marshal(value)
	return data
}

// writeFileAtomic 先写临时文件再改名，避免写设置文件时中断造成损坏。
// @param path 目标文件路径
// @param data 文件内容
// @param mode 文件权限
func writeFileAtomic(path string, data []byte, mode os.FileMode) {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
	}
}

// migrateMountCache 把旧版本放在数据目录根的挂载缓存（vfs、vfsMeta）整体移到 cache 下，
// 只有两个目录都完整移动后才把设置切到新目录；移动失败时保持旧设置，下次启动重试，
// 避免未上传的缓存文件被留在旧目录里。
// @param base 数据目录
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
