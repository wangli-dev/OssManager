package transfer

import (
	"context"
	"fmt"
	iofs "io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"OssManager/internal/rclonefs"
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
	"github.com/rclone/rclone/fs/operations"
	rsync "github.com/rclone/rclone/fs/sync"
)

var (
	mu         sync.Mutex
	activeConf string
	transfers  int
)

// SetConcurrency 设置传输并发数；0 表示使用 rclone 默认。
func SetConcurrency(value int) {
	mu.Lock()
	transfers = value
	mu.Unlock()
	if value > 0 {
		fs.GetConfig(context.Background()).Transfers = value
	}
}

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

// splitRemote 把 remote:bucket/dir/file 拆成父目录和文件名。
// 根目录下的对象形如 remote:file，没有斜杠，需要按连接名后的冒号切分。
func splitRemote(remotePath string) (string, string) {
	if index := strings.LastIndex(remotePath, "/"); index >= 0 {
		return remotePath[:index], remotePath[index+1:]
	}
	colon := strings.Index(remotePath, ":")
	if colon < 0 || colon == len(remotePath)-1 {
		return remotePath, ""
	}
	return remotePath[:colon+1], remotePath[colon+1:]
}

// CopyRemote 把远程对象复制到另一个远程目录，支持跨连接复制。
func CopyRemote(ctx context.Context, confPath, srcPath, dstDir string) (string, error) {
	task := NewTask(ctx, "copy", baseName(srcPath), srcPath, dstDir)
	return CopyRemoteTask(task, confPath, srcPath, dstDir)
}

// CopyRemoteTask 在已登记的任务上执行远程复制。
func CopyRemoteTask(task *Task, confPath, srcPath, dstDir string) (string, error) {
	if err := ensureConfig(confPath); err != nil {
		task.Finish(err)
		return "", err
	}
	parent, name := splitRemote(srcPath)
	if name == "" {
		err := os.ErrInvalid
		task.Finish(err)
		return "", err
	}
	srcFs, err := rclonefs.NewFs(task.Context(), confPath, parent)
	if err != nil {
		task.Finish(err)
		return "", err
	}
	srcObj, err := srcFs.NewObject(task.Context(), name)
	if err != nil {
		task.Finish(err)
		return "", err
	}
	task.SetTotal(srcObj.Size())
	dstFs, err := rclonefs.NewFs(task.Context(), confPath, dstDir)
	if err != nil {
		task.Finish(err)
		return "", err
	}
	if _, err := operations.Copy(task.Context(), dstFs, nil, name, srcObj); err != nil {
		task.Finish(err)
		return "", err
	}
	task.Finish(nil)
	return dstDir + "/" + name, nil
}

// Download 把远程对象下载到本地目录，返回本地完整路径。
func Download(ctx context.Context, confPath, remotePath, localDir string) (string, error) {
	if err := ensureConfig(confPath); err != nil {
		return "", err
	}
	parent, name := splitRemote(remotePath)
	if name == "" {
		return "", os.ErrInvalid
	}
	srcFs, err := rclonefs.NewFs(ctx, confPath, parent)
	if err != nil {
		return "", err
	}
	srcObj, err := srcFs.NewObject(ctx, name)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		return "", err
	}
	dstFs, err := fs.NewFs(ctx, localDir)
	if err != nil {
		return "", err
	}
	if _, err := operations.Copy(ctx, dstFs, nil, name, countingObject{Object: srcObj, counter: &downBytes}); err != nil {
		return "", err
	}
	return filepath.Join(localDir, name), nil
}

// Upload 把本地文件上传到远程目录，并登记传输任务。
func Upload(ctx context.Context, confPath, localPath, remoteDir string) error {
	task := NewTask(ctx, "upload", baseName(localPath), localPath, remoteDir)
	return UploadTask(task, confPath, localPath, remoteDir)
}

// UploadTask 在已登记的任务上上传单个文件。
func UploadTask(task *Task, confPath, localPath, remoteDir string) error {
	if err := ensureConfig(confPath); err != nil {
		task.Finish(err)
		return err
	}
	if rclonefs.BucketListRoot(confPath, remoteDir) {
		err := fmt.Errorf("S3 连接 %s 的根目录是桶列表，不能直接上传文件，请先进入某个桶再上传", rclonefs.RemoteName(remoteDir))
		task.Finish(err)
		return err
	}
	if info, err := os.Stat(localPath); err == nil && !info.IsDir() {
		task.SetTotal(info.Size())
	}
	if err := uploadFile(task, confPath, localPath, remoteDir, filepath.Base(localPath)); err != nil {
		task.Finish(err)
		return err
	}
	task.Finish(nil)
	return nil
}

// UploadNamed 以指定远程文件名上传，用于同名冲突时自动重命名。
func UploadNamed(ctx context.Context, confPath, localPath, remoteDir, remoteName string) error {
	task := NewTask(ctx, "upload", remoteName, localPath, remoteDir)
	return UploadNamedTask(task, confPath, localPath, remoteDir, remoteName)
}

// UploadNamedTask 在已登记的任务上以指定名称上传。
func UploadNamedTask(task *Task, confPath, localPath, remoteDir, remoteName string) error {
	if err := ensureConfig(confPath); err != nil {
		task.Finish(err)
		return err
	}
	if rclonefs.BucketListRoot(confPath, remoteDir) {
		err := fmt.Errorf("S3 连接 %s 的根目录是桶列表，不能直接上传文件，请先进入某个桶再上传", rclonefs.RemoteName(remoteDir))
		task.Finish(err)
		return err
	}
	if info, err := os.Stat(localPath); err == nil && !info.IsDir() {
		task.SetTotal(info.Size())
	}
	if err := uploadFile(task, confPath, localPath, remoteDir, remoteName); err != nil {
		task.Finish(err)
		return err
	}
	task.Finish(nil)
	return nil
}

// uploadFile 是上传的实际执行部分，不负责结束任务，便于目录上传复用同一任务。
func uploadFile(task *Task, confPath, localPath, remoteDir, remoteName string) error {
	srcFs, err := fs.NewFs(task.Context(), filepath.Dir(localPath))
	if err != nil {
		return err
	}
	srcObj, err := srcFs.NewObject(task.Context(), filepath.Base(localPath))
	if err != nil {
		return err
	}
	dstFs, err := rclonefs.NewFs(task.Context(), confPath, remoteDir)
	if err != nil {
		return err
	}
	activeUploads.Add(1)
	defer activeUploads.Add(-1)
	wrapped := taskObject{Object: srcObj, task: task, counter: &upBytes}
	_, err = operations.Copy(task.Context(), dstFs, nil, remoteName, wrapped)
	return err
}

// FolderTarget 返回上传目录时在 remoteRoot 下使用的目标目录：保留目录本身的名字，
// 避免把目录里的内容平铺到目标目录。
func FolderTarget(remoteRoot, localDir string) string {
	return strings.TrimSuffix(remoteRoot, "/") + "/" + filepath.Base(filepath.Clean(localDir))
}

// UploadFolder 递归上传本地目录，在 remoteRoot 下建同名目录并保留相对结构。
func UploadFolder(ctx context.Context, confPath, localDir, remoteRoot string) error {
	task := NewTask(ctx, "uploadDir", baseName(localDir), localDir, remoteRoot)
	return UploadFolderTask(task, confPath, localDir, remoteRoot)
}

// UploadFolderTask 在已登记的任务上递归上传本地目录。
func UploadFolderTask(task *Task, confPath, localDir, remoteRoot string) error {
	return uploadFolderTask(task, confPath, localDir, remoteRoot, FolderTarget(remoteRoot, localDir))
}

// UploadFolderNamed 以指定远程目录名上传本地目录，用于目录同名冲突时重命名。
func UploadFolderNamed(ctx context.Context, confPath, localDir, remoteRoot, folderName string) error {
	task := NewTask(ctx, "uploadDir", folderName, localDir, remoteRoot)
	root := strings.TrimSuffix(remoteRoot, "/") + "/" + folderName
	return uploadFolderTask(task, confPath, localDir, remoteRoot, root)
}

func uploadFolderTask(task *Task, confPath, localDir, remoteRoot, root string) error {
	if err := ensureConfig(confPath); err != nil {
		task.Finish(err)
		return err
	}
	if rclonefs.BucketListRoot(confPath, remoteRoot) {
		err := fmt.Errorf("S3 连接 %s 的根目录是桶列表，不能直接上传文件夹，请先进入某个桶再上传", rclonefs.RemoteName(remoteRoot))
		task.Finish(err)
		return err
	}
	// 先统计本地目录总大小，让传输中心显示可用的进度。
	var total int64
	_ = filepath.WalkDir(localDir, func(path string, entry iofs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			if info, statErr := entry.Info(); statErr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	task.SetTotal(total)
	err := filepath.WalkDir(localDir, func(path string, entry iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if err := task.Context().Err(); err != nil {
			return err
		}
		relative, relErr := filepath.Rel(localDir, path)
		if relErr != nil {
			return relErr
		}
		sub := filepath.ToSlash(filepath.Dir(relative))
		target := root
		if sub != "." && sub != "" {
			target = strings.TrimSuffix(root, "/") + "/" + sub
		}
		return uploadFile(task, confPath, path, target, filepath.Base(path))
	})
	task.Finish(err)
	return err
}

// CopyRemoteDir 把远程目录整体复制到另一个远程目录下（保留目录名），返回目标目录。
func CopyRemoteDir(ctx context.Context, confPath, srcDir, dstRoot string) (string, error) {
	task := NewTask(ctx, "copyDir", baseName(srcDir), srcDir, dstRoot)
	return CopyRemoteDirTask(task, confPath, srcDir, dstRoot)
}

// CopyRemoteDirTask 在已登记的任务上复制远程目录。
func CopyRemoteDirTask(task *Task, confPath, srcDir, dstRoot string) (string, error) {
	if err := ensureConfig(confPath); err != nil {
		task.Finish(err)
		return "", err
	}
	if rclonefs.BucketListRoot(confPath, dstRoot) {
		err := fmt.Errorf("S3 连接 %s 的根目录是桶列表，不能直接复制到根目录，请先进入某个桶", rclonefs.RemoteName(dstRoot))
		task.Finish(err)
		return "", err
	}
	source := strings.TrimRight(strings.TrimSpace(srcDir), "/")
	name := source
	if index := strings.LastIndex(source, "/"); index >= 0 {
		name = source[index+1:]
	} else if index := strings.Index(source, ":"); index >= 0 {
		name = source[index+1:]
	}
	// 连接根目录或桶本身也能整体复制，名称取最后一段。
	name = strings.TrimSpace(name)
	if name == "" {
		err := fmt.Errorf("请选择要复制的目录")
		task.Finish(err)
		return "", err
	}
	target := strings.TrimSuffix(strings.TrimSpace(dstRoot), "/") + "/" + name
	srcFs, err := rclonefs.NewFs(task.Context(), confPath, source)
	if err != nil {
		task.Finish(err)
		return "", err
	}
	dstFs, err := rclonefs.NewFs(task.Context(), confPath, target)
	if err != nil {
		task.Finish(err)
		return "", err
	}
	if err := rsync.CopyDir(task.Context(), dstFs, srcFs, false); err != nil {
		task.Finish(err)
		return "", err
	}
	task.Finish(nil)
	return target, nil
}
