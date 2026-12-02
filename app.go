package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	goruntime "runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/log"
	"github.com/wailsapp/wails/v2/pkg/runtime"

	"OssManager/internal/bundle"
	"OssManager/internal/clipboard"
	"OssManager/internal/config"
	"OssManager/internal/connjson"
	"OssManager/internal/download"
	"OssManager/internal/filemanager"
	"OssManager/internal/local"
	"OssManager/internal/mount"
	"OssManager/internal/notify"
	"OssManager/internal/policy"
	"OssManager/internal/rclonefs"
	"OssManager/internal/remote"
	"OssManager/internal/s3ops"
	"OssManager/internal/shelldrag"
	"OssManager/internal/transfer"
	"OssManager/internal/vault"
)

const appVersion = "1.6.1"

func logf(format string, args ...interface{}) {
	_ = os.MkdirAll(config.DataDir(), 0o755)
	f, err := os.OpenFile(filepath.Join(config.DataDir(), "go.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, args...))
}

// rotateLog 在日志超过上限时改名为 .1，避免长期运行无限增长。
func rotateLog(path string, limit int64) {
	info, err := os.Stat(path)
	if err != nil || info.Size() < limit {
		return
	}
	_ = os.Remove(path + ".1")
	_ = os.Rename(path, path+".1")
}

// tightenFileACL 把文件 ACL 收紧为仅当前用户与 SYSTEM 完全控制（去掉继承的 Everyone/Users），
// 用于保护 ossManage.conf 等含明文密钥的配置；失败仅记日志，不阻断主流程。幂等，可重复执行。
func tightenFileACL(path string) {
	if path == "" || goruntime.GOOS != "windows" {
		return
	}
	user := os.Getenv("USERDOMAIN") + "\\" + os.Getenv("USERNAME")
	if user == "\\" {
		return
	}
	// /inheritance:r 去掉继承权限，/grant:r 只授当前用户与 SYSTEM（*S-1-5-18 用 SID 避免本地化名称问题）。
	out, err := exec.Command("icacls", path, "/inheritance:r", "/grant:r", user+":F", "*S-1-5-18:F").CombinedOutput()
	if err != nil {
		logf("tighten ACL %s err=%v out=%s", path, err, strings.TrimSpace(string(out)))
	}
}

// App 是 Wails 暴露给前端的后端。
type App struct {
	ctx      context.Context
	settings config.Settings

	retryMu    sync.Mutex
	retryCount map[string]int
}

// NewApp 创建应用实例。
func NewApp() *App {
	return &App{retryCount: map[string]int{}}
}

// startup 由 Wails 在启动时调用。
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	a.settings = config.LoadSettings()
	// 凭据默认加密保存；未启用主密码时由 DPAPI 自动解锁。
	if err := vault.Init(config.DataDir()); err != nil {
		logf("vault init err=%v", err)
	}
	if vault.Unlocked() {
		if err := vault.EnsureConfigEncrypted(a.settings.RcloneConfig); err != nil {
			logf("vault encrypt config err=%v", err)
		}
	}
	transfer.SetConcurrency(a.settings.MaxConcurrentTransfers)
	if err := transfer.LoadState(filepath.Join(config.DataDir(), "transfer-state.json")); err != nil {
		logf("load transfer state err=%v", err)
	}
	a.setupTransferHook()
	// 日志轮转：调试日志长期运行会累积到十几 MB，启动时超限就改名为 .1。
	rotateLog(filepath.Join(config.DataDir(), "go.log"), 2<<20)
	rotateLog(filepath.Join(config.DataDir(), "rclone-lib.log"), 5<<20)
	// rclone 库运行日志落盘：挂载会话断线、目录列表失败等错误此前静默丢失，无法排查。
	log.Opt.File = filepath.Join(config.DataDir(), "rclone-lib.log")
	// 两层都要设置：fs.Debugf 入口按 fs.Config.LogLevel 过滤，slog handler 按 SetLevel 过滤。
	// 默认 INFO；设置页打开「调试日志」才是 Debug（重启后生效），避免日志快速增长。
	level := fs.LogLevelInfo
	if a.settings.DebugLog {
		level = fs.LogLevelDebug
	}
	fs.GetConfig(ctx).LogLevel = level
	log.InitLogging()
	log.Handler.SetLevel(fs.LogLevelToSlog(level))
	// 保持开机自启项与设置一致（exe 移动后会更新路径）。
	syncAutoStart(a.settings.AutoStart)
	// 连接配置内含各连接明文 AK/SK，收紧为仅当前用户与 SYSTEM 可读，防同机其他账户窥探。
	go tightenFileACL(a.settings.RcloneConfig)
	go a.restoreMounts()
	go a.autoCheckUpdate()
}

func (a *App) mountOptions(remote string) mount.Options {
	return mountOptionsFor(a.settings, remote)
}

// setupTransferHook 在任务结束时写入传输记录、发送系统通知并触发自动重试。
func (a *App) setupTransferHook() {
	transfer.SetFinishHook(func(task transfer.Task) {
		if task.Status == "done" {
			download.AddTask(task.Kind, task.Source, task.Target, task.Total, task.Status, "")
			// 上传与远程复制改变了远端目录，让对应盘符丢弃旧的目录列表。
			if task.Direction != "down" {
				requestMountRefresh(task.Target)
			}
			key := task.Kind + "|" + task.Source + "|" + task.Target
			a.retryMu.Lock()
			delete(a.retryCount, key)
			a.retryMu.Unlock()
		}
		if a.ctx != nil {
			runtime.EventsEmit(a.ctx, "transfer-finished", task)
		}
		if a.settings.Notifications {
			switch task.Status {
			case "error":
				notify.Show("传输失败", task.Name+"\n"+task.Error)
			case "done":
				// 极短任务不弹通知，避免批量小文件刷屏。
				if task.Elapsed > 1500 {
					notify.Show("传输完成", task.Name+"\n"+task.Kind)
				}
			}
		}
		if task.Status == "error" && a.settings.TransferRetries > 0 {
			a.maybeAutoRetry(task)
		}
	})
}

// mountOptionsFor 根据设置生成挂载参数，主程序与后台挂载进程共用。
func mountOptionsFor(settings config.Settings, remote string) mount.Options {
	// ServerModtimeRemotes 中的连接使用服务器修改时间，避免浏览目录时逐个请求对象元数据。
	useServerModtime := false
	// 连接名取冒号前部分，路径型 remote（host:/）也要能匹配设置里的名单。
	name := config.RemoteName(remote)
	for _, item := range settings.ServerModtimeRemotes {
		if strings.EqualFold(strings.TrimSpace(item), name) {
			useServerModtime = true
			break
		}
	}
	return mount.Options{
		CacheDirectory:   settings.CacheDirectory,
		DirCacheTime:     settings.DirCacheTime,
		VfsCacheMaxSize:  settings.VfsCacheMaxSize,
		VfsCacheMaxAge:   settings.VfsCacheMaxAge,
		BufferSize:       settings.BufferSize,
		UseServerModtime: useServerModtime,
		CacheMode:        settings.MountCacheMode,
		NetworkMode:      settings.MountNetworkMode,
	}
}

// requestMountRefresh 通知后台挂载进程丢弃连接的目录缓存。
// 挂载的目录缓存默认保留 12 小时，界面里上传、删除、改名后盘符里仍是旧列表，
// 用户会以为操作没有生效；这里让盘符在下一次访问时重新读取远端目录。
// remotePath 可以是连接名或带路径的远程路径，没有对应挂载时后台进程不做任何事。
func requestMountRefresh(remotePath string) {
	if strings.TrimSpace(config.RemoteName(remotePath)) == "" {
		return
	}
	if err := mount.RequestRefresh(config.DataDir(), remotePath); err != nil {
		logf("请求刷新挂载目录缓存失败 remote=%s err=%v", config.RemoteName(remotePath), err)
	}
}

func (a *App) restoreMounts() {
	records := config.ReadMountRecords()
	if len(records) == 0 {
		return
	}
	if err := ensureMountDaemon(); err != nil {
		logf("start mount daemon err=%v", err)
		return
	}
	drives := make([]string, 0, len(records))
	for _, record := range records {
		if record.Detached {
			continue // 卸载保留的记忆盘符不参与启动恢复
		}
		drives = append(drives, record.Drive)
	}
	if waitForDrives(drives, 30*time.Second) {
		logf("mount daemon ready drives=%v", drives)
	} else {
		logf("mount daemon timeout drives=%v", drives)
	}
	runtime.EventsEmit(a.ctx, "mounts-changed")
}

func (a *App) addMountRecord(remote, drive, volumeName string) {
	remote = config.NormalizeRemote(remote)
	if volumeName == "" {
		volumeName = a.volumeLabel(remote)
	}
	records := config.ReadMountRecords()
	for i, record := range records {
		if !strings.EqualFold(config.NormalizeRemote(record.Remote), remote) {
			continue
		}
		// 同一挂载路径已存在（含卸载保留的记忆）：覆盖盘符并清除 detached 标记，让 daemon 恢复接管。
		records[i] = config.MountRecord{Remote: remote, Drive: drive, VolumeName: volumeName}
		_ = config.WriteMountRecords(records)
		return
	}
	records = append(records, config.MountRecord{Remote: remote, Drive: drive, VolumeName: volumeName})
	_ = config.WriteMountRecords(records)
}

// volumeLabel 返回挂载卷标：优先连接显示名（description），其次连接名。
func (a *App) volumeLabel(remote string) string {
	name := config.RemoteName(remote)
	if label := a.connectionDisplayNames()[strings.ToLower(name)]; label != "" {
		return label
	}
	return name
}

// connectionDisplayNames 返回小写连接名到显示名的映射。
func (a *App) connectionDisplayNames() map[string]string {
	result := map[string]string{}
	connections, err := config.ListConnections(a.settings.RcloneConfig)
	if err != nil {
		return result
	}
	for _, item := range connections {
		if item.DisplayName != "" && item.DisplayName != item.Name {
			result[strings.ToLower(item.Name)] = item.DisplayName
		}
	}
	return result
}

func (a *App) removeMountRecordByDrive(drive string) {
	var kept []config.MountRecord
	for _, record := range config.ReadMountRecords() {
		if !strings.EqualFold(record.Drive, drive) {
			kept = append(kept, record)
		}
	}
	_ = config.WriteMountRecords(kept)
}

// GetSettings 返回当前设置。
func (a *App) GetSettings() config.Settings {
	return a.settings
}

// GetVaultStatus 返回凭据加密与解锁状态，界面据此决定是否弹出主密码输入框。
func (a *App) GetVaultStatus() vault.Status {
	return vault.CurrentStatus()
}

// UnlockCredentials 使用主密码解锁连接配置，并交给后台挂载进程。
func (a *App) UnlockCredentials(masterPassword string) error {
	if err := vault.Unlock(masterPassword); err != nil {
		return err
	}
	if err := vault.EnsureConfigEncrypted(a.settings.RcloneConfig); err != nil {
		return err
	}
	if err := vault.SaveSession(); err != nil {
		logf("vault save session err=%v", err)
	}
	go a.restoreMounts()
	runtime.EventsEmit(a.ctx, "vault-unlocked")
	return nil
}

// LockCredentials 立即锁定界面凭据；后台挂载会话不受影响。
func (a *App) LockCredentials() error {
	if err := vault.Lock(); err != nil {
		return err
	}
	runtime.EventsEmit(a.ctx, "vault-locked")
	return nil
}

// EnableMasterPassword 开启主密码保护；默认关闭，调用方需再次输入确认。
func (a *App) EnableMasterPassword(masterPassword string) error {
	if err := vault.EnablePassword(masterPassword); err != nil {
		return err
	}
	runtime.EventsEmit(a.ctx, "vault-changed")
	return nil
}

// DisableMasterPassword 关闭主密码保护，需要当前主密码确认。
func (a *App) DisableMasterPassword(masterPassword string) error {
	if err := vault.DisablePassword(masterPassword); err != nil {
		return err
	}
	runtime.EventsEmit(a.ctx, "vault-changed")
	return nil
}

// ChangeMasterPassword 修改主密码，需要旧密码与新密码。
func (a *App) ChangeMasterPassword(oldPassword, newPassword string) error {
	if err := vault.ChangePassword(oldPassword, newPassword); err != nil {
		return err
	}
	runtime.EventsEmit(a.ctx, "vault-changed")
	return nil
}

// shutdown 在退出时清理会话文件，避免主密码解锁状态被后台进程长期沿用。
func (a *App) shutdown(ctx context.Context) {
	vault.ClearSession()
}

// SaveSettings 保存设置并立即生效。
func (a *App) SaveSettings(value config.Settings) error {
	if err := config.SaveSettings(value); err != nil {
		return err
	}
	a.settings = value
	transfer.SetConcurrency(value.MaxConcurrentTransfers)
	syncAutoStart(value.AutoStart)
	if vault.Unlocked() {
		if err := vault.EnsureConfigEncrypted(value.RcloneConfig); err != nil {
			logf("save settings encrypt config err=%v", err)
		}
	}
	return nil
}

// SaveWindowSize 记录主窗口当前尺寸，下次启动时窗口直接按该尺寸创建。
func (a *App) SaveWindowSize(width, height int) error {
	return config.SaveWindowSize(width, height)
}

// ListConnections 读取 rclone.conf 中的连接，并按保存的顺序排列。
func (a *App) ListConnections() ([]config.Connection, error) {
	connections, err := config.ListConnections(a.settings.RcloneConfig)
	if err != nil {
		return nil, err
	}
	return config.ApplyOrder(connections, config.ReadOrder()), nil
}

// ConnectionConfigText 返回连接配置文本；name 为空时返回整个配置文件。
// includeSecrets 为 false 时对密钥/密码做掩码；为 true 时原样返回（用于复制含密钥配置）。
func (a *App) ConnectionConfigText(name string, includeSecrets bool) (string, error) {
	data, err := vault.ReadFile(a.settings.RcloneConfig)
	if err != nil {
		return "", err
	}
	text := string(data)
	name = strings.TrimSpace(name)
	if name != "" {
		text, err = configSectionText(text, name)
		if err != nil {
			return "", err
		}
	}
	if !includeSecrets {
		text = maskConfigSecrets(text)
	}
	return strings.TrimSpace(text) + "\n", nil
}

func configSectionText(text, name string) (string, error) {
	lines := strings.Split(text, "\n")
	start := -1
	for index, line := range lines {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			section := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			if start >= 0 {
				return strings.Join(lines[start:index], "\n"), nil
			}
			if strings.EqualFold(section, name) {
				start = index
			}
		}
	}
	if start < 0 {
		return "", fmt.Errorf("未找到连接 %s", name)
	}
	return strings.Join(lines[start:], "\n"), nil
}

func maskConfigSecrets(text string) string {
	var builder strings.Builder
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if index := strings.Index(trimmed, "="); index > 0 {
			key := strings.ToLower(strings.TrimSpace(trimmed[:index]))
			if strings.Contains(key, "secret") || strings.Contains(key, "pass") || strings.Contains(key, "token") {
				line = line[:strings.Index(line, "=")+1] + " ***"
			}
		}
		builder.WriteString(line + "\n")
	}
	return strings.TrimRight(builder.String(), "\n")
}

// GetConnection 返回编辑与查看所需的连接字段；解锁后密钥以明文返回。
func (a *App) GetConnection(name string) (remote.Definition, error) {
	if !vault.Unlocked() {
		return remote.Definition{}, vault.ErrLocked
	}
	options := config.RemoteOptions(a.settings.RcloneConfig, name)
	def := remote.Definition{
		Name:         name,
		DisplayName:  options["description"],
		Endpoint:     firstOption(options, "endpoint", "url", "auth", "host"),
		Region:       options["region"],
		Account:      firstOption(options, "access_key_id", "user", "account"),
		Secret:       firstOption(options, "secret_access_key", "pass", "key"),
		Provider:     options["provider"],
		KeyFile:      options["key_file"],
		KeyUseAgent:  options["key_use_agent"] == "true",
		UseTLS:       options["tls"] == "true" || options["explicit_tls"] == "true",
		PathStyle:    options["force_path_style"] == "true",
		SessionToken: options["session_token"],
		Tenant:       options["tenant"],
	}
	kind := options["type"]
	provider := options["provider"]
	switch {
	case kind == "s3" && strings.EqualFold(provider, "minio"):
		def.Type = "minio"
	case kind == "s3" && strings.EqualFold(provider, "alibaba"):
		def.Type = "alibaba"
	case kind == "s3":
		def.Type = "s3"
	default:
		def.Type = kind
	}
	return def, nil
}

func firstOption(values map[string]string, keys ...string) string {
	for _, key := range keys {
		if value := values[key]; value != "" {
			return value
		}
	}
	return ""
}

// List 列出 remote:path 下的对象。
func (a *App) List(remote string) ([]rclonefs.Entry, error) {
	return rclonefs.List(a.ctx, a.settings.RcloneConfig, remote)
}

// ListPage 是一次分页列举结果；Cursor 非空表示还有更多。
type ListPage struct {
	Entries []rclonefs.Entry `json:"entries"`
	Cursor  string           `json:"cursor"`
}

// isS3TypeRemote 判断连接是否为 S3 兼容类型（type=s3，含 MinIO/阿里云等 provider）。
func isS3TypeRemote(confPath, name string) bool {
	return strings.EqualFold(config.RemoteOptions(confPath, name)["type"], "s3")
}

// splitBucketPrefix 把 bucket/prefix 拆成桶与前缀；prefix 保留尾斜杠。
func splitBucketPrefix(path string) (string, string) {
	path = strings.Trim(path, "/")
	if index := strings.Index(path, "/"); index >= 0 {
		return path[:index], path[index+1:] + "/"
	}
	return path, ""
}

// ListPaged 分页列举目录：S3 兼容连接走服务端分页（大桶不整桶拉取），
// 其余连接回退全量列举后按偏移切片。cursor 为空表示从头开始。
func (a *App) ListPaged(remote string, cursor string, limit int) (ListPage, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	name := config.RemoteName(remote)
	rest := ""
	if index := strings.Index(remote, ":"); index >= 0 {
		rest = remote[index+1:]
	}
	if isS3TypeRemote(a.settings.RcloneConfig, name) {
		if strings.TrimSpace(rest) == "" {
			page, err := s3ops.ListBucketsPaged(a.ctx, a.settings.RcloneConfig, name, cursor, limit)
			if err != nil {
				return ListPage{}, err
			}
			return mapListPage(page), nil
		}
		bucket, prefix := splitBucketPrefix(rest)
		page, err := s3ops.ListPaged(a.ctx, a.settings.RcloneConfig, name, bucket, prefix, cursor, limit)
		if err != nil {
			return ListPage{}, err
		}
		return mapListPage(page), nil
	}
	// 非 S3 连接：全量列举后用整数偏移做游标。
	entries, err := rclonefs.List(a.ctx, a.settings.RcloneConfig, remote)
	if err != nil {
		return ListPage{}, err
	}
	offset := 0
	if cursor != "" {
		value, parseErr := strconv.Atoi(cursor)
		if parseErr == nil && value > 0 && value < len(entries) {
			offset = value
		}
	}
	end := offset + limit
	next := ""
	if end < len(entries) {
		next = strconv.Itoa(end)
	} else {
		end = len(entries)
	}
	return ListPage{Entries: entries[offset:end], Cursor: next}, nil
}

func mapListPage(page s3ops.ListPage) ListPage {
	entries := make([]rclonefs.Entry, 0, len(page.Entries))
	for _, item := range page.Entries {
		entries = append(entries, rclonefs.Entry{
			Name:    item.Name,
			IsDir:   item.IsDir,
			Size:    item.Size,
			ModTime: item.ModTime,
		})
	}
	return ListPage{Entries: entries, Cursor: page.Cursor}
}

// Search 在当前目录递归搜索对象，供大目录快速定位。
func (a *App) Search(remote string, options rclonefs.SearchOptions) ([]rclonefs.SearchEntry, error) {
	return rclonefs.Search(a.ctx, a.settings.RcloneConfig, remote, options)
}

// Mount 把连接挂载到盘符，实际挂载由后台挂载进程完成；
// volumeName 为空时使用连接显示名。
func (a *App) Mount(remote, drive, volumeName string) error {
	remote = config.NormalizeRemote(remote)
	drive = strings.ToUpper(strings.TrimSpace(drive))
	if len(drive) != 2 || drive[1] != ':' {
		return fmt.Errorf("盘符格式不正确")
	}
	logf("Mount remote=%s drive=%s volume=%s", remote, drive, volumeName)
	existing := false
	for _, record := range config.ReadMountRecords() {
		if !strings.EqualFold(record.Drive, drive) {
			continue
		}
		if !strings.EqualFold(config.NormalizeRemote(record.Remote), remote) {
			return fmt.Errorf("盘符 %s 已被 %s 使用", drive, record.Remote)
		}
		existing = true
		break
	}
	if !existing && mount.DrivePresent(drive) {
		return fmt.Errorf("盘符 %s 已被占用", drive)
	}
	if volumeName == "" {
		volumeName = a.volumeLabel(remote)
	}
	// 无论记录是否已存在（含重挂卸载记忆的盘符）都覆盖写入，addMountRecord 会清除 detached 标记。
	a.addMountRecord(remote, drive, volumeName)
	if err := ensureMountDaemon(); err != nil {
		if !existing {
			a.removeMountRecordByDrive(drive)
		}
		return err
	}
	if !waitForDrives([]string{drive}, 30*time.Second) {
		return fmt.Errorf("挂载超时：后台挂载进程会继续重试，请查看 mount-daemon.log")
	}
	mount.InvalidateExternal()
	runtime.EventsEmit(a.ctx, "mounts-changed")
	logf("Mount ok remote=%s drive=%s", remote, drive)
	return nil
}

// Unmount 卸载盘符：删除挂载记录后由后台进程卸载，外部 rclone 进程作为兼容回退。
func (a *App) Unmount(drive string) error {
	drive = strings.ToUpper(strings.TrimSpace(drive))
	logf("Unmount drive=%s", drive)
	records := config.ReadMountRecords()
	found := false
	for _, record := range records {
		if strings.EqualFold(record.Drive, drive) {
			found = true
			break
		}
	}
	if found {
		_ = ensureMountDaemon()
		a.removeMountRecordByDrive(drive)
	}
	// 兼容旧版遗留的外部 rclone.exe 挂载。
	_ = mount.StopExternal(drive)
	if !mount.WaitDriveGone(drive, 25*time.Second) {
		return fmt.Errorf("卸载超时，请稍后重试或查看 mount-daemon.log")
	}
	mount.InvalidateExternal()
	runtime.EventsEmit(a.ctx, "mounts-changed")
	return nil
}

// UnmountByRemote 按连接名卸载其所有挂载，避免前端挂载表不同步。
func (a *App) UnmountByRemote(remoteName string) error {
	target := config.RemoteName(config.NormalizeRemote(remoteName))
	var drives []string
	var kept []config.MountRecord
	for _, record := range config.ReadMountRecords() {
		if strings.EqualFold(config.RemoteName(record.Remote), target) {
			drives = append(drives, record.Drive)
			// 卸载改为保留记忆：只标记 detached，盘符与卷标留给一键重挂；删除连接时才真正清除记录。
			record.Detached = true
		}
		kept = append(kept, record)
	}
	if len(drives) > 0 {
		_ = config.WriteMountRecords(kept)
		_ = ensureMountDaemon()
	}
	// 兼容旧版外部挂载。
	if entry, ok := mount.FindExternalByRemote(target); ok {
		_ = mount.StopExternal(entry.Drive)
		drives = append(drives, entry.Drive)
	}
	if len(drives) == 0 {
		return fmt.Errorf("%s 没有挂载", remoteName)
	}
	if !waitForDrivesGone(drives, 25*time.Second) {
		return fmt.Errorf("卸载超时，请稍后重试或查看 mount-daemon.log")
	}
	mount.InvalidateExternal()
	runtime.EventsEmit(a.ctx, "mounts-changed")
	return nil
}

// ListMounts 返回盘符到 remote 的映射：以挂载记录为准，兼容外部 rclone 进程挂载。
func (a *App) ListMounts() map[string]string {
	mounts := map[string]string{}
	for _, record := range config.ReadMountRecords() {
		if mount.DrivePresent(record.Drive) {
			mounts[strings.ToUpper(record.Drive)] = config.NormalizeRemote(record.Remote)
		}
	}
	for _, entry := range mount.CachedExternal() {
		if _, exists := mounts[entry.Drive]; exists {
			continue
		}
		if mount.DrivePresent(entry.Drive) {
			mounts[entry.Drive] = strings.TrimSuffix(entry.Remote, ":") + ":"
		}
	}
	return mounts
}

// ListDetachedMounts 返回已卸载但保留记忆的连接名到盘符映射，供前端显示灰色盘符徽章与一键重挂。
func (a *App) ListDetachedMounts() map[string]string {
	result := map[string]string{}
	for _, record := range config.ReadMountRecords() {
		if !record.Detached {
			continue
		}
		name := config.RemoteName(record.Remote)
		if _, exists := result[name]; !exists {
			result[name] = strings.ToUpper(record.Drive)
		}
	}
	return result
}

// MountInfo 是一条挂载信息，供编辑连接时回显盘符与卷标。
type MountInfo struct {
	Drive  string `json:"drive"`
	Volume string `json:"volume"`
}

// GetMountStatus 返回后台挂载进程记录的挂载状态与失败原因。
func (a *App) GetMountStatus() []mount.Status {
	return mount.ReadStatus()
}

// GetMountInfo 返回连接当前的挂载盘符与卷标；未挂载时返回空值。
func (a *App) GetMountInfo(name string) MountInfo {
	target := config.RemoteName(config.NormalizeRemote(name))
	result := MountInfo{}
	pick := func(drive, remote string) {
		if result.Drive == "" && strings.EqualFold(config.RemoteName(remote), target) {
			result.Drive = drive
		}
	}
	for _, entry := range mount.CachedExternal() {
		pick(entry.Drive, entry.Remote)
	}
	for _, record := range config.ReadMountRecords() {
		if !strings.EqualFold(config.RemoteName(record.Remote), target) {
			continue
		}
		if !mount.DrivePresent(record.Drive) {
			continue
		}
		if result.Drive == "" {
			result.Drive = record.Drive
		}
		if strings.EqualFold(record.Drive, result.Drive) {
			result.Volume = record.VolumeName
		}
	}
	return result
}

// FreeDrives 返回当前未被占用的盘符，按 Z 到 D 的顺序。
func (a *App) FreeDrives() []string {
	result := []string{}
	for c := 'Z'; c >= 'D'; c-- {
		drive := string(c) + ":"
		if !mount.DrivePresent(drive) {
			result = append(result, drive)
		}
	}
	return result
}

// ListLocal 列出本地目录内容，用于双栏浏览。
func (a *App) ListLocal(path string) ([]local.Entry, error) {
	return local.List(path)
}

// NetworkShares 返回已映射的网络共享，供连接列表统一展示。
func (a *App) NetworkShares() []local.Share {
	return local.NetworkShares()
}

// LocalDrives 返回本地盘符与网络位置，rclone 挂载的盘符用连接名作为名称。
func (a *App) LocalDrives() []local.Drive {
	drives := local.Drives()
	records := map[string]config.MountRecord{}
	for _, record := range config.ReadMountRecords() {
		records[strings.ToUpper(record.Drive)] = record
	}
	external := map[string]mount.External{}
	for _, entry := range mount.CachedExternal() {
		external[strings.ToUpper(entry.Drive)] = entry
	}
	for index := range drives {
		key := strings.ToUpper(strings.TrimSuffix(drives[index].Root, `\`))
		if record, ok := records[key]; ok {
			label := record.VolumeName
			if label == "" {
				label = a.volumeLabel(record.Remote)
			}
			drives[index].Label = label
			drives[index].Kind = "rclone"
			continue
		}
		entry, ok := external[key]
		if !ok {
			continue
		}
		if entry.Volume != "" {
			drives[index].Label = entry.Volume
		} else {
			drives[index].Label = strings.TrimSuffix(entry.Remote, ":")
		}
		drives[index].Kind = "rclone"
	}
	return drives
}

// MountNetworkLocation 连接局域网共享目录，凭据为空时使用当前登录身份。
func (a *App) MountNetworkLocation(unc, user, password string) error {
	logf("MountNetwork %s user=%s", unc, user)
	return local.MountNetwork(unc, user, password)
}

// UnmountNetworkLocation 断开局域网共享连接。
func (a *App) UnmountNetworkLocation(unc string) error {
	return local.UnmountNetwork(unc)
}

// RemapNetworkLocation 修改已映射共享的盘符。
func (a *App) RemapNetworkLocation(unc, drive string) error {
	logf("RemapNetwork %s -> %s", unc, drive)
	return local.RemapNetwork(unc, drive)
}

// DownloadHistory 返回历史下载记录，最新的在前。
func (a *App) DownloadHistory() []download.Record {
	return download.Read()
}

// ClearDownloadHistory 清空历史下载记录。
func (a *App) ClearDownloadHistory() error {
	return download.Clear()
}

// OpenDownloadFolder 打开下载文件所在目录。
func (a *App) OpenDownloadFolder(localPath string) error {
	dir := localPath
	if info, err := os.Stat(localPath); err == nil && !info.IsDir() {
		dir = filepath.Dir(localPath)
	}
	if dir == "" {
		dir = config.DataDir()
	}
	return filemanager.Open(dir, a.settings.FileManager)
}

// RevealInExplorer 在资源管理器中打开目录并选中文件；路径是目录时直接打开。
func (a *App) RevealInExplorer(localPath string) error {
	value := strings.TrimSpace(localPath)
	if value == "" {
		value = config.DataDir()
	}
	info, err := os.Stat(value)
	if err != nil || info.IsDir() {
		return filemanager.Open(value, a.settings.FileManager)
	}
	command := exec.Command("explorer", "/select,"+value)
	command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	return command.Start()
}

// GetPolicy 读取桶策略。
func (a *App) GetPolicy(remote, bucket string) (string, error) {
	return policy.Get(a.ctx, a.settings.RcloneConfig, remote, bucket)
}

// PutPolicy 写入桶策略。
func (a *App) PutPolicy(remoteName, bucket, text string) error {
	return policy.Put(a.ctx, a.settings.RcloneConfig, remoteName, bucket, text)
}

// GetACL 读取桶 ACL 摘要。
func (a *App) GetACL(remoteName, bucket string) (policy.ACL, error) {
	return policy.GetACL(a.ctx, a.settings.RcloneConfig, remoteName, bucket)
}

// SetACL 设置桶的 canned ACL（private / public-read）；自定义授权请编辑桶策略。
func (a *App) SetACL(remoteName, bucket, acl string) error {
	logf("SetACL remote=%s bucket=%s acl=%s", remoteName, bucket, acl)
	err := policy.SetCannedACL(a.ctx, a.settings.RcloneConfig, remoteName, bucket, acl)
	logf("SetACL err=%v", err)
	return err
}

// SaveConnection 新增或更新连接；名称是 rclone 段名，显示名称用于界面与卷标。
func (a *App) SaveConnection(def remote.Definition, exists bool) error {
	def.Name = strings.TrimSpace(def.Name)
	def.DisplayName = strings.TrimSpace(def.DisplayName)
	if def.DisplayName == "" {
		def.DisplayName = def.Name
	}
	err := remote.Save(a.settings.RcloneConfig, def, exists)
	logf("SaveConnection %s exists=%v err=%v", def.Name, exists, err)
	return err
}

// DeleteConnection 删除连接，并卸载其挂载、清理开机恢复记录。
// 只删配置不卸载会让盘符残留，访问时卡住，且下次启动继续尝试恢复已不存在的连接。
func (a *App) DeleteConnection(name string) error {
	// 没挂载时 UnmountByRemote 会报「没有挂载」，不能因此阻止删除。
	if err := a.UnmountByRemote(name); err != nil {
		logf("DeleteConnection unmount %s err=%v", name, err)
	}
	if err := remote.Delete(a.settings.RcloneConfig, name); err != nil {
		return err
	}
	// 兼底清理残留记录（存在记录但当前未挂载的情况）。
	if config.RemoveMountRecords(name) {
		mount.InvalidateExternal()
		runtime.EventsEmit(a.ctx, "mounts-changed")
	}
	return nil
}

// RenameConnection 修改内部连接名。
func (a *App) RenameConnection(oldName, newName string) error {
	if err := remote.Rename(a.settings.RcloneConfig, oldName, newName); err != nil {
		return err
	}
	// 挂载记录换成新名字后，后台挂载进程会卸载旧挂载并按新名重挂。
	if config.RenameMountRecords(oldName, newName) {
		runtime.EventsEmit(a.ctx, "mounts-changed")
	}
	return nil
}

// TestConnection 通过列根目录验证连接可用。
func (a *App) TestConnection(name string) error {
	_, err := rclonefs.List(a.ctx, a.settings.RcloneConfig, name+":")
	return err
}

// TestConnectionInput 测试尚未保存的连接参数，用于新建/编辑时校验输入。
func (a *App) TestConnectionInput(def remote.Definition) error {
	connString, err := remote.ConnectionString(def)
	if err != nil {
		return err
	}
	return rclonefs.Probe(a.ctx, connString)
}

// downloadStreams 返回单文件分片数，非法值退回默认 4。
func (a *App) downloadStreams() int {
	streams := a.settings.DownloadStreams
	if streams <= 0 {
		streams = 4
	}
	if streams > 16 {
		streams = 16
	}
	return streams
}

// Download 下载远程对象到本地目录，并登记实时进度。
func (a *App) Download(remotePath, localDir string) (string, error) {
	return transfer.DownloadWithProgress(a.ctx, a.settings.RcloneConfig, remotePath, localDir, a.downloadStreams())
}

// RemoveDownload 删除一条下载记录；deleteFile 为真时同时删除本地文件或目录。
func (a *App) RemoveDownload(localPath string, deleteFile bool) error {
	removed := download.RemoveByLocal(localPath)
	if deleteFile && localPath != "" {
		if err := os.RemoveAll(localPath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if removed == 0 && !deleteFile {
		return fmt.Errorf("没有找到下载记录")
	}
	return nil
}

// CopyRemote 把远程对象复制到另一个远程目录，支持跨连接与跨页签。
func (a *App) CopyRemote(srcPath, dstDir string) (string, error) {
	return transfer.CopyRemote(a.ctx, a.settings.RcloneConfig, srcPath, dstDir)
}

// CopyRemoteDir 把远程目录整体复制到另一个远程目录下，保留目录名。
func (a *App) CopyRemoteDir(srcDir, dstDir string) (string, error) {
	return transfer.CopyRemoteDir(a.ctx, a.settings.RcloneConfig, srcDir, dstDir)
}

// DownloadTasks 返回正在传输与最近完成的传输任务。
func (a *App) DownloadTasks() []transfer.Task {
	return transfer.ListTasks()
}

// ClearDownloadTasks 清除已完成、失败与已取消的传输任务。
func (a *App) ClearDownloadTasks() {
	transfer.ClearFinishedTasks()
}

// CancelTransferTask 取消正在运行的传输任务。
func (a *App) CancelTransferTask(id string) bool {
	return transfer.CancelTask(id)
}

// PauseTransferTask 暂停正在运行的任务；下载会保留部分文件，继续时从断点恢复。
func (a *App) PauseTransferTask(id string) bool {
	return transfer.PauseTask(id)
}

// ResumeTransferTask 继续暂停或中断的任务；上传和复制会从头重新执行。
func (a *App) ResumeTransferTask(id string) error {
	task, ok := transfer.TaskByID(id)
	if !ok {
		return fmt.Errorf("任务不存在")
	}
	if task.Status == "running" || task.Status == "canceling" {
		return fmt.Errorf("任务仍在进行中")
	}
	transfer.RemoveTask(id)
	go a.runTask(task)
	return nil
}

// RetryTransferTask 按原任务参数重新发起传输；任务不存在或仍在运行时返回错误。
func (a *App) RetryTransferTask(id string) error {
	task, ok := transfer.TaskByID(id)
	if !ok {
		return fmt.Errorf("任务不存在")
	}
	if task.Status == "running" || task.Status == "canceling" {
		return fmt.Errorf("任务仍在进行中")
	}
	transfer.RemoveTask(id)
	go a.runTask(task)
	return nil
}

// runTask 按任务类型重新执行一次传输，供手动重试与自动重试共用。
func (a *App) runTask(task transfer.Task) {
	var err error
	switch task.Kind {
	case "download":
		err = transfer.DownloadResume(a.ctx, a.settings.RcloneConfig, task.Source, task.Target, a.downloadStreams())
	case "upload":
		err = transfer.Upload(a.ctx, a.settings.RcloneConfig, task.Source, task.Target)
	case "copy":
		_, err = transfer.CopyRemote(a.ctx, a.settings.RcloneConfig, task.Source, task.Target)
	case "downloadDir":
		err = transfer.DownloadFolder(a.ctx, a.settings.RcloneConfig, task.Source, task.Target)
	case "uploadDir":
		err = transfer.UploadFolder(a.ctx, a.settings.RcloneConfig, task.Source, task.Target)
	case "copyDir":
		_, err = transfer.CopyRemoteDir(a.ctx, a.settings.RcloneConfig, task.Source, task.Target)
	default:
		err = fmt.Errorf("不支持重试的任务类型：%s", task.Kind)
	}
	if err != nil {
		logf("retry transfer %s err=%v", task.ID, err)
	}
}

// maybeAutoRetry 在失败后按设置延迟重试，超过次数后停止，避免无限循环。
func (a *App) maybeAutoRetry(task transfer.Task) {
	key := task.Kind + "|" + task.Source + "|" + task.Target
	a.retryMu.Lock()
	a.retryCount[key]++
	count := a.retryCount[key]
	a.retryMu.Unlock()
	if count > a.settings.TransferRetries {
		return
	}
	go func() {
		time.Sleep(2 * time.Second)
		if a.ctx == nil || a.ctx.Err() != nil {
			return
		}
		a.runTask(task)
	}()
}

// DragOutFiles 把远程文件下载到缓存后发起系统拖拽：用户按住鼠标拖到资源管理器即落盘复制。
// 阻塞直到拖拽结束；前端应在按住鼠标的 dragstart 中调用，并保持鼠标按下直到提示就绪。
func (a *App) DragOutFiles(remotePaths []string) (string, error) {
	if len(remotePaths) == 0 {
		return "", fmt.Errorf("没有可拖拽的文件")
	}
	// 顺手回收超过 24 小时的历史残留（后台执行，不阻塞起拖）。
	go cleanupDragCache()
	cache := filepath.Join(config.DataDir(), "drag-cache", fmt.Sprintf("%d", time.Now().UnixNano()))
	var localPaths []string
	for _, rp := range remotePaths {
		local, err := transfer.Download(a.ctx, a.settings.RcloneConfig, rp, cache)
		if err != nil {
			// 下载失败：本次缓存目录立即回收。
			os.RemoveAll(cache)
			logf("DragOut download %s err=%v", rp, err)
			return "", fmt.Errorf("下载 %s 失败：%w", rp, err)
		}
		localPaths = append(localPaths, local)
	}
	dropped, err := shelldrag.DragOut(localPaths)
	logf("DragOut files=%d dropped=%v err=%v", len(localPaths), dropped, err)
	if err != nil || !dropped {
		// 拖拽出错或未落到目标：文件没交给外壳，本次缓存立即回收。
		os.RemoveAll(cache)
	}
	if err != nil {
		return "", err
	}
	if !dropped {
		return "拖拽已取消", nil
	}
	return fmt.Sprintf("已拖出 %d 个文件", len(localPaths)), nil
}

// cleanupDragCache 删除 drag-cache 下超过 24 小时的残留目录；
// 拖拽成功落盘的目录不能当场删（外壳可能仍在异步复制），只能靠这里延时回收。
func cleanupDragCache() {
	root := filepath.Join(config.DataDir(), "drag-cache")
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	deadline := time.Now().Add(-24 * time.Hour)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(deadline) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, e.Name())); err == nil {
			logf("cleanup drag-cache %s", e.Name())
		}
	}
}

// CopyRemoteToClipboard 下载远程对象到临时目录并写入剪贴板。
func (a *App) CopyRemoteToClipboard(remotePath string) (string, error) {
	local, err := transfer.Download(a.ctx, a.settings.RcloneConfig, remotePath, filepath.Join(config.DataDir(), "clipboard"))
	if err != nil {
		return "", err
	}
	if err := clipboard.CopyFiles([]string{local}); err != nil {
		return "", err
	}
	return local, nil
}

// PasteFromClipboard 把剪贴板中的文件上传到远程目录。
func (a *App) PasteFromClipboard(remoteDir string) (string, error) {
	files, err := clipboard.PasteFiles()
	if err != nil {
		return "", err
	}
	uploaded := 0
	for _, file := range files {
		info, statErr := os.Stat(file)
		if statErr != nil || info.IsDir() {
			continue
		}
		if err := transfer.Upload(a.ctx, a.settings.RcloneConfig, file, remoteDir); err != nil {
			return "", err
		}
		uploaded++
	}
	if uploaded == 0 {
		return "", fmt.Errorf("剪贴板中没有可上传的文件")
	}
	return fmt.Sprintf("已上传 %d 个文件", uploaded), nil
}

// Upload 上传本地文件到远程目录。
func (a *App) Upload(remoteDir, localFile string) error {
	return transfer.Upload(a.ctx, a.settings.RcloneConfig, localFile, remoteDir)
}

// UploadPath 自动判断文件或目录后上传。
func (a *App) UploadPath(remoteDir, localPath string) error {
	logf("UploadPath remoteDir=%q local=%q", remoteDir, localPath)
	info, err := os.Stat(localPath)
	if err != nil {
		logf("UploadPath stat %q err=%v", localPath, err)
		return err
	}
	if info.IsDir() {
		err = transfer.UploadFolder(a.ctx, a.settings.RcloneConfig, localPath, remoteDir)
		logf("UploadPath folder %q -> %q err=%v", localPath, remoteDir, err)
		return err
	}
	err = transfer.Upload(a.ctx, a.settings.RcloneConfig, localPath, remoteDir)
	logf("UploadPath file %q -> %q err=%v", localPath, remoteDir, err)
	return err
}

// UploadConflicts 检查待上传文件或目录在目标目录中是否已存在。
func (a *App) UploadConflicts(remoteDir string, localPaths []string) ([]string, error) {
	conflicts := []string{}
	for _, localPath := range localPaths {
		info, err := os.Stat(localPath)
		if err != nil {
			continue
		}
		name := filepath.Base(filepath.Clean(localPath))
		_ = info
		exists, err := rclonefs.Exists(a.ctx, a.settings.RcloneConfig, joinRemotePath(remoteDir, name))
		if err != nil {
			return nil, err
		}
		if exists {
			conflicts = append(conflicts, name)
		}
	}
	return conflicts, nil
}

// UploadPathWithPolicy 按同名文件策略上传文件或目录：overwrite、skip、rename。
func (a *App) UploadPathWithPolicy(remoteDir, localPath, policy string) error {
	info, err := os.Stat(localPath)
	if err != nil {
		return err
	}
	name := filepath.Base(filepath.Clean(localPath))
	target := joinRemotePath(remoteDir, name)
	exists, err := rclonefs.Exists(a.ctx, a.settings.RcloneConfig, target)
	if err != nil {
		return err
	}
	// 同一文件正在传到同一目录时不重复排队：主窗口没有明显的上传进度，容易把同一个文件再拖一次，
	// 两个任务同时写同一个对象既浪费带宽，传输记录里也会出现两条。
	// 检查放在网络调用之后、登记任务之前，两者间隔只有微秒级，两次人工操作不会都落在这个窗口里。
	if policy == "overwrite" {
		if _, running := transfer.RunningTask(localPath, remoteDir); running {
			return fmt.Errorf("%s 正在传输中，已跳过重复上传", name)
		}
	}
	if exists {
		switch policy {
		case "skip":
			logf("UploadPath policy=skip exists=%s", target)
			return nil
		case "rename":
			name, err = a.uniqueRemoteName(remoteDir, name, info.IsDir())
			if err != nil {
				return err
			}
		}
	}
	if info.IsDir() {
		if name != filepath.Base(filepath.Clean(localPath)) {
			return transfer.UploadFolderNamed(a.ctx, a.settings.RcloneConfig, localPath, remoteDir, name)
		}
		return transfer.UploadFolder(a.ctx, a.settings.RcloneConfig, localPath, remoteDir)
	}
	if name != filepath.Base(filepath.Clean(localPath)) {
		return transfer.UploadNamed(a.ctx, a.settings.RcloneConfig, localPath, remoteDir, name)
	}
	return transfer.Upload(a.ctx, a.settings.RcloneConfig, localPath, remoteDir)
}

// uniqueRemoteName 在目标目录中生成不冲突的 "名称 (n).扩展名" 或 "名称 (n)"。
func (a *App) uniqueRemoteName(remoteDir, name string, isDir bool) (string, error) {
	ext := ""
	base := name
	if !isDir {
		ext = filepath.Ext(name)
		base = strings.TrimSuffix(name, ext)
	}
	for index := 1; index <= 999; index++ {
		candidate := fmt.Sprintf("%s (%d)%s", base, index, ext)
		exists, err := rclonefs.Exists(a.ctx, a.settings.RcloneConfig, joinRemotePath(remoteDir, candidate))
		if err != nil {
			return "", err
		}
		if !exists {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("同名文件过多，无法自动重命名")
}

func joinRemotePath(dir, name string) string {
	return strings.TrimSuffix(dir, "/") + "/" + name
}

// DeleteLocal 批量删除本地文件或目录，用于此电脑页签的多选删除。
func (a *App) DeleteLocal(paths []string) error {
	if len(paths) == 0 {
		return fmt.Errorf("没有要删除的项")
	}
	var problems []string
	for _, path := range paths {
		value := strings.TrimSpace(path)
		if value == "" {
			continue
		}
		if err := os.RemoveAll(value); err != nil && !os.IsNotExist(err) {
			problems = append(problems, filepath.Base(value)+"："+err.Error())
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "；"))
	}
	return nil
}

// OpenFolder 用文件管理器打开目录。
func (a *App) OpenFolder(path string) error {
	return filemanager.Open(path, a.settings.FileManager)
}

// ExportConnections 导出连接 JSON；includeSettings 为真时同时导出程序设置。
func (a *App) ExportConnections(path string, includeSecrets, includeSettings bool) (string, error) {
	var settings *config.Settings
	if includeSettings {
		value := a.settings
		settings = &value
	}
	text, err := connjson.Export(a.settings.RcloneConfig, includeSecrets, settings)
	if err != nil {
		return "", err
	}
	if path == "" {
		return text, nil
	}
	return text, os.WriteFile(path, []byte(text), 0o644)
}

// ExportBundle 把设置、连接配置与挂载记录打包为 zip 配置包，用于换机迁移。
func (a *App) ExportBundle(zipPath string) (string, error) {
	// 配置包内使用解密后的配置，换机导入后由新机器重新加密保存。
	data, err := vault.ReadFile(a.settings.RcloneConfig)
	if err != nil {
		return "", err
	}
	tempConfig := filepath.Join(config.DataDir(), "export-config.tmp")
	if err := os.WriteFile(tempConfig, data, 0o600); err != nil {
		return "", err
	}
	defer os.Remove(tempConfig)
	entries := []bundle.Entry{
		{Name: "settings.json", Path: config.SettingsPath()},
		{Name: "ossManage.conf", Path: tempConfig},
		{Name: "mounts.txt", Path: config.MountRecordPath()},
	}
	err = bundle.Export(zipPath, entries)
	logf("ExportBundle path=%s err=%v", zipPath, err)
	if err != nil {
		return "", err
	}
	return "配置包已导出（连接配置含密钥，请妥善保管）", nil
}

// ImportBundle 导入配置包：成员写回前备份 .bak，随后立即重载设置与传输并发数。
func (a *App) ImportBundle(zipPath string) (string, error) {
	if !vault.Unlocked() {
		return "", vault.ErrLocked
	}
	entries := []bundle.Entry{
		{Name: "settings.json", Path: config.SettingsPath()},
		{Name: "ossManage.conf", Path: a.settings.RcloneConfig},
		// 兼容旧版本导出的 rclone.conf 成员。
		{Name: "rclone.conf", Path: a.settings.RcloneConfig},
		{Name: "mounts.txt", Path: config.MountRecordPath()},
	}
	restored, err := bundle.Import(zipPath, entries)
	logf("ImportBundle path=%s err=%v", zipPath, err)
	if err != nil {
		return "", err
	}
	// 配置包内是明文，写回后立即按本机凭据重新加密。
	if data, readErr := os.ReadFile(a.settings.RcloneConfig); readErr == nil {
		if err := vault.WriteFileAtomic(a.settings.RcloneConfig, data); err != nil {
			return "", err
		}
	}
	value := config.LoadSettings()
	a.settings = value
	transfer.SetConcurrency(value.MaxConcurrentTransfers)
	return "已导入：" + strings.Join(restored, "、"), nil
}

// ImportConnections 从 JSON 导入连接；applySettings 为真时同时恢复文件中的程序设置。
func (a *App) ImportConnections(path string, applySettings bool) (string, error) {
	message, err := connjson.Import(a.settings.RcloneConfig, path, applySettings)
	if err == nil && applySettings {
		a.settings = config.LoadSettings()
		transfer.SetConcurrency(a.settings.MaxConcurrentTransfers)
	}
	return message, err
}

// PickFile 打开文件选择框。
func (a *App) PickFile() (string, error) {
	return runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{})
}

// PickFiles 打开多选文件对话框，支持一次上传多个文件。
func (a *App) PickFiles() ([]string, error) {
	return runtime.OpenMultipleFilesDialog(a.ctx, runtime.OpenDialogOptions{})
}

// PickFolder 打开目录选择框。
func (a *App) PickFolder() (string, error) {
	return runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{})
}

// PickSaveFile 打开保存对话框。
func (a *App) PickSaveFile(defaultName string) (string, error) {
	return runtime.SaveFileDialog(a.ctx, runtime.SaveDialogOptions{DefaultFilename: defaultName})
}

// AboutInfo 是“关于”对话框展示的信息。
type AboutInfo struct {
	AppVersion    string `json:"appVersion"`
	RcloneVersion string `json:"rcloneVersion"`
	ConfigPath    string `json:"configPath"`
	DataDir       string `json:"dataDir"`
	LogPath       string `json:"logPath"`
}

// GetAbout 返回版本与路径信息。
func (a *App) GetAbout() AboutInfo {
	return AboutInfo{
		AppVersion:    appVersion,
		RcloneVersion: fs.VersionTag,
		ConfigPath:    a.settings.RcloneConfig,
		DataDir:       config.DataDir(),
		LogPath:       filepath.Join(config.DataDir(), "go.log"),
	}
}

// GetLog 返回最近的运行日志，只读取文件尾部避免大日志占用内存。
func (a *App) GetLog() string {
	file, err := os.Open(filepath.Join(config.DataDir(), "go.log"))
	if err != nil {
		return ""
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return ""
	}
	const tail = 256 * 1024
	start := int64(0)
	if info.Size() > tail {
		start = info.Size() - tail
	}
	buffer := make([]byte, info.Size()-start)
	if _, err := file.ReadAt(buffer, start); err != nil {
		return ""
	}
	lines := strings.Split(string(buffer), "\n")
	if len(lines) > 200 {
		lines = lines[len(lines)-200:]
	}
	return strings.Join(lines, "\n")
}

// OpenDataDir 用文件管理器打开数据目录。
func (a *App) OpenDataDir() error {
	return filemanager.Open(config.DataDir(), a.settings.FileManager)
}

// HomeDir 返回当前用户目录，供「此电脑」页签默认打开。
func (a *App) HomeDir() string {
	if home, err := os.UserHomeDir(); err == nil {
		return home
	}
	return ""
}

// TransferStats 返回实时上传/下载速度，界面每秒轮询一次。
func (a *App) TransferStats() transfer.StatsSnapshot {
	return transfer.Snapshot()
}

// SaveConnectionOrder 保存连接排序。
func (a *App) SaveConnectionOrder(names []string) error {
	return config.WriteOrder(names)
}

// Mkdir 新建远程目录。
func (a *App) Mkdir(remotePath string) error {
	if err := rclonefs.Mkdir(a.ctx, a.settings.RcloneConfig, remotePath); err != nil {
		return err
	}
	requestMountRefresh(remotePath)
	return nil
}

// Move 重命名远程对象。
func (a *App) Move(oldPath, newPath string) error {
	if err := rclonefs.Move(a.ctx, a.settings.RcloneConfig, oldPath, newPath); err != nil {
		return err
	}
	requestMountRefresh(oldPath)
	return nil
}

// Delete 删除远程对象或目录。
func (a *App) Delete(remotePath string, isDir bool) error {
	if err := rclonefs.Delete(a.ctx, a.settings.RcloneConfig, remotePath, isDir); err != nil {
		return err
	}
	requestMountRefresh(remotePath)
	return nil
}

// DeleteItem 是批量删除中的一项。
type DeleteItem struct {
	Path  string `json:"path"`
	IsDir bool   `json:"isDir"`
}

// DeleteMany 批量删除远程对象，返回成功与失败摘要。
func (a *App) DeleteMany(items []DeleteItem) (string, error) {
	if len(items) == 0 {
		return "", fmt.Errorf("没有要删除的项")
	}
	success, failed := 0, 0
	var problems []string
	refreshed := map[string]bool{}
	for _, item := range items {
		if err := rclonefs.Delete(a.ctx, a.settings.RcloneConfig, item.Path, item.IsDir); err != nil {
			failed++
			problems = append(problems, filepath.Base(item.Path)+"："+err.Error())
			continue
		}
		success++
		// 同一连接只通知后台挂载进程刷新一次。
		if name := config.RemoteName(item.Path); !refreshed[name] {
			refreshed[name] = true
			requestMountRefresh(item.Path)
		}
	}
	message := fmt.Sprintf("删除完成：成功 %d 个，失败 %d 个", success, failed)
	if len(problems) > 0 {
		message += "；" + strings.Join(problems, "；")
	}
	return message, nil
}

// MoveItem 是批量移动中的一项。
type MoveItem struct {
	Path  string `json:"path"`
	IsDir bool   `json:"isDir"`
}

// MoveMany 把多个远程文件或目录移动到目标目录，返回成功与失败摘要。
func (a *App) MoveMany(items []MoveItem, dstDir string) (string, error) {
	if len(items) == 0 {
		return "", fmt.Errorf("没有要移动的项")
	}
	success, failed := 0, 0
	var problems []string
	for _, item := range items {
		var err error
		if item.IsDir {
			_, err = rclonefs.MoveDir(a.ctx, a.settings.RcloneConfig, item.Path, dstDir)
		} else {
			name := filepath.Base(item.Path)
			err = rclonefs.Move(a.ctx, a.settings.RcloneConfig, item.Path, strings.TrimSuffix(dstDir, "/")+"/"+name)
		}
		if err != nil {
			failed++
			problems = append(problems, filepath.Base(item.Path)+"："+err.Error())
			continue
		}
		success++
	}
	if success > 0 {
		// 源目录与目标目录的盘符都需要看到移动后的结果。
		refreshed := map[string]bool{}
		for _, item := range items {
			if name := config.RemoteName(item.Path); !refreshed[name] {
				refreshed[name] = true
				requestMountRefresh(item.Path)
			}
		}
		requestMountRefresh(dstDir)
	}
	message := fmt.Sprintf("移动完成：成功 %d 个，失败 %d 个", success, failed)
	if len(problems) > 0 {
		message += "；" + strings.Join(problems, "；")
	}
	return message, nil
}

// ObjectHash 返回对象校验和。
func (a *App) ObjectHash(remotePath string) (map[string]string, error) {
	return rclonefs.Hash(a.ctx, a.settings.RcloneConfig, remotePath)
}

// ObjectInfo 返回对象属性。
func (a *App) ObjectInfo(remotePath string) (map[string]string, error) {
	return rclonefs.ObjectInfo(a.ctx, a.settings.RcloneConfig, remotePath)
}

// splitS3Path 把 连接:桶/对象 拆成 S3 操作需要的三段。
func splitS3Path(remotePath string) (string, string, string, error) {
	colon := strings.Index(remotePath, ":")
	if colon <= 0 {
		return "", "", "", fmt.Errorf("路径格式应为 连接:桶/对象")
	}
	remoteName := remotePath[:colon]
	rest := strings.TrimPrefix(remotePath[colon+1:], "/")
	slash := strings.Index(rest, "/")
	if slash <= 0 || slash == len(rest)-1 {
		return "", "", "", fmt.Errorf("请选择桶内的文件")
	}
	return remoteName, rest[:slash], rest[slash+1:], nil
}

// GetObjectMeta 读取 S3 对象的元数据、标签、存储类与版本号。
func (a *App) GetObjectMeta(remotePath string) (s3ops.ObjectMeta, error) {
	remoteName, bucket, key, err := splitS3Path(remotePath)
	if err != nil {
		return s3ops.ObjectMeta{}, err
	}
	return s3ops.GetObjectMeta(a.ctx, a.settings.RcloneConfig, remoteName, bucket, key)
}

// PutObjectMeta 更新 S3 对象的元数据、HTTP 头、标签与存储类。
func (a *App) PutObjectMeta(remotePath string, meta s3ops.ObjectMeta) error {
	remoteName, bucket, key, err := splitS3Path(remotePath)
	if err != nil {
		return err
	}
	return s3ops.PutObjectMeta(a.ctx, a.settings.RcloneConfig, remoteName, bucket, key, meta)
}

// RestoreObject 为 Glacier/Deep Archive 对象发起恢复。
func (a *App) RestoreObject(remotePath string, days int) error {
	remoteName, bucket, key, err := splitS3Path(remotePath)
	if err != nil {
		return err
	}
	return s3ops.RestoreObject(a.ctx, a.settings.RcloneConfig, remoteName, bucket, key, days)
}

// ListVersions 返回桶内指定前缀的对象版本。
func (a *App) ListVersions(remoteName, bucket, prefix string) ([]s3ops.ObjectVersion, error) {
	return s3ops.ListVersions(a.ctx, a.settings.RcloneConfig, remoteName, bucket, prefix, 500)
}

// RestoreVersion 把历史版本恢复为新的当前版本。
func (a *App) RestoreVersion(remoteName, bucket, key, versionID string) error {
	if err := s3ops.RestoreVersion(a.ctx, a.settings.RcloneConfig, remoteName, bucket, key, versionID); err != nil {
		return err
	}
	requestMountRefresh(remoteName)
	return nil
}

// DeleteVersion 删除指定历史版本；删掉的是最新版本时当前对象会变成上一版本。
func (a *App) DeleteVersion(remoteName, bucket, key, versionID string) error {
	if err := s3ops.DeleteVersion(a.ctx, a.settings.RcloneConfig, remoteName, bucket, key, versionID); err != nil {
		return err
	}
	requestMountRefresh(remoteName)
	return nil
}

// GetBucketVersioning 返回桶版本控制状态。
func (a *App) GetBucketVersioning(remoteName, bucket string) (string, error) {
	return s3ops.GetBucketVersioning(a.ctx, a.settings.RcloneConfig, remoteName, bucket)
}

// SetBucketVersioning 开启或暂停桶版本控制。
func (a *App) SetBucketVersioning(remoteName, bucket string, enabled bool) error {
	return s3ops.SetBucketVersioning(a.ctx, a.settings.RcloneConfig, remoteName, bucket, enabled)
}

// GetBucketLifecycle 返回桶的生命周期规则。
func (a *App) GetBucketLifecycle(remoteName, bucket string) ([]s3ops.LifecycleRule, error) {
	return s3ops.GetBucketLifecycle(a.ctx, a.settings.RcloneConfig, remoteName, bucket)
}

// PutBucketLifecycle 保存桶的生命周期规则。
func (a *App) PutBucketLifecycle(remoteName, bucket string, rules []s3ops.LifecycleRule) error {
	return s3ops.PutBucketLifecycle(a.ctx, a.settings.RcloneConfig, remoteName, bucket, rules)
}

// GetBucketCors 返回桶的 CORS 规则。
func (a *App) GetBucketCors(remoteName, bucket string) ([]s3ops.CorsRule, error) {
	return s3ops.GetBucketCors(a.ctx, a.settings.RcloneConfig, remoteName, bucket)
}

// PutBucketCors 保存桶的 CORS 规则。
func (a *App) PutBucketCors(remoteName, bucket string, rules []s3ops.CorsRule) error {
	return s3ops.PutBucketCors(a.ctx, a.settings.RcloneConfig, remoteName, bucket, rules)
}

// GetBucketWebsite 返回桶的静态网站配置。
func (a *App) GetBucketWebsite(remoteName, bucket string) (s3ops.BucketWebsite, error) {
	return s3ops.GetBucketWebsite(a.ctx, a.settings.RcloneConfig, remoteName, bucket)
}

// PutBucketWebsite 保存桶的静态网站配置。
func (a *App) PutBucketWebsite(remoteName, bucket string, site s3ops.BucketWebsite) error {
	return s3ops.PutBucketWebsite(a.ctx, a.settings.RcloneConfig, remoteName, bucket, site)
}

// GetBucketEncryption 返回桶的默认加密配置。
func (a *App) GetBucketEncryption(remoteName, bucket string) (s3ops.BucketEncryption, error) {
	return s3ops.GetBucketEncryption(a.ctx, a.settings.RcloneConfig, remoteName, bucket)
}

// PutBucketEncryption 保存桶的默认加密配置。
func (a *App) PutBucketEncryption(remoteName, bucket string, enc s3ops.BucketEncryption) error {
	return s3ops.PutBucketEncryption(a.ctx, a.settings.RcloneConfig, remoteName, bucket, enc)
}

// GetObjectLockConfig 返回桶的对象锁配置。
func (a *App) GetObjectLockConfig(remoteName, bucket string) (s3ops.ObjectLockConfig, error) {
	return s3ops.GetObjectLockConfig(a.ctx, a.settings.RcloneConfig, remoteName, bucket)
}

// PutObjectLockConfig 保存桶的对象锁配置。
func (a *App) PutObjectLockConfig(remoteName, bucket string, lock s3ops.ObjectLockConfig) error {
	return s3ops.PutObjectLockConfig(a.ctx, a.settings.RcloneConfig, remoteName, bucket, lock)
}

// GetBucketReplication 返回桶的复制配置 JSON。
func (a *App) GetBucketReplication(remoteName, bucket string) (string, error) {
	return s3ops.GetBucketReplication(a.ctx, a.settings.RcloneConfig, remoteName, bucket)
}

// PutBucketReplication 保存桶的复制配置 JSON。
func (a *App) PutBucketReplication(remoteName, bucket, text string) error {
	return s3ops.PutBucketReplication(a.ctx, a.settings.RcloneConfig, remoteName, bucket, text)
}

// GetObjectAcl 返回对象 ACL 信息。
func (a *App) GetObjectAcl(remotePath string) (s3ops.ObjectACL, error) {
	remoteName, bucket, key, err := splitS3Path(remotePath)
	if err != nil {
		return s3ops.ObjectACL{}, err
	}
	return s3ops.GetObjectAcl(a.ctx, a.settings.RcloneConfig, remoteName, bucket, key)
}

// PutObjectAcl 用 canned ACL 覆盖对象访问权限。
func (a *App) PutObjectAcl(remotePath, acl string) error {
	remoteName, bucket, key, err := splitS3Path(remotePath)
	if err != nil {
		return err
	}
	return s3ops.PutObjectAcl(a.ctx, a.settings.RcloneConfig, remoteName, bucket, key, acl)
}

// DirSize 返回目录递归大小（字节），供文件列表自动统计使用。
func (a *App) DirSize(remotePath string) (int64, error) {
	_, bytes, err := rclonefs.Size(a.ctx, a.settings.RcloneConfig, remotePath)
	return bytes, err
}

// Size 统计目录占用。
func (a *App) Size(remotePath string) (string, error) {
	objects, bytes, err := rclonefs.Size(a.ctx, a.settings.RcloneConfig, remotePath)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("对象 %d 个，总大小 %.1f MB", objects, float64(bytes)/1024/1024), nil
}

// Presign 生成 7 天有效的下载链接。
func (a *App) Presign(remotePath string) (string, error) {
	return a.PresignWithHours(remotePath, 7*24)
}

// PresignWithHours 生成指定有效期的下载链接，最长 7 天（S3 预签名上限）。
func (a *App) PresignWithHours(remotePath string, hours int) (string, error) {
	colon := strings.Index(remotePath, ":")
	if colon <= 0 {
		return "", fmt.Errorf("路径格式应为 连接:桶/对象")
	}
	remoteName := remotePath[:colon]
	rest := strings.TrimPrefix(remotePath[colon+1:], "/")
	slash := strings.Index(rest, "/")
	if slash <= 0 || slash == len(rest)-1 {
		return "", fmt.Errorf("请选择桶内的文件")
	}
	bucket := rest[:slash]
	key := rest[slash+1:]
	if hours <= 0 {
		hours = 24
	}
	if hours > 7*24 {
		hours = 7 * 24
	}
	return policy.Presign(a.ctx, a.settings.RcloneConfig, remoteName, bucket, key, time.Duration(hours)*time.Hour)
}

// UploadFolder 递归上传本地目录。
func (a *App) UploadFolder(remoteDir, localDir string) error {
	return transfer.UploadFolder(a.ctx, a.settings.RcloneConfig, localDir, remoteDir)
}

// PreviewRemote 下载对象到临时目录并用系统默认程序打开。
func (a *App) PreviewRemote(remotePath string) (string, error) {
	local, err := transfer.Download(a.ctx, a.settings.RcloneConfig, remotePath, filepath.Join(config.DataDir(), "preview"))
	if err != nil {
		return "", err
	}
	return local, filemanager.Preview(local)
}

// PreviewData 是在线预览返回的内容：小文件以 base64 交给界面渲染，避免启动外部程序。
type PreviewData struct {
	Name      string `json:"name"`
	Mime      string `json:"mime"`
	Size      int64  `json:"size"`
	Data      string `json:"data"`
	LocalPath string `json:"localPath"`
}

// previewLimit 限制在线预览大小，避免大文件占用内存与 IPC 通道。
const previewLimit = 24 << 20

// PreviewData 下载对象并以 base64 返回，供界面内嵌预览图片、文本、PDF 与音视频。
func (a *App) PreviewData(remotePath string) (PreviewData, error) {
	local, err := transfer.Download(a.ctx, a.settings.RcloneConfig, remotePath, filepath.Join(config.DataDir(), "preview"))
	if err != nil {
		return PreviewData{}, err
	}
	info, err := os.Stat(local)
	if err != nil {
		return PreviewData{}, err
	}
	result := PreviewData{Name: filepath.Base(local), Size: info.Size(), LocalPath: local}
	if info.Size() > previewLimit {
		return result, fmt.Errorf("文件较大（%.1f MB），请使用系统程序打开", float64(info.Size())/1024/1024)
	}
	data, err := os.ReadFile(local)
	if err != nil {
		return result, err
	}
	mimeType := mime.TypeByExtension(strings.ToLower(filepath.Ext(local)))
	if mimeType == "" {
		mimeType = http.DetectContentType(data)
	}
	if strings.HasPrefix(mimeType, "text/") && !strings.Contains(mimeType, "charset") {
		mimeType += "; charset=utf-8"
	}
	result.Mime = mimeType
	result.Data = base64.StdEncoding.EncodeToString(data)
	return result, nil
}

// SetClipboard 写入文本到剪贴板。
func (a *App) SetClipboard(text string) {
	runtime.ClipboardSetText(a.ctx, text)
}

// TextFile 是文本编辑结果。
type TextFile struct {
	Text      string `json:"text"`
	LocalPath string `json:"localPath"`
}

// ReadObjectText 下载对象并作为文本返回，超过 2MB 拒绝。
func (a *App) ReadObjectText(remotePath string) (TextFile, error) {
	local, err := transfer.Download(a.ctx, a.settings.RcloneConfig, remotePath, filepath.Join(config.DataDir(), "edit"))
	if err != nil {
		return TextFile{}, err
	}
	data, err := os.ReadFile(local)
	if err != nil {
		return TextFile{}, err
	}
	if len(data) > 2*1024*1024 {
		return TextFile{}, fmt.Errorf("文件超过 2MB，不适合文本编辑")
	}
	return TextFile{Text: string(data), LocalPath: local}, nil
}

// SaveObjectText 保存文本并上传覆盖原对象。
func (a *App) SaveObjectText(remotePath, localPath, text string) error {
	if localPath == "" {
		return fmt.Errorf("缺少本地临时文件")
	}
	if err := os.WriteFile(localPath, []byte(text), 0o644); err != nil {
		return err
	}
	index := strings.LastIndex(remotePath, "/")
	parent := remotePath
	if index > 0 {
		parent = remotePath[:index]
	}
	return transfer.Upload(a.ctx, a.settings.RcloneConfig, localPath, parent)
}

// SetExpiry 设置对象过期天数。
func (a *App) SetExpiry(remotePath string, days int) error {
	colon := strings.Index(remotePath, ":")
	if colon <= 0 {
		return fmt.Errorf("路径格式应为 连接:桶/对象")
	}
	remoteName := remotePath[:colon]
	rest := strings.TrimPrefix(remotePath[colon+1:], "/")
	slash := strings.Index(rest, "/")
	if slash <= 0 || slash == len(rest)-1 {
		return fmt.Errorf("请选择桶内的文件")
	}
	return policy.SetExpiry(a.ctx, a.settings.RcloneConfig, remoteName, rest[:slash], rest[slash+1:], days)
}

// DownloadBatch 并发下载多个对象。
func (a *App) DownloadBatch(remotePaths []string, localDir string) (string, error) {
	if len(remotePaths) == 0 {
		return "", fmt.Errorf("没有要下载的文件")
	}
	limit := a.settings.MaxConcurrentTransfers
	if limit <= 0 {
		limit = 4
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	var mu sync.Mutex
	success, failed := 0, 0
	var problems []string
	for _, path := range remotePaths {
		wg.Add(1)
		sem <- struct{}{}
		go func(target string) {
			defer wg.Done()
			defer func() { <-sem }()
			_, err := transfer.DownloadWithProgress(a.ctx, a.settings.RcloneConfig, target, localDir, a.downloadStreams())
			mu.Lock()
			if err != nil {
				failed++
				problems = append(problems, filepath.Base(target)+"："+err.Error())
			} else {
				success++
			}
			mu.Unlock()
		}(path)
	}
	wg.Wait()
	message := fmt.Sprintf("下载完成：成功 %d 个，失败 %d 个", success, failed)
	if len(problems) > 0 {
		message += "；" + strings.Join(problems, "；")
	}
	return message, nil
}

// DownloadFolder 递归下载远程目录。
func (a *App) DownloadFolder(remoteDir, localDir string) error {
	return transfer.DownloadFolder(a.ctx, a.settings.RcloneConfig, remoteDir, localDir)
}

// CreateBucket 新建桶。
func (a *App) CreateBucket(remoteName, bucket string) error {
	if err := policy.CreateBucket(a.ctx, a.settings.RcloneConfig, remoteName, bucket); err != nil {
		return err
	}
	requestMountRefresh(remoteName)
	return nil
}

// UpdateInfo 是更新检查结果。
type UpdateInfo struct {
	Current   string `json:"current"`
	Latest    string `json:"latest"`
	URL       string `json:"url"`
	Notes     string `json:"notes"`
	HasUpdate bool   `json:"hasUpdate"`
}

// CheckUpdate 查询 GitHub 最新版本。
func (a *App) CheckUpdate() (UpdateInfo, error) {
	info := UpdateInfo{Current: appVersion}
	request, err := http.NewRequest("GET", "https://api.github.com/repos/wangli-dev/OssManager/releases/latest", nil)
	if err != nil {
		return info, err
	}
	request.Header.Set("User-Agent", "OssManager")
	client := &http.Client{Timeout: 15 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return info, err
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return info, fmt.Errorf("GitHub 返回 %d", response.StatusCode)
	}
	var release struct {
		TagName string `json:"tag_name"`
		Body    string `json:"body"`
		Assets  []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(response.Body).Decode(&release); err != nil {
		return info, err
	}
	info.Latest = release.TagName
	info.Notes = strings.TrimSpace(release.Body)
	for _, asset := range release.Assets {
		if strings.HasSuffix(strings.ToLower(asset.Name), ".exe") {
			info.URL = asset.BrowserDownloadURL
			break
		}
	}
	info.HasUpdate = compareVersion(strings.TrimPrefix(info.Latest, "v"), info.Current) > 0
	return info, nil
}

func compareVersion(left, right string) int {
	parse := func(value string) []int {
		parts := strings.Split(strings.TrimPrefix(value, "v"), ".")
		result := make([]int, len(parts))
		for i, part := range parts {
			fmt.Sscanf(part, "%d", &result[i])
		}
		return result
	}
	a, b := parse(left), parse(right)
	for i := 0; i < len(a) || i < len(b); i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			if x > y {
				return 1
			}
			return -1
		}
	}
	return 0
}

// DownloadUpdate 在后台下载新版本到程序目录并登记，不退出程序；安装由 ApplyUpdate 触发。
func (a *App) DownloadUpdate(url, version, notes string) error {
	if url == "" {
		return fmt.Errorf("没有可下载的更新包")
	}
	// 域名白名单：DownloadUpdate 是 Wails 绑定方法，URL 可被前端任意构造，
	// 必须兜底防止任意来源的 exe 替换程序本体。
	parsed, err := neturl.Parse(url)
	if err != nil || !updateHostAllowed(parsed.Hostname()) {
		return fmt.Errorf("更新包地址不受信任：%s", url)
	}
	client := &http.Client{Timeout: 30 * time.Minute}
	response, err := client.Get(url)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return fmt.Errorf("下载失败：HTTP %d", response.StatusCode)
	}
	dir := config.DataDir()
	target := updateExePath()
	tmp := target + ".tmp"
	file, err := os.Create(tmp)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(file, response.Body)
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	if written < 1<<20 {
		_ = os.Remove(tmp)
		return fmt.Errorf("下载文件异常：只有 %d 字节", written)
	}
	// 完整性校验：上游 release 附 .sha256 时必须匹配，不匹配拒绝登记安装；未附（404）时跳过。
	if err := verifyUpdateSHA256(client, url, tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	state := UpdateState{Ready: true, Version: version, URL: url, Path: target, Notes: notes}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(updateMetaPath(), data, 0o644); err != nil {
		return err
	}
	logf("update downloaded version=%s size=%d", version, written)
	if a.ctx != nil {
		runtime.EventsEmit(a.ctx, "update-ready", version)
	}
	return nil
}

// UpdateState 是已下载待安装更新的状态。
type UpdateState struct {
	Ready   bool   `json:"ready"`
	Current string `json:"current"`
	Version string `json:"version"`
	URL     string `json:"url"`
	Path    string `json:"path"`
	Notes   string `json:"notes"`
	Error   string `json:"error"`
}

func updateExePath() string {
	return filepath.Join(config.DataDir(), "update.exe")
}

func updateMetaPath() string {
	return filepath.Join(config.DataDir(), "update.json")
}

// updateHostWhitelist 是允许的更新包下载域名；release 下载会重定向到 GitHub 的 CDN 域，一并列入。
var updateHostWhitelist = []string{
	"github.com",
	"objects.githubusercontent.com",
	"release-assets.githubusercontent.com",
}

func updateHostAllowed(host string) bool {
	host = strings.ToLower(host)
	for _, item := range updateHostWhitelist {
		if host == item {
			return true
		}
	}
	return false
}

// verifyUpdateSHA256 尝试下载更新包对应的 .sha256 并校验本地文件完整性；
// 上游未附 .sha256（404）时跳过校验并记日志，其余失败一律拒绝安装。
func verifyUpdateSHA256(client *http.Client, packageURL, local string) error {
	sumURL := packageURL + ".sha256"
	response, err := client.Get(sumURL)
	if err != nil {
		return fmt.Errorf("下载 .sha256 失败：%w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		// 上游未发布校验文件：仅剩域名白名单与最小尺寸两道防线。
		logf("update sha256 not published, skip verify url=%s", sumURL)
		return nil
	}
	if response.StatusCode != 200 {
		return fmt.Errorf("获取 .sha256 失败：HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 4<<10))
	if err != nil {
		return err
	}
	// 文件格式为 "<hex>  <文件名>"，取第一个字段。
	fields := strings.Fields(string(data))
	if len(fields) == 0 || len(fields[0]) != 64 {
		return fmt.Errorf(".sha256 内容异常")
	}
	file, err := os.Open(local)
	if err != nil {
		return err
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return err
	}
	actual := fmt.Sprintf("%x", hasher.Sum(nil))
	if actual != strings.ToLower(fields[0]) {
		return fmt.Errorf("sha256 不匹配：期望 %s 实际 %s（已拒绝安装）", fields[0], actual)
	}
	logf("update sha256 verified")
	return nil
}

// GetUpdateState 返回已下载的更新；update.json 与 update.exe 同时存在才算就绪。
func (a *App) GetUpdateState() UpdateState {
	state := UpdateState{Current: appVersion}
	data, err := os.ReadFile(updateMetaPath())
	if err != nil {
		return state
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return UpdateState{Current: appVersion}
	}
	if state.Path == "" {
		state.Path = updateExePath()
	}
	if info, err := os.Stat(state.Path); err != nil || info.Size() < 1<<20 {
		state.Ready = false
		return state
	}
	// 已经安装到当前或更高版本时，残留的更新文件不再提示。
	if compareVersion(strings.TrimPrefix(state.Version, "v"), appVersion) <= 0 {
		state.Ready = false
		return state
	}
	state.Ready = true
	return state
}

// ApplyUpdate 启动替换脚本、退出程序：脚本等待本进程退出后覆盖 exe 并重新启动。
func (a *App) ApplyUpdate() error {
	state := a.GetUpdateState()
	if !state.Ready {
		return fmt.Errorf("没有已下载的更新")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	script := filepath.Join(config.DataDir(), "update.cmd")
	content := "@echo off\r\n" +
		"timeout /t 2 /nobreak >nul\r\n" +
		"taskkill /IM OssManager.exe /F >nul 2>nul\r\n" +
		"timeout /t 1 /nobreak >nul\r\n" +
		"set ok=0\r\n" +
		"for /l %%i in (1,1,30) do (\r\n" +
		"  copy /y \"" + state.Path + "\" \"" + exe + "\" >nul 2>nul\r\n" +
		"  if not errorlevel 1 (\r\n" +
		"    set ok=1\r\n" +
		"    goto done\r\n" +
		"  )\r\n" +
		"  timeout /t 1 /nobreak >nul\r\n" +
		")\r\n" +
		":done\r\n" +
		"start \"\" \"" + exe + "\"\r\n" +
		"if \"%ok%\"==\"1\" del \"" + state.Path + "\" >nul 2>nul\r\n" +
		"if \"%ok%\"==\"1\" del \"" + updateMetaPath() + "\" >nul 2>nul\r\n" +
		"del \"%~f0\"\r\n"
	if err := os.WriteFile(script, []byte(content), 0o644); err != nil {
		return err
	}
	command := exec.Command("cmd", "/c", "start", "", script)
	command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if err := command.Start(); err != nil {
		return err
	}
	logf("update apply version=%s exe=%s", state.Version, exe)
	runtime.Quit(a.ctx)
	return nil
}

// autoCheckUpdate 在启动后按设置检查更新，发现新版本时后台下载，界面只提示重启安装。
func (a *App) autoCheckUpdate() {
	if !a.settings.AutoUpdate {
		return
	}
	time.Sleep(8 * time.Second)
	existing := a.GetUpdateState()
	info, err := a.CheckUpdate()
	if err != nil {
		logf("auto update check err=%v", err)
		return
	}
	if !info.HasUpdate || info.URL == "" {
		return
	}
	if existing.Ready && strings.TrimPrefix(existing.Version, "v") == strings.TrimPrefix(info.Latest, "v") {
		return
	}
	if err := a.DownloadUpdate(info.URL, info.Latest, info.Notes); err != nil {
		logf("auto update download err=%v", err)
	}
}
