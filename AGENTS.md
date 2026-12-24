# AGENTS.md

本文件供 AI 编程代理（pi / Codex / Cursor 等）在本仓库工作时自动读取。

## 项目概述

OssManager：基于 Go + Wails v2 + 内置 rclone 内核的 Windows OSS / S3 / MinIO 连接管理器（桌面 GUI）。可管理对象存储连接、挂载为本地盘符（WinFsp）、浏览/上传/下载、Bucket Policy 管理、JSON 导入导出。单 exe 分发，数据默认写入用户目录 `%LOCALAPPDATA%\OssManager`（`settings.json`、`ossManage.conf`、`vault.json`），日志、运行时记录与缓存分别放在其下 `logs`、`data`、`cache` 子目录；旧版 exe 同目录的数据在启动时自动迁移。

- 技术栈：Go 1.26 + Wails v2.17.1 + rclone v1.76.0（作为库静态链接）+ cgofuse/WinFsp；前端 Vite 7 + 原生 JS（无框架）
- 运行平台：仅 Windows 10/11 amd64，构建需 CGO（MinGW-w64 gcc）+ WinFsp SDK
- 上游：`origin` = github.com/wangli-dev/OssManager；本地 `main` = 上游 main + 本地增强 commit（详见下方「Git 约定」）

## 常用命令

```powershell
# 一键构建（前端 build → wails build → 校验 exe 内嵌前端版本），加 -Deploy 则构建后覆盖部署（脚本内配置目标目录，自动备份保留最近 3 份）
powershell -ExecutionPolicy Bypass -File scripts\build.ps1 [-Deploy]

# Go 测试
go test ./...

# 冒烟自检（无界面，验证连接列表/浏览/策略/挂载/卸载，结果写数据目录 logs\go.log）
.\OssManager.exe --autotest            # 默认连接
.\OssManager.exe --autotest <连接名>   # 指定连接

# 前端单独开发调试
cd frontend; npm install; npm run dev
```

- 构建依赖 CGO 编译器（MinGW-w64 gcc）与 WinFsp SDK（`inc/fuse` 头文件 + `winfsp-x64.lib`），SDK 路径在 build.ps1 内以 CGO_CFLAGS/CGO_LDFLAGS 设置，环境要求详见 README
- 手工构建命令见 README「构建」节；必须带 `-tags cmount`

## 架构要点

- `main.go`：入口，按 `os.Args[1]` 分流三种模式：`--autotest`（开发自检）、`--mount-daemon`（后台挂载进程）、正常启动 Wails 界面（单实例互斥）
- `app.go`：Wails 绑定层，`App` 结构体的导出方法即前端可调用接口；前端运行时经 `window.go.main.App` 调用，`frontend/wailsjs/` 仅为 IDE 类型提示，漂移不影响功能
- `daemon.go`：后台挂载进程，与主程序同 exe，轮询 `mounts.txt` 维护盘符；主窗口关闭后盘符仍可用；独立互斥体可与主程序共存
- `internal/` 包职责：
  - `config` 设置/连接配置解析/挂载记录 · `remote` 连接增删改 · `rclonefs` 列桶列目录（含阿里云跨地域端点切换 region.go）
  - `mount` 挂载卸载（cgofuse + WinFsp）· `transfer` 上传下载 · `policy` Bucket Policy/ACL
  - `clipboard` 剪贴板文件 · `connjson` JSON 导入导出 · `filemanager` Pulse/DirectoryOpus 集成
  - `shelldrag` 拖拽导出到资源管理器 · `singleinstance` 单实例 · `bundle`/`download`/`local` 辅助
- `frontend/`：Vite + 原生 JS；前端构建产物 `frontend/dist` 被 `go:embed` 打进 exe

## 构建与已知坑

- `wails build -s` 不会重建 `frontend/dist`，直接构建会把旧界面打进 exe —— 必须先 `npm run build`（build.ps1 已处理并校验内嵌 `index-*.js`）
- 运行中的 OssManager 进程占用 exe 会导致构建报 "Cannot create a file when that file exists"，先结束进程再构建
- `wails generate module` 在 Windows + cmount 下报错，无法自动再生 bindings；只做提醒不阻塞（build.ps1 有漂移检测）
- 日志轮转：`logs\go.log` >2MB、`logs\rclone-lib.log` >5MB 启动时轮转为 `.1`，超过 7 天的轮转文件自动删除
- `settings.json` ACL 已收紧（仅 SYSTEM + 当前用户），改配置读写逻辑时勿破坏
- 部署后须经 explorer 代理启动（`Start-Process explorer.exe -ArgumentList '...\OssManager.exe'`），盘符才在资源管理器可见
- 本地挂载增强：后台 daemon 并行挂载（原上游串行），改动挂载逻辑时注意 daemon.go 与 internal/mount 两处

## 代码风格与约定

- 注释、commit message、文档一律中文；关键点位必须有中文注释
- commit 遵循 `<类型>(<范围>): 摘要` + 分条「详细变更说明」格式（参考 `git log` 既有提交：修复/加固/新增/测试/工程）
- 外科手术式修改：只改完成当前任务必须改的代码，匹配既有命名与风格；不做顺手重构
- 改动后验证闭环：`go test ./...` + 涉及界面的改动跑 `scripts\build.ps1` + `--autotest` 冒烟

## Git 约定

- 本地 `main` = 上游 `origin/main` 基线 + 本地增强 commit；同步上游用 `git rebase origin/main`，冲突时取上游版后手工重放本地逻辑
- 历史快照分支：`v1.4.0-local`（旧基线）、`local-drag-work`
- 自动更新兼容：本地版本号需大于上游已发布 latest，否则 `autoUpdate` 会拉上游版本覆盖本地增强；上游发新版后需确认 HasUpdate 行为
- 默认不主动 push；如需 push 先与用户确认目标远端
