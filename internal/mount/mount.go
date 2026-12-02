package mount

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	_ "github.com/rclone/rclone/backend/azureblob"
	_ "github.com/rclone/rclone/backend/b2"
	_ "github.com/rclone/rclone/backend/ftp"
	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/s3"
	_ "github.com/rclone/rclone/backend/sftp"
	_ "github.com/rclone/rclone/backend/swift"
	_ "github.com/rclone/rclone/backend/webdav"
	"github.com/rclone/rclone/cmd/cmount"
	"github.com/rclone/rclone/cmd/mountlib"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/vfs"
	vfscommon "github.com/rclone/rclone/vfs/vfscommon"
	"github.com/winfsp/cgofuse/fuse"
	"golang.org/x/sys/windows"

	ossconfig "OssManager/internal/config"
	"OssManager/internal/local"
)

// Options 是挂载高级参数，空值表示使用 rclone 默认。
type Options struct {
	CacheDirectory   string
	DirCacheTime     string
	VfsCacheMaxSize  string
	VfsCacheMaxAge   string
	BufferSize       string
	VolumeName       string
	UseServerModtime bool
	// CacheMode 是盘符的写入缓存模式：off、minimal、writes、full，空值按 writes 处理。
	// writes 模式下写入先落到本地缓存再后台上传，覆盖、追加、边写边读与保留修改时间才可用；
	// off 模式只能顺序写入新文件，文件管理器复制文件过去会报「访问被拒绝」。
	CacheMode string
	// NetworkMode 为 true 时盘符以网络驱动器方式挂载。系统与第三方文件管理器对网络驱动器不使用回收站，
	// 按 Delete 即永久删除；固定磁盘方式下它们会把删除实现为「移到回收站」，而对象存储提供不了回收站
	// （盘符没有在系统挂载管理器登记，桶名也不允许 $Recycle.Bin），删除会直接失败。
	NetworkMode bool
}

type mountEntry struct {
	remote  string
	drive   string
	host    *fuse.FileSystemHost
	stopped bool // 已请求过 Unmount：句柄占用超时重试时不再重复调用
	vfs     *vfs.VFS
}

// unmountWriteWait 是卸载前等待后台上传收尾的最长时间；
// 超时后未上传完的文件保留在缓存目录，下次挂载时由 rclone 续传。
const unmountWriteWait = 8 * time.Second

// networkServer 是网络驱动器 UNC 路径里的服务器名（\\ossmanager\盘符），只用于显示。
const networkServer = "ossmanager"

// Manager 维护进程内的挂载表。
type Manager struct {
	mu     sync.Mutex
	mounts map[string]*mountEntry
}

// NewManager 创建挂载管理器。
func NewManager() *Manager {
	return &Manager{mounts: map[string]*mountEntry{}}
}

var (
	configMu   sync.Mutex
	activeConf string
)

func ensureConfig(path string) error {
	configMu.Lock()
	defer configMu.Unlock()
	if activeConf == path {
		return nil
	}
	if err := config.SetConfigPath(path); err != nil {
		return err
	}
	configfile.Install()
	activeConf = path
	return nil
}

// Mount 把 remote 挂载到指定盘符，等待盘符出现后返回。
func (m *Manager) Mount(ctx context.Context, confPath, remote, drive string, opts Options) error {
	if err := ensureConfig(confPath); err != nil {
		return err
	}
	key := strings.ToUpper(drive)
	m.mu.Lock()
	if _, ok := m.mounts[key]; ok {
		m.mu.Unlock()
		return fmt.Errorf("%s 已经挂载", drive)
	}
	m.mu.Unlock()

	// 连接的参数要带上本次挂载自己的 rclone 配置，所以先算好参数再创建连接。
	vfsOpt := vfscommon.Opt
	ctx = applyOptions(ctx, &vfsOpt, opts)
	f, err := fs.NewFs(ctx, remote)
	if err != nil {
		return err
	}
	v := vfs.New(ctx, f, &vfsOpt)
	mountOpt := mountlib.Opt
	mfs := cmount.NewFS(v, &mountOpt)
	host := fuse.NewFileSystemHost(mfs)
	flags := []string{"-o", "FileSecurity=" + fileSecuritySDDL()}
	if opts.VolumeName != "" {
		flags = append(flags, "-o", "volname="+opts.VolumeName)
	}
	share := ""
	if opts.NetworkMode {
		// 共享名用盘符保证唯一；UNC 路径形如 \\ossmanager\f，服务器名只用于显示，不对应真实主机。
		share = `\\` + networkServer + `\` + strings.ToLower(strings.TrimSuffix(drive, ":"))
		flags = append(flags, "--VolumePrefix="+share[1:])
	}
	go func() { host.Mount(drive, flags) }()

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(drive + `\`); err == nil {
			if share != "" && opts.VolumeName != "" {
				// 网络驱动器在「此电脑」里默认显示为「共享名 (\\服务器) (盘符)」，改成与卷标一致。
				_ = local.SetNetworkLabel(share, opts.VolumeName)
			}
			m.mu.Lock()
			m.mounts[key] = &mountEntry{remote: remote, drive: drive, host: host, vfs: v}
			m.mu.Unlock()
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	host.Unmount()
	return fmt.Errorf("挂载超时，请确认已安装 WinFsp")
}

// fileSecuritySDDL 返回盘符上所有文件统一使用的安全描述符（SDDL）：所有者为当前用户，
// 所有人完全控制。
//
// WinFsp 默认把 rclone 上报的文件权限位换算成安全描述符，其中 FILE_WRITE_EA 等权限只授予所有者，
// 而 rclone 上报的所有者是 nobody，不对应任何真实账户。资源管理器、Pulse 等用 GENERIC_WRITE
// 打开已有文件时会被 WinFsp 直接拒绝访问（覆盖、追加、改时间都失败），请求根本到不了 rclone，
// 日志里也就看不到任何报错。显式给出安全描述符后不再做这种换算。
func fileSecuritySDDL() string {
	const everyoneFull = "D:P(A;;FA;;;WD)"
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || user == nil || user.User.Sid == nil {
		return everyoneFull
	}
	return "O:" + user.User.Sid.String() + everyoneFull
}

// Unmount 卸载指定盘符并等待盘符释放。
// 超时不清除管理权：后台进程下一轮会重试，避免盘符变成无人管理的孤儿。
func (m *Manager) Unmount(drive string) error {
	key := strings.ToUpper(drive)
	m.mu.Lock()
	entry, ok := m.mounts[key]
	needStop := ok && !entry.stopped
	if needStop {
		entry.stopped = true
	}
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("%s 没有由本程序挂载", drive)
	}
	// 有写入缓存时先等后台上传收尾，避免卸载打断正在写入远端的文件。
	if needStop && entry.vfs != nil && entry.vfs.Opt.CacheMode > vfscommon.CacheModeOff {
		entry.vfs.WaitForWriters(unmountWriteWait)
	}
	if needStop {
		entry.host.Unmount()
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(drive + `\`); err != nil {
			if entry.vfs != nil {
				entry.vfs.Shutdown()
			}
			m.mu.Lock()
			delete(m.mounts, key) // 盘符确认消失后才移除管理权
			m.mu.Unlock()
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("卸载超时，等待句柄释放后自动重试")
}

// Refresh 让指定连接的挂载丢弃目录缓存，下次访问盘符时重新读取远端目录。
// remoteName 可以是连接名或带路径的远程路径；返回刷新的盘符数量。
func (m *Manager) Refresh(remoteName string) int {
	target := strings.ToLower(ossconfig.RemoteName(remoteName))
	if target == "" {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, entry := range m.mounts {
		if !strings.EqualFold(ossconfig.RemoteName(entry.remote), target) {
			continue
		}
		if entry.vfs != nil {
			entry.vfs.FlushDirCache()
			count++
		}
	}
	return count
}

// RenameRemote 更新挂载表中 remote 的连接名，改名后仍能按新名字卸载。
func (m *Manager) RenameRemote(oldName, newName string) {
	target := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(oldName), ":"))
	newName = strings.TrimSuffix(strings.TrimSpace(newName), ":")
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range m.mounts {
		colon := strings.Index(entry.remote, ":")
		if colon < 0 || strings.ToLower(entry.remote[:colon]) != target {
			continue
		}
		// 冒号后的路径部分保持不变。
		entry.remote = newName + entry.remote[colon:]
	}
}

// List 返回盘符到 remote 的映射。
func (m *Manager) List() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make(map[string]string, len(m.mounts))
	for drive, entry := range m.mounts {
		result[drive] = entry.remote
	}
	return result
}

// applyOptions 把挂载参数写入虚拟文件系统选项，返回带本次挂载自己那份 rclone 配置的上下文。
// 配置不能直接改进程全局的那一份：后台进程里所有盘符共用它，一个连接启用「使用服务器修改时间」
// 之后，其他盘符也会跟着不保留文件修改时间。
func applyOptions(ctx context.Context, v *vfscommon.Options, opts Options) context.Context {
	ctx, cfg := fs.AddConfig(ctx)
	if opts.CacheDirectory != "" {
		_ = config.SetCacheDir(opts.CacheDirectory)
	}
	if opts.BufferSize != "" {
		var size fs.SizeSuffix
		if err := size.Set(opts.BufferSize); err == nil {
			cfg.BufferSize = size
		}
	}
	if opts.DirCacheTime != "" {
		if d, err := fs.ParseDuration(opts.DirCacheTime); err == nil {
			v.DirCacheTime = fs.Duration(d)
		}
	}
	if opts.VfsCacheMaxSize != "" {
		var size fs.SizeSuffix
		if err := size.Set(opts.VfsCacheMaxSize); err == nil {
			v.CacheMaxSize = size
		}
	}
	if opts.VfsCacheMaxAge != "" {
		if d, err := fs.ParseDuration(opts.VfsCacheMaxAge); err == nil {
			v.CacheMaxAge = fs.Duration(d)
		}
	}
	if opts.UseServerModtime {
		cfg.UseServerModTime = true
	}
	// 缓存模式默认 writes：写入先进本地缓存，文件管理器的覆盖、追加等操作才不会失败。
	mode := vfscommon.CacheModeWrites
	if err := mode.Set(strings.TrimSpace(opts.CacheMode)); err != nil {
		mode = vfscommon.CacheModeWrites
	}
	v.CacheMode = mode
	return ctx
}
