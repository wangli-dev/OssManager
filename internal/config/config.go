package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"OssManager/internal/vault"
)

// Settings 是程序级设置；字段与 C# 版本保持兼容，便于从旧版本迁移。
type Settings struct {
	RcloneConfig           string `json:"rcloneConfig"`
	FileManager            string `json:"fileManager"`
	Theme                  string `json:"theme"`
	CacheDirectory         string `json:"cacheDirectory"`
	DirCacheTime           string `json:"dirCacheTime"`
	VfsCacheMaxSize        string `json:"vfsCacheMaxSize"`
	VfsCacheMaxAge         string `json:"vfsCacheMaxAge"`
	BufferSize             string `json:"bufferSize"`
	MaxConcurrentTransfers int    `json:"maxConcurrentTransfers"`
	DownloadStreams        int    `json:"downloadStreams"`
	// PageSize 是文件列表每页条数；目录内容很多时分页渲染，避免一次插入过多行。
	PageSize             int      `json:"pageSize"`
	DownloadDirectory    string   `json:"downloadDirectory"`
	DragMode             string   `json:"dragMode"`
	AutoSizeEnabled      bool     `json:"autoSizeEnabled"`
	AutoSizeDelay        int      `json:"autoSizeDelay"`
	AutoSizeInterval     int      `json:"autoSizeInterval"`
	StartupView          string   `json:"startupView"`
	ServerModtimeRemotes []string `json:"serverModtimeRemotes"`
	// AutoUpdate 开启后启动时自动检查并在后台下载新版本，由用户点右上角按钮重启安装。
	AutoUpdate bool `json:"autoUpdate"`
	// DebugLog 开启后 rclone 库日志用 Debug 级别（排查问题用）；默认 Info，避免日志无限膨胀。
	DebugLog bool `json:"debugLog"`
	// AutoStart 开启后登录 Windows 时自动启动后台挂载进程（不显示主窗口）。
	AutoStart bool `json:"autoStart"`
	// Notifications 开启后传输完成或失败时发送 Windows 通知。
	Notifications bool `json:"notifications"`
	// TransferRetries 是失败传输的自动重试次数，0 表示不自动重试。
	TransferRetries int `json:"transferRetries"`
	// LockTimeout 是启用主密码后的空闲锁定分钟数，0 表示不自动锁定。
	LockTimeout int `json:"lockTimeout"`
	// MountCacheMode 是盘符的写入缓存模式：off、minimal、writes、full，默认 writes。
	// off 模式只能顺序写入新文件，覆盖、追加文件与保留修改时间都会失败。
	MountCacheMode string `json:"mountCacheMode"`
	// MountNetworkMode 为 true 时盘符以网络驱动器方式挂载：系统与文件管理器对网络驱动器不使用回收站，
	// 按 Delete 即永久删除。默认开启，关闭后恢复为固定磁盘（此时删除会因无法移入回收站而失败）。
	MountNetworkMode bool `json:"mountNetworkMode"`
}

// Connection 是 rclone.conf 中一个连接的公开信息，不含密钥。
type Connection struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Type        string `json:"type"`
	Endpoint    string `json:"endpoint"`
}

// DataDir 返回本程序的用户数据目录（默认 %LOCALAPPDATA%\OssManager）。
// exe 所在目录只保留程序本身；旧的便携版数据在启动时自动迁移到这里。
func DataDir() string {
	if dir := os.Getenv("LOCALAPPDATA"); dir != "" {
		return filepath.Join(dir, "OssManager")
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "OssManager")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".oss-manager")
}

// SettingsPath 返回设置文件路径。
func SettingsPath() string {
	return filepath.Join(DataDir(), "settings.json")
}

// LoadSettings 读取设置；首次启动时尝试从 C# 版本迁移 rclone 配置路径。
func LoadSettings() Settings {
	value := Settings{Theme: "light", AutoSizeDelay: 5, AutoSizeInterval: 2, AutoUpdate: true, Notifications: true, MountNetworkMode: true}
	if data, err := os.ReadFile(SettingsPath()); err == nil {
		_ = json.Unmarshal(data, &value)
		// 旧设置没有通知字段，升级后默认开启。
		if !strings.Contains(string(data), `"notifications"`) {
			value.Notifications = true
		}
		// 旧设置没有网络驱动器开关，升级后默认开启。
		if !strings.Contains(string(data), `"mountNetworkMode"`) {
			value.MountNetworkMode = true
		}
	} else if old := legacySettingsPath(); old != "" {
		if data, err := os.ReadFile(old); err == nil {
			var modern Settings
			if json.Unmarshal(data, &modern) == nil && strings.TrimSpace(modern.RcloneConfig) != "" {
				// 旧 Go 版本使用小驼峰字段，直接按新结构读取。
				value = modern
				// 旧版没有自动更新开关，迁移后默认开启。
				value.AutoUpdate = true
			} else {
				var legacy struct {
					RcloneConfiguration   string   `json:"RcloneConfiguration"`
					FileManagerExecutable string   `json:"FileManagerExecutable"`
					Theme                 string   `json:"Theme"`
					CacheDirectory        string   `json:"CacheDirectory"`
					DirCacheTime          string   `json:"DirCacheTime"`
					VfsCacheMaxSize       string   `json:"VfsCacheMaxSize"`
					VfsCacheMaxAge        string   `json:"VfsCacheMaxAge"`
					BufferSize            string   `json:"BufferSize"`
					ServerModtimeRemotes  []string `json:"ServerModtimeRemotes"`
				}
				if json.Unmarshal(data, &legacy) == nil {
					value.RcloneConfig = legacy.RcloneConfiguration
					value.FileManager = legacy.FileManagerExecutable
					if legacy.Theme != "" {
						value.Theme = legacy.Theme
					}
					value.DirCacheTime = legacy.DirCacheTime
					value.VfsCacheMaxSize = legacy.VfsCacheMaxSize
					value.VfsCacheMaxAge = legacy.VfsCacheMaxAge
					value.BufferSize = legacy.BufferSize
					value.ServerModtimeRemotes = legacy.ServerModtimeRemotes
				}
			}
		}
	}
	if strings.TrimSpace(value.RcloneConfig) == "" {
		value.RcloneConfig = defaultRcloneConfig()
	}
	// 老版本使用 rclone.conf：自动复制为程序自己的 ossManage.conf，后续不再依赖 rclone 目录。
	beforePath := value.RcloneConfig
	value.RcloneConfig = migrateConfigPath(value.RcloneConfig)
	// 首次启动自动创建空的连接配置文件，避免新环境读取连接时报找不到文件。
	ensureConfigFile(value.RcloneConfig)
	if value.Theme != "dark" {
		value.Theme = "light"
	}
	if strings.TrimSpace(value.CacheDirectory) == "" {
		value.CacheDirectory = CacheDir()
	}
	if value.MaxConcurrentTransfers <= 0 {
		value.MaxConcurrentTransfers = 4
	}
	if value.DownloadStreams <= 0 {
		value.DownloadStreams = 4
	}
	if value.DownloadStreams > 16 {
		value.DownloadStreams = 16
	}
	if value.PageSize <= 0 {
		value.PageSize = 200
	}
	if value.PageSize < 20 {
		value.PageSize = 20
	}
	if value.PageSize > 2000 {
		value.PageSize = 2000
	}
	if strings.TrimSpace(value.DirCacheTime) == "" {
		value.DirCacheTime = "12h"
	}
	if strings.TrimSpace(value.VfsCacheMaxSize) == "" {
		value.VfsCacheMaxSize = "10G"
	}
	if strings.TrimSpace(value.VfsCacheMaxAge) == "" {
		value.VfsCacheMaxAge = "24h"
	}
	if strings.TrimSpace(value.BufferSize) == "" {
		value.BufferSize = "64M"
	}
	// 默认拖到资源管理器复制落盘；显式选「拖到本地栏」时才用页内传输。
	if value.DragMode != "panes" {
		value.DragMode = "shell"
	}
	if value.AutoSizeDelay < 0 {
		value.AutoSizeDelay = 0
	}
	if value.AutoSizeInterval < 0 {
		value.AutoSizeInterval = 0
	}
	if value.StartupView != "last" {
		value.StartupView = "home"
	}
	// 挂载缓存模式只接受这四个值；旧设置没有该字段时用 writes。
	switch strings.ToLower(strings.TrimSpace(value.MountCacheMode)) {
	case "off", "minimal", "writes", "full":
		value.MountCacheMode = strings.ToLower(strings.TrimSpace(value.MountCacheMode))
	default:
		value.MountCacheMode = "writes"
	}
	// 数据目录没有设置文件时立即落盘一份，保证设置文件固定在用户数据目录。
	if _, err := os.Stat(SettingsPath()); err != nil || value.RcloneConfig != beforePath {
		_ = SaveSettings(value)
	}
	return value
}

// SaveSettings 原子保存设置。
func SaveSettings(value Settings) error {
	if err := os.MkdirAll(DataDir(), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	tmp := SettingsPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, SettingsPath())
}

// WindowSize 是主窗口的尺寸（像素），主界面在窗口大小变化后保存。
type WindowSize struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// WindowSizePath 返回主窗口尺寸文件路径。
func WindowSizePath() string {
	return filepath.Join(StateDir(), "window.json")
}

// LoadWindowSize 读取上次保存的主窗口尺寸；没有记录或数值无效时返回 false，由调用方使用默认尺寸。
func LoadWindowSize() (WindowSize, bool) {
	var size WindowSize
	data, err := os.ReadFile(WindowSizePath())
	if err != nil || json.Unmarshal(data, &size) != nil {
		return WindowSize{}, false
	}
	return size, validWindowSize(size.Width, size.Height)
}

// SaveWindowSize 保存主窗口尺寸，下次启动时窗口直接按该尺寸创建，不会先按默认尺寸出现再跳变。
// 尺寸无效时不保存，文件里保留上一次的有效值。
func SaveWindowSize(width, height int) error {
	if !validWindowSize(width, height) {
		return nil
	}
	data, err := json.Marshal(WindowSize{Width: width, Height: height})
	if err != nil {
		return err
	}
	return os.WriteFile(WindowSizePath(), data, 0o644)
}

// validWindowSize 判断窗口尺寸是否可用；过小的值来自最小化等状态，不是用户想要的尺寸。
func validWindowSize(width, height int) bool {
	return width > 600 && height > 400
}

// ListConnections 解析 rclone.conf，返回按文件顺序排列的连接列表。
func ListConnections(confPath string) ([]Connection, error) {
	data, err := vault.ReadFile(confPath)
	if err != nil {
		return nil, err
	}
	var result []Connection
	current := -1
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			name := strings.TrimSpace(line[1 : len(line)-1])
			result = append(result, Connection{Name: name, DisplayName: name})
			current = len(result) - 1
			continue
		}
		if current < 0 {
			continue
		}
		index := strings.Index(line, "=")
		if index <= 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:index]))
		val := strings.TrimSpace(line[index+1:])
		switch key {
		case "description":
			if val != "" {
				result[current].DisplayName = val
			}
		case "type":
			result[current].Type = val
		case "provider":
			if result[current].Endpoint == "" {
				result[current].Endpoint = ""
			}
			if strings.EqualFold(val, "minio") {
				result[current].Type = "minio"
			} else if strings.EqualFold(val, "alibaba") {
				result[current].Type = "alibaba"
			}
		case "endpoint", "url", "host":
			if result[current].Endpoint == "" {
				result[current].Endpoint = val
			}
		}
	}
	return result, nil
}

// remoteOptions 返回指定连接的非敏感配置项，供挂载与策略读取使用。
func RemoteOptions(confPath, name string) map[string]string {
	result := map[string]string{}
	data, err := vault.ReadFile(confPath)
	if err != nil {
		return result
	}
	section := ""
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		if section != name {
			continue
		}
		if index := strings.Index(line, "="); index > 0 {
			result[strings.ToLower(strings.TrimSpace(line[:index]))] = strings.TrimSpace(line[index+1:])
		}
	}
	return result
}

func defaultRcloneConfig() string {
	// 连接配置默认放在用户数据目录，名称使用本项目自己的 ossManage.conf。
	return filepath.Join(DataDir(), "ossManage.conf")
}

// ensureConfigFile 确保连接配置文件存在；不存在时创建上级目录与空文件。
// 用户已指定且存在的配置路径保持原样，不写入任何内容。
// @param path 连接配置文件路径
func ensureConfigFile(path string) {
	path = strings.TrimSpace(path)
	if path == "" {
		return
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(path, nil, 0o600)
}

// migrateConfigPath 把旧版本默认的 rclone 配置（%APPDATA%\rclone\rclone.conf）复制为
// 用户数据目录下的 ossManage.conf 并改用新路径；用户在设置里指定的其它路径直接使用。
// @param path 设置中保存的连接配置路径
// @return 迁移后实际使用的连接配置路径
func migrateConfigPath(path string) string {
	value := strings.TrimSpace(path)
	if value == "" || strings.EqualFold(filepath.Base(value), "ossManage.conf") {
		return value
	}
	if !isLegacyDefaultRcloneConfig(value) {
		return value
	}
	target := filepath.Join(DataDir(), "ossManage.conf")
	if _, err := os.Stat(target); err == nil {
		return target
	}
	data, err := os.ReadFile(value)
	if err != nil {
		return value
	}
	if err := os.MkdirAll(DataDir(), 0o755); err != nil {
		return value
	}
	if err := os.WriteFile(target, data, 0o600); err != nil {
		return value
	}
	return target
}

// isLegacyDefaultRcloneConfig 判断路径是否为旧版本默认的 rclone 配置文件位置。
// 用户在设置里修改过的 rclone.conf 路径不在此列，避免覆盖用户的自定义。
// @param path 待判断的配置路径
// @return 是否为旧版本默认 rclone 配置路径
func isLegacyDefaultRcloneConfig(path string) bool {
	if !strings.EqualFold(filepath.Base(path), "rclone.conf") {
		return false
	}
	if appdata := os.Getenv("APPDATA"); appdata != "" {
		if samePath(path, filepath.Join(appdata, "rclone", "rclone.conf")) {
			return true
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		if samePath(path, filepath.Join(home, "AppData", "Roaming", "rclone", "rclone.conf")) {
			return true
		}
	}
	return false
}

func legacySettingsPath() string {
	if dir := os.Getenv("LOCALAPPDATA"); dir != "" {
		for _, name := range []string{"OssManager", "RcloneOssManager"} {
			path := filepath.Join(dir, name, "settings.json")
			if _, err := os.Stat(path); err == nil {
				return path
			}
		}
	}
	return ""
}

// legacyFile 返回旧用户数据目录中的指定文件。
func legacyFile(name string) string {
	if dir := os.Getenv("LOCALAPPDATA"); dir != "" {
		for _, folder := range []string{"OssManager", "RcloneOssManager"} {
			path := filepath.Join(dir, folder, name)
			if _, err := os.Stat(path); err == nil {
				return path
			}
		}
	}
	return ""
}

// MountRecord 是一条开机恢复挂载记录。
type MountRecord struct {
	Remote     string
	Drive      string
	VolumeName string
	Detached   bool // 已卸载但保留盘符与卷标记忆，供一键重挂；daemon 跳过此记录
}

// MountRecordPath 返回挂载记录文件路径。
func MountRecordPath() string {
	return filepath.Join(StateDir(), "mounts.txt")
}

// mountRecordSources 返回挂载记录的读取顺序：新文件优先，其次旧版本留下的文件。
func mountRecordSources() []string {
	var result []string
	result = append(result, MountRecordPath(), filepath.Join(StateDir(), "rclone-mounts.txt"))
	for _, name := range []string{"mounts.txt", "rclone-mounts.txt"} {
		if legacy := legacyFile(name); legacy != "" {
			result = append(result, legacy)
		}
	}
	return result
}

// NormalizeRemote 规范化 remote 写法：只写连接名时补尾冒号，带路径的（host:/path）保持原样。
// 早期实现无条件拼冒号，把 host:/ 变成 host:/:，导致挂载到不存在的路径。
func NormalizeRemote(remote string) string {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return ""
	}
	if !strings.Contains(remote, ":") {
		return remote + ":"
	}
	return remote
}

// RemoteName 返回 remote 的连接名部分（冒号之前）。
func RemoteName(remote string) string {
	remote = strings.TrimSpace(remote)
	if index := strings.Index(remote, ":"); index >= 0 {
		return remote[:index]
	}
	return remote
}

// ReadMountRecords 按 remote 合并读取挂载记录，兼容旧版两段与三段格式。
func ReadMountRecords() []MountRecord {
	var records []MountRecord
	seen := map[string]bool{}
	for _, path := range mountRecordSources() {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
			if line == "" {
				continue
			}
			parts := strings.Split(line, "|")
			if len(parts) < 2 {
				continue
			}
			// 保留记录里的路径部分，只在缺冒号时补齐。
			remote := NormalizeRemote(parts[0])
			drive := strings.TrimSpace(parts[1])
			if RemoteName(remote) == "" || !isDriveLetter(drive) {
				continue
			}
			// 同一连接的不同路径是不同挂载，去重键必须用完整 remote。
			key := strings.ToLower(remote)
			if seen[key] {
				continue
			}
			seen[key] = true
			// 卷标留空时由调用方按连接显示名填充，不再退化成内部连接名。
			volume := ""
			if len(parts) >= 3 && strings.TrimSpace(parts[2]) != "" {
				volume = strings.TrimSpace(parts[2])
			}
			// 第 4 段为 detached 标记，表示已卸载但保留盘符记忆。
			detached := len(parts) >= 4 && strings.EqualFold(strings.TrimSpace(parts[3]), "detached")
			records = append(records, MountRecord{Remote: remote, Drive: strings.ToUpper(drive), VolumeName: volume, Detached: detached})
		}
	}
	return records
}

// RemoveMountRecords 删除指定连接（含其所有路径）的挂载记录，返回是否发生改动。
func RemoveMountRecords(name string) bool {
	target := strings.ToLower(RemoteName(NormalizeRemote(name)))
	records := ReadMountRecords()
	kept := make([]MountRecord, 0, len(records))
	for _, record := range records {
		if strings.ToLower(RemoteName(record.Remote)) == target {
			continue
		}
		kept = append(kept, record)
	}
	if len(kept) == len(records) {
		return false
	}
	_ = WriteMountRecords(kept)
	return true
}

// RenameMountRecords 把记录里的连接名改成新名，保留路径与卷标，返回是否发生改动。
func RenameMountRecords(oldName, newName string) bool {
	oldTarget := strings.ToLower(RemoteName(NormalizeRemote(oldName)))
	nextName := RemoteName(NormalizeRemote(newName))
	if oldTarget == "" || nextName == "" {
		return false
	}
	records := ReadMountRecords()
	changed := false
	for index := range records {
		current := records[index].Remote
		colon := strings.Index(current, ":")
		if colon < 0 || strings.ToLower(current[:colon]) != oldTarget {
			continue
		}
		// 冒号后的部分（空或 /path）保持不变。
		records[index].Remote = nextName + current[colon:]
		changed = true
	}
	if changed {
		_ = WriteMountRecords(records)
	}
	return changed
}

// isDriveLetter 判断形如 D: 的盘符。
func isDriveLetter(value string) bool {
	if len(value) != 2 || value[1] != ':' {
		return false
	}
	c := value[0]
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// WriteMountRecords 保存挂载记录，统一写三段格式以保留挂载名称。
func WriteMountRecords(records []MountRecord) error {
	var builder strings.Builder
	for _, record := range records {
		volume := record.VolumeName
		line := record.Remote + "|" + record.Drive
		// 卷标留空时只写两段，保持“未指定”语义，让恢复时能重新按显示名取名。
		if volume != "" {
			line += "|" + volume
		}
		// 卸载保留的记忆写第 4 段标记，读取时还原。
		if record.Detached {
			line += "|detached"
		}
		builder.WriteString(line + "\n")
	}
	if err := os.WriteFile(MountRecordPath(), []byte(builder.String()), 0o644); err != nil {
		return err
	}
	// 新文件写入成功后移除旧版本记录，避免删除后又被旧文件读回来。
	_ = os.Remove(filepath.Join(StateDir(), "rclone-mounts.txt"))
	for _, name := range []string{"OssManager", "RcloneOssManager"} {
		if dir := os.Getenv("LOCALAPPDATA"); dir != "" {
			_ = os.Remove(filepath.Join(dir, name, "rclone-mounts.txt"))
		}
	}
	return nil
}

// OrderPath 返回连接排序文件路径。
func OrderPath() string {
	return filepath.Join(StateDir(), "connection-order.txt")
}

// ReadOrder 读取连接排序；新目录没有时回退读取旧用户目录。
func ReadOrder() []string {
	path := OrderPath()
	if _, err := os.Stat(path); err != nil {
		if legacy := legacyFile("connection-order.txt"); legacy != "" {
			path = legacy
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var result []string
	for _, line := range strings.Split(string(data), "\n") {
		if value := strings.TrimSpace(line); value != "" {
			result = append(result, value)
		}
	}
	return result
}

// WriteOrder 保存连接排序。
func WriteOrder(names []string) error {
	var builder strings.Builder
	for _, name := range names {
		builder.WriteString(name + "\n")
	}
	return os.WriteFile(OrderPath(), []byte(builder.String()), 0o644)
}

// ApplyOrder 按保存的顺序排列连接，未记录的连接保持原相对顺序。
func ApplyOrder(connections []Connection, order []string) []Connection {
	if len(order) == 0 {
		return connections
	}
	remaining := make([]Connection, len(connections))
	copy(remaining, connections)
	var result []Connection
	for _, name := range order {
		for i, connection := range remaining {
			if strings.EqualFold(connection.Name, name) {
				result = append(result, connection)
				remaining = append(remaining[:i], remaining[i+1:]...)
				break
			}
		}
	}
	result = append(result, remaining...)
	return result
}
