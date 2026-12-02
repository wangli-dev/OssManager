package rclonefs

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	_ "github.com/rclone/rclone/backend/azureblob"
	_ "github.com/rclone/rclone/backend/b2"
	_ "github.com/rclone/rclone/backend/ftp"
	_ "github.com/rclone/rclone/backend/local"
	_ "github.com/rclone/rclone/backend/s3"
	_ "github.com/rclone/rclone/backend/sftp"
	_ "github.com/rclone/rclone/backend/swift"
	_ "github.com/rclone/rclone/backend/webdav"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	hashpkg "github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/operations"
	rsync "github.com/rclone/rclone/fs/sync"
	rwalk "github.com/rclone/rclone/fs/walk"
)

// Entry 是目录中的一项，供前端展示。
type Entry struct {
	Name    string `json:"name"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size"`
	ModTime string `json:"modTime"`
}

var (
	mu         sync.Mutex
	activeConf string
)

// ensureConfig 让 rclone 库切换到指定配置文件；同一进程只安装一次。
func ensureConfig(path string) error {
	mu.Lock()
	defer mu.Unlock()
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

// Probe 用连接串直接测试连通性，不依赖 rclone 配置文件。
func Probe(ctx context.Context, remotePath string) error {
	f, err := fs.NewFs(ctx, remotePath)
	if err != nil {
		return err
	}
	_, err = f.List(ctx, "")
	return err
}

// List 列出 remote:path 下的对象；目录在前，其余按名称排序。
func List(ctx context.Context, confPath, remote string) ([]Entry, error) {
	if err := ensureConfig(confPath); err != nil {
		return nil, err
	}
	f, err := NewFs(ctx, confPath, remote)
	if err != nil {
		return nil, err
	}
	entries, err := f.List(ctx, "")
	if err != nil {
		return nil, err
	}
	result := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		modTime := ""
		if !entry.ModTime(ctx).IsZero() {
			modTime = entry.ModTime(ctx).Local().Format("2006-01-02 15:04:05")
		}
		_, isDir := entry.(fs.Directory)
		result = append(result, Entry{
			Name:    entry.Remote(),
			IsDir:   isDir,
			Size:    entry.Size(),
			ModTime: modTime,
		})
	}
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].IsDir != result[j].IsDir {
			return result[i].IsDir
		}
		return result[i].Name < result[j].Name
	})
	return result, nil
}

// SearchOptions 是递归搜索条件；关键字为空时返回错误。
type SearchOptions struct {
	Keyword    string   `json:"keyword"`
	Recursive  bool     `json:"recursive"`
	Extensions []string `json:"extensions,omitempty"`
	MinSize    int64    `json:"minSize,omitempty"`
	MaxSize    int64    `json:"maxSize,omitempty"`
	Limit      int      `json:"limit,omitempty"`
}

// SearchEntry 是搜索结果，Path 是相对当前目录的完整路径。
type SearchEntry struct {
	Entry
	Path string `json:"path"`
}

var errSearchLimit = errors.New("搜索数量已达到上限")

// Search 在当前目录或递归范围内按名称、扩展名与大小筛选条目。
func Search(ctx context.Context, confPath, remote string, options SearchOptions) ([]SearchEntry, error) {
	if err := ensureConfig(confPath); err != nil {
		return nil, err
	}
	keyword := strings.ToLower(strings.TrimSpace(options.Keyword))
	if keyword == "" && len(options.Extensions) == 0 && options.MinSize == 0 && options.MaxSize == 0 {
		return nil, errors.New("请输入搜索关键字或筛选条件")
	}
	limit := options.Limit
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	f, err := NewFs(ctx, confPath, remote)
	if err != nil {
		return nil, err
	}
	result := make([]SearchEntry, 0, 64)
	extSet := map[string]bool{}
	for _, ext := range options.Extensions {
		value := strings.ToLower(strings.TrimSpace(ext))
		if value == "" {
			continue
		}
		if !strings.HasPrefix(value, ".") {
			value = "." + value
		}
		extSet[value] = true
	}
	matches := func(name string, isDir bool, size int64) bool {
		if keyword != "" && !strings.Contains(strings.ToLower(name), keyword) {
			return false
		}
		if isDir {
			return keyword != ""
		}
		if len(extSet) > 0 && !extSet[strings.ToLower(filepath.Ext(name))] {
			return false
		}
		if options.MinSize > 0 && size < options.MinSize {
			return false
		}
		if options.MaxSize > 0 && size > options.MaxSize {
			return false
		}
		return true
	}
	appendEntry := func(entry fs.DirEntry, relative string) bool {
		_, isDir := entry.(fs.Directory)
		if !matches(filepath.Base(relative), isDir, entry.Size()) {
			return true
		}
		modTime := ""
		if !entry.ModTime(ctx).IsZero() {
			modTime = entry.ModTime(ctx).Local().Format("2006-01-02 15:04:05")
		}
		result = append(result, SearchEntry{
			Entry: Entry{Name: filepath.Base(relative), IsDir: isDir, Size: entry.Size(), ModTime: modTime},
			Path:  relative,
		})
		return len(result) < limit
	}
	if !options.Recursive {
		entries, err := f.List(ctx, "")
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if !appendEntry(entry, entry.Remote()) {
				break
			}
		}
	} else {
		err = rwalk.Walk(ctx, f, "", true, -1, func(path string, entries fs.DirEntries, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			for _, entry := range entries {
				if !appendEntry(entry, entry.Remote()) {
					return errSearchLimit
				}
			}
			return nil
		})
		if err != nil && !errors.Is(err, errSearchLimit) {
			return nil, err
		}
	}
	sort.SliceStable(result, func(i, j int) bool {
		if result[i].IsDir != result[j].IsDir {
			return result[i].IsDir
		}
		return result[i].Path < result[j].Path
	})
	return result, nil
}

func splitPath(remotePath string) (string, string) {
	index := strings.LastIndex(remotePath, "/")
	if index < 0 {
		return remotePath, ""
	}
	return remotePath[:index], remotePath[index+1:]
}

func objectOf(ctx context.Context, confPath, remotePath string) (fs.Fs, fs.Object, error) {
	parent, name := splitPath(remotePath)
	f, err := NewFs(ctx, confPath, parent)
	if err != nil {
		return nil, nil, err
	}
	obj, err := f.NewObject(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	return f, obj, nil
}

// Exists 判断远程路径是否存在；用于上传前的同名冲突检查。
func Exists(ctx context.Context, confPath, remotePath string) (bool, error) {
	if err := ensureConfig(confPath); err != nil {
		return false, err
	}
	parent, name := splitPath(remotePath)
	if name == "" {
		// 连接根目录或桶列表根始终视为存在。
		return true, nil
	}
	f, err := NewFs(ctx, confPath, parent)
	if err != nil {
		return false, err
	}
	entries, err := f.List(ctx, "")
	if err != nil {
		if err == fs.ErrorDirNotFound {
			return false, nil
		}
		return false, err
	}
	for _, entry := range entries {
		if entry.Remote() == name {
			return true, nil
		}
	}
	return false, nil
}

// Mkdir 新建远程目录。
func Mkdir(ctx context.Context, confPath, remoteDir string) error {
	if err := ensureConfig(confPath); err != nil {
		return err
	}
	f, err := NewFs(ctx, confPath, remoteDir)
	if err != nil {
		return err
	}
	return f.Mkdir(ctx, "")
}

// Move 重命名或移动远程对象。
func Move(ctx context.Context, confPath, oldPath, newPath string) error {
	if err := ensureConfig(confPath); err != nil {
		return err
	}
	_, src, err := objectOf(ctx, confPath, oldPath)
	if err != nil {
		return err
	}
	parent, name := splitPath(newPath)
	dstFs, err := NewFs(ctx, confPath, parent)
	if err != nil {
		return err
	}
	_, err = operations.Move(ctx, dstFs, nil, name, src)
	return err
}

// MoveDir 把远程目录整体移动到另一个目录下，保留目录名。
func MoveDir(ctx context.Context, confPath, srcDir, dstRoot string) (string, error) {
	if err := ensureConfig(confPath); err != nil {
		return "", err
	}
	source := strings.TrimRight(strings.TrimSpace(srcDir), "/")
	name := source
	if index := strings.LastIndex(source, "/"); index >= 0 {
		name = source[index+1:]
	} else if index := strings.Index(source, ":"); index >= 0 {
		name = source[index+1:]
	}
	if strings.TrimSpace(name) == "" {
		return "", fmt.Errorf("请选择要移动的目录")
	}
	target := strings.TrimSuffix(strings.TrimSpace(dstRoot), "/") + "/" + name
	srcFs, err := NewFs(ctx, confPath, source)
	if err != nil {
		return "", err
	}
	dstFs, err := NewFs(ctx, confPath, target)
	if err != nil {
		return "", err
	}
	if err := rsync.MoveDir(ctx, dstFs, srcFs, true, true); err != nil {
		return "", err
	}
	return target, nil
}

// Delete 删除远程文件或目录（目录会递归删除）。
func Delete(ctx context.Context, confPath, remotePath string, isDir bool) error {
	if err := ensureConfig(confPath); err != nil {
		return err
	}
	if isDir {
		f, err := NewFs(ctx, confPath, remotePath)
		if err != nil {
			return err
		}
		return operations.Purge(ctx, f, "")
	}
	_, obj, err := objectOf(ctx, confPath, remotePath)
	if err != nil {
		return err
	}
	return obj.Remove(ctx)
}

// Size 统计目录对象数量与总大小。
func Size(ctx context.Context, confPath, remotePath string) (int64, int64, error) {
	if err := ensureConfig(confPath); err != nil {
		return 0, 0, err
	}
	f, err := NewFs(ctx, confPath, remotePath)
	if err != nil {
		return 0, 0, err
	}
	objects, size, _, err := operations.Count(ctx, f)
	return objects, size, err
}

// Hash 返回对象支持的校验和，供完整性核对。
func Hash(ctx context.Context, confPath, remotePath string) (map[string]string, error) {
	if err := ensureConfig(confPath); err != nil {
		return nil, err
	}
	_, obj, err := objectOf(ctx, confPath, remotePath)
	if err != nil {
		return nil, err
	}
	result := map[string]string{}
	hashes := obj.Fs().Hashes()
	for _, hashType := range hashes.Array() {
		if hashType == hashpkg.None {
			continue
		}
		value, err := obj.Hash(ctx, hashType)
		if err != nil || value == "" {
			continue
		}
		result[strings.ToUpper(fmt.Sprintf("%v", hashType))] = strings.ToUpper(value)
	}
	return result, nil
}

// ObjectInfo 返回对象的基本属性，供属性面板展示。
func ObjectInfo(ctx context.Context, confPath, remotePath string) (map[string]string, error) {
	if err := ensureConfig(confPath); err != nil {
		return nil, err
	}
	_, obj, err := objectOf(ctx, confPath, remotePath)
	if err != nil {
		return nil, err
	}
	info := map[string]string{
		"名称":   obj.Remote(),
		"大小":   fmt.Sprintf("%d", obj.Size()),
		"修改时间": obj.ModTime(ctx).Local().Format("2006-01-02 15:04:05"),
	}
	if typer, ok := obj.(fs.MimeTyper); ok {
		if mime := typer.MimeType(ctx); mime != "" {
			info["MIME 类型"] = mime
		}
	}
	if hashType := obj.Fs().Hashes().GetOne(); hashType != hashpkg.None {
		if value, err := obj.Hash(ctx, hashType); err == nil && value != "" {
			info[strings.ToUpper(fmt.Sprintf("%v", hashType))] = strings.ToUpper(value)
		}
	}
	return info, nil
}
