package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"OssManager/internal/config"
	"OssManager/internal/mount"
	"OssManager/internal/policy"
	"OssManager/internal/rclonefs"
	"OssManager/internal/transfer"
	"OssManager/internal/vault"
)

func driveExists(drive string) bool {
	_, err := os.Stat(drive + `\`)
	return err == nil
}

// runAutotest 是开发期自检：不使用界面，直接验证连接、浏览、策略、挂载与卸载。
func runAutotest() {
	settings := config.LoadSettings()
	if err := vault.Init(config.DataDir()); err != nil {
		logf("autotest vault init err=%v", err)
	}
	if vault.Unlocked() {
		_ = vault.EnsureConfigEncrypted(settings.RcloneConfig)
	}
	ctx := context.Background()
	logf("autotest start conf=%s", settings.RcloneConfig)
	connections, err := config.ListConnections(settings.RcloneConfig)
	if err != nil {
		logf("autotest list connections err=%v", err)
		return
	}
	logf("autotest connections=%d", len(connections))
	for _, external := range mount.CachedExternal() {
		logf("autotest external remote=%s drive=%s pid=%d present=%v", external.Remote, external.Drive, external.PID, mount.DrivePresent(external.Drive))
	}
	probe := NewApp()
	probe.settings = settings
	for _, drive := range probe.LocalDrives() {
		if drive.Kind == "rclone" {
			logf("autotest rclone drive %s label=%s", drive.Root, drive.Label)
		}
	}
	if len(connections) == 0 {
		return
	}
	name := connections[0].Name
	// 支持 --autotest <连接名> 指定连接，便于定位特定连接的挂载问题。
	if len(os.Args) > 2 {
		name = os.Args[2]
	}
	entries, err := rclonefs.List(ctx, settings.RcloneConfig, name+":")
	logf("autotest list %s entries=%d err=%v", name, len(entries), err)
	if len(entries) > 0 {
		bucket := entries[0].Name
		text, err := policy.Get(ctx, settings.RcloneConfig, name, bucket)
		logf("autotest policy %s bytes=%d err=%v", bucket, len(text), err)
	}
	// 传输冒烟（对应 TODO C3）：上传→下载→字节比对→清理。S3 桶根不能直接写文件，
	// 自动钻进列出的第一个桶；其他后端直接在连接根目录验证。
	remoteRoot := name + ":"
	if rclonefs.BucketListRoot(settings.RcloneConfig, name+":") {
		if len(entries) > 0 && entries[0].IsDir {
			remoteRoot = name + ":/" + entries[0].Name
		} else {
			remoteRoot = ""
			logf("autotest transfer skip: %s 是 S3 桶根且列不到可写的桶", name)
		}
	}
	if remoteRoot != "" {
		transferSmoke(ctx, settings.RcloneConfig, remoteRoot)
	}
	manager := mount.NewManager()
	// 挂连接根目录（与生产 mounts.txt 的路径型记录一致），并做进程内 readdir 计数。
	if err := manager.Mount(ctx, settings.RcloneConfig, name+":/", "Z:", mount.Options{}); err != nil {
		logf("autotest mount err=%v", err)
		return
	}
	zed, zerr := os.ReadDir("Z:" + "\\")
	logf("autotest mount ok Z=%v readdir=%d err=%v", driveExists("Z:"), len(zed), zerr)
	if err := manager.Unmount("Z:"); err != nil {
		logf("autotest unmount err=%v", err)
	} else {
		logf("autotest unmount ok Z=%v", driveExists("Z:"))
	}
}

// transferSmoke 全链路传输冒烟：本地临时文件上传到 remoteRoot → 下载回来 → 字节比对 →
// 清理远端测试对象与本地临时目录，不给连接里留垃圾。每步结果独立打日志，返回是否全部通过。
func transferSmoke(ctx context.Context, confPath, remoteRoot string) bool {
	stamp := time.Now().Format("20060102-150405")
	base := "ossmanager-autotest-" + stamp + ".txt"
	remotePath := strings.TrimSuffix(remoteRoot, "/") + "/" + base
	content := []byte("OssManager autotest " + stamp)

	// 本地临时目录承载上传源文件，函数退出时统一清理。
	tmp, err := os.MkdirTemp("", "oss-autotest-*")
	if err != nil {
		logf("autotest transfer prepare err=%v", err)
		return false
	}
	defer os.RemoveAll(tmp)
	src := filepath.Join(tmp, base)
	if err := os.WriteFile(src, content, 0o644); err != nil {
		logf("autotest transfer prepare err=%v", err)
		return false
	}

	// 上传：走与界面右键上传相同的 transfer.Upload 链路。
	if err := transfer.Upload(ctx, confPath, src, remoteRoot); err != nil {
		logf("autotest upload err=%v", err)
		return false
	}
	logf("autotest upload ok remote=%s bytes=%d", remotePath, len(content))

	// 无论后续成败，退出前删除远端测试对象。
	defer func() {
		if err := rclonefs.Delete(ctx, confPath, remotePath, false); err != nil {
			logf("autotest cleanup remote err=%v", err)
		}
	}()

	// 下载回本地并做字节级比对，验证读写闭环内容一致。
	downDir := filepath.Join(tmp, "down")
	local, err := transfer.Download(ctx, confPath, remotePath, downDir)
	if err != nil {
		logf("autotest download err=%v", err)
		return false
	}
	got, err := os.ReadFile(local)
	if err != nil {
		logf("autotest download read err=%v", err)
		return false
	}
	if !bytes.Equal(got, content) {
		logf("autotest roundtrip mismatch want=%d got=%d", len(content), len(got))
		return false
	}
	logf("autotest roundtrip ok bytes=%d", len(got))
	return true
}
