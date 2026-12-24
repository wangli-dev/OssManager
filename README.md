# OssManager

基于 Go + [Wails](https://wails.io/) 与内置对象存储内核（[rclone](https://rclone.org/) 库）的 Windows OSS / S3 / MinIO 连接管理器。

用桌面界面管理对象存储连接，把连接挂载成本地盘符，并浏览、下载、上传、导入导出连接，无需命令行工具。

## 功能

- 连接管理：左上角「新建连接」、编辑、删除、测试；类型包含 S3 / MinIO / 阿里云 OSS、WebDAV、FTP / SFTP、Azure Blob、Backblaze B2、OpenStack Swift 与网络共享（SMB / UNC）；S3 提供常用服务商预设（AWS、腾讯 COS、华为 OBS、七牛、R2、Wasabi、B2 S3 等），SFTP 支持密码、私钥与 ssh-agent；名称用于界面显示，连接标识保持不变；新建/编辑时可先「测试连接」验证参数，密钥支持显示/隐藏
- 凭据加密：连接配置默认以 rclone 兼容格式加密保存，配置密码由 Windows DPAPI 保护；可在设置中启用主密码（默认关闭），启用后打开程序需输入主密码，后台挂载在主界面解锁后恢复；连接右键可查看、解密显示和复制账号/密钥
- 连接列表：此电脑与已映射网络共享和 OSS 连接统一显示，不展示随页签变化的文件路径；支持按名称/类型搜索、自定义分组（分组可展开收起）；单击不勾选，Ctrl 点击切换勾选、Shift 点击连选，双击打开；支持收起（收起后顶部显示连接下拉与展开按钮）、拖拽排序；网络共享可改盘符、名称或断开映射
- 复制配置：连接右键可查看凭据、复制连接地址或含密钥的连接配置；「更多」菜单可复制全部连接配置（含密钥，剪贴板注意清理）
- 目录收藏：路径栏星标一键收藏当前目录，连接栏底部是可展开/收起的收藏抽屉，顶部「收藏夹」菜单可快速打开；目录树每行右侧也有收藏星标
- 多页签：远程连接、此电脑与网络共享都以页签打开，各自保留路径与列表状态；页签可拖动排序，关闭按钮悬停变红，右键或中键可关闭，并支持关闭其他与关闭全部；切换页签会回到之前的目录
- 桶与文件浏览：双击目录进入、双击文件在线预览；修改时间按本机时区显示；关键字筛选、类型筛选、递归搜索、点表头排序、列宽按内容自适应（放不下时横向滚动）；大目录按服务端分页加载（S3 类连接只取当前页，其余条目点「加载更多」继续取）；仅复选框改变勾选，Ctrl/Shift 点击行可自动勾选，支持远程批量下载、复制与删除，删除前弹窗确认
- 键盘操作：方向键移动焦点，Enter 打开/预览，Space 预览，F2 重命名，Delete 删除，Ctrl+A 全选，Ctrl+F 筛选/搜索，Ctrl+L 编辑路径，F5 刷新，Ctrl+Shift+N 新建目录
- 批量操作：远程多选下载、复制、移动、删除；远程文件支持校验和查看；分享链接记录可按原有效期重新生成
- 目录树：路径栏左侧按钮展开目录树，按需加载子目录，点击节点直接跳转；缩进紧凑、宽度可拖动，与文件列表无缝贴合；此电脑默认打开用户目录
- 路径栏：面包屑包含根目录，层级过多时省略中间部分（点「…」可展开）；点击地址栏直接进入编辑并全选，右键可复制地址
- 目录占用：顶部「统计占用」一键开关自动统计，延迟与间隔可在设置中配置（默认关闭）
- 盘符挂载：基于内置挂载引擎与 WinFsp；新建/编辑连接时可选择盘符与磁盘名称，填写即自动挂载；首次挂载后自动记录，启动时恢复；可在资源管理器等文件管理器中覆盖、追加、边写边读与删除文件，并保留文件修改时间
- 挂载写入：通过盘符写入的文件先进本地缓存（缓存目录下的 `vfs`，受缓存上限与保留时长约束），关闭后后台上传；卸载时等待上传收尾，未传完的部分在下次挂载时续传；盘符上的文件对所有者之外的权限限制已放开，写入方式可在设置中切换（默认「先写本地缓存再上传」）
- 挂载形态：盘符默认以网络驱动器方式挂载，显示在「此电脑」的「网络位置」下，名称为磁盘名称；系统与 Pulse、资源管理器等文件管理器对网络驱动器不使用回收站，按 Delete 即永久删除。对象存储提供不了回收站，所以关闭该方式改回固定磁盘后，文件管理器里的删除会因无法移入回收站而失败（只能用 Shift+Delete 或在本程序里删除）；该设置对之后新挂载的盘符生效
- 后台挂载进程：挂载由独立后台进程维护，关闭主窗口后盘符仍然可用；设置中可开启「开机自动启动后台挂载服务」；后台进程无界面，仅在实际挂载期间驻留，库日志写入 `mount-rclone.log`；主界面里上传、删除、改名后会通知盘符刷新目录列表
- 传输：多选上传、多选下载；「复制到」统一选择目标连接与目录（已打开页签默认当前目录，未打开连接默认根目录），支持远程↔远程、远程↔此电脑；支持单文件多线程分片下载（线程数可配置）；同一文件传到同一目录且尚未完成时不重复排队
- 传输中心：上传、下载、复制与目录传输统一登记进度、速度与结果；可暂停、继续、取消、失败重试、失败自动重试（次数可配置），下载支持断点续传；任务状态持久化，程序重启后可继续未完成项；上传前检查同名文件并可选择覆盖/跳过/重命名，完成后写入传输记录并按设置发送 Windows 通知
- 传输速度：顶部实时显示上传/下载速度
- 传输记录：常驻顶部入口、固定高度、右上角可关闭；有传输进行时入口按钮显示进行中的数量；可一键在对应连接中打开并定位到文件
- 拖拽：在应用内拖到其他页签或此电脑完成复制/上传，也可拖到资源管理器复制落盘（设置中切换）
- 在线预览：图片、文本、PDF 与音视频在应用内打开，下方显示大小、类型、路径及图片尺寸/媒体时长；较大的文件可回退到系统程序
- 挂载状态：连接栏显示挂载失败标记，右键可查看盘符、状态与失败原因
- 自动更新：启动后自动检查并在后台下载新版本，右上角出现「重启安装」按钮；安装前展示该版本的更新说明，确认后自动替换并重启
- 权限：读取与编辑 Bucket Policy，显示 ACL 摘要
- S3 工具：对象元数据、标签、Content-Type 等 HTTP 头、存储类修改、访问权限（ACL 设为私有/公共只读），归档对象恢复，桶版本控制开关、历史版本浏览/恢复/删除；桶管理对话框可配置生命周期规则、CORS、静态网站托管、默认加密、对象锁与跨桶复制；下载链接有效期可在 1–168 小时之间选择
- 迁移：连接信息 JSON 导入导出（可选包含账号与密钥）；设置、连接配置与挂载记录的配置包导出导入
- 阿里云 OSS：自动识别 bucket 实际地域并切换端点，跨地域桶也能打开
- 界面：明暗双主题、无边框窗口（顶部应用栏兼作标题栏，含最小化/最大化/关闭）、顶部运行入口、右键菜单分组、斑马纹列表、状态栏信息、运行日志查看
- 单实例：重复启动会激活已有窗口

## 环境要求

- Windows 10 / 11（64 位）
- WebView2 Runtime（Windows 10/11 通常自带；缺失时程序启动会提示自动安装）
- Go 1.26+
- Node.js 18+（构建前端）
- Wails CLI：`go install github.com/wailsapp/wails/v2/cmd/wails@v2.17.1`
- CGO 编译器（MinGW-w64 gcc）
- WinFsp 运行时，挂载还需要 WinFsp SDK（`inc/fuse`、`lib/winfsp-x64.lib`）

## 构建

```cmd
cd frontend
npm install
npm run build

set CGO_ENABLED=1
set CGO_CFLAGS=-I<winfsp-sdk>\inc\fuse
set CGO_LDFLAGS=-L<winfsp-sdk>\lib -lwinfsp-x64
wails build -m -skipbindings -tags cmount -platform windows/amd64 -o OssManager.exe
```

产物在 `build\bin\OssManager.exe`。`-m` 跳过 `go mod tidy`，`-skipbindings` 使用仓库内已提交的前端绑定；运行时绑定由 Wails 反射生成。

## 自动构建与发布

`.github/workflows/build.yml` 在 Windows runner 上自动完成依赖安装、WinFsp SDK 解包、CGO 构建与产物上传：

- 手动触发：Actions → 构建与发布 → Run workflow
- 发布：推送 `v*` 标签会自动创建 Release 并附带 `OssManager.exe`


## 开发自检

```cmd
OssManager.exe --autotest
```

不使用界面，直接验证连接列表、浏览、策略读取、挂载与卸载，结果写入数据目录下的 `logs\go.log`（默认 `%LOCALAPPDATA%\OssManager\logs\go.log`）。

## 配置

设置、`ossManage.conf`、`vault.json` 与运行时目录默认保存在用户数据目录 `%LOCALAPPDATA%\OssManager`，exe 所在目录只保留程序本身。旧便携版放在 exe 同目录的数据会在升级后首次启动时自动迁入用户目录（保留较新的配置；用户修改过的连接配置与缓存目录路径直接沿用）；首次启动会自动创建空的 `ossManage.conf`。旧版默认的 `%APPDATA%\rclone\rclone.conf` 会自动复制为数据目录下的 `ossManage.conf`，用户自行指定的其它配置路径直接使用。主要字段：

- `rcloneConfig`：连接配置文件路径（默认 `%LOCALAPPDATA%\OssManager\ossManage.conf`）；文件默认加密保存，`vault.json` 保存本机凭据保护信息，请不要单独拷贝 `ossManage.conf` 到其他电脑
- `fileManager`：打开目录使用的文件管理器，留空自动探测 Pulse / Directory Opus
- 设置里的连接配置文件、文件管理器、缓存目录与默认下载目录都带「选择」按钮，可直接用系统对话框选取文件或文件夹
- `theme`：`light` 或 `dark`
- `cacheDirectory`、`dirCacheTime`、`vfsCacheMaxSize`、`vfsCacheMaxAge`、`bufferSize`：挂载缓存参数
- `maxConcurrentTransfers`：并发传输文件数；`downloadStreams`：单文件分片下载线程数（1 为不分片）
- `downloadDirectory`：默认下载目录；`dragMode`：`panes`（在应用内拖到页签/此电脑）或 `shell`（拖到资源管理器）
- `autoSizeEnabled`、`autoSizeDelay`、`autoSizeInterval`：目录占用自动统计的开关、延迟与间隔
- `autoUpdate`：启动后自动检查更新并在后台下载（默认开启）；关闭后仍可在设置里手动检查
- `startupView`：启动时显示首页还是上次关闭时的画面（默认首页）；选「上次关闭时的画面」时，窗口一出现就是上次的页签与路径，目录内容在后台读取
- `mountCacheMode`：盘符写入缓存模式（`off`、`minimal`、`writes`、`full`，默认 `writes`）；`mountNetworkMode`：盘符是否以网络驱动器方式挂载（默认开启），对之后新挂载的盘符生效
- `autoStart`：登录 Windows 时自动启动后台挂载进程（不显示主窗口），可在设置中开启
- `notifications`：传输完成或失败时发送 Windows 通知（默认开启）
- `transferRetries`：失败传输自动重试次数（0 表示不自动重试）
- 运行日志：`logs\go.log` 与 `logs\rclone-lib.log` 超过 2MB / 5MB 时在启动阶段自动轮转为 `.1`，避免长期运行占用空间；轮转文件超过 7 天自动删除
- 挂载日志：`logs\mount-rclone.log` 只记录实际的上传、删除、缓存变化与挂载事件；缓存空闲时每分钟的统计、每次挂载的一次性提示等已知无害的日志行不写入
- 主窗口尺寸：保存在 `data\window.json`，启动时直接按上次的尺寸创建窗口；旧版本记在应用内存储里的尺寸在首次启动时自动迁移
- 运行时文件：挂载记录、传输与下载记录、窗口尺寸等写入 `data\`；预览、拖拽与挂载缓存写入 `cache\`，其中预览缓存超过 7 天自动删除；日志写入 `logs\`（均位于 `%LOCALAPPDATA%\OssManager` 下）。旧版本散落在数据目录或 exe 目录的文件在升级后首次启动时自动迁移归类
- 凭据：首次启动会创建 `vault.json` 并把已有明文 `ossManage.conf` 转为加密格式；配置包导出时会解密连接配置，换机导入后在本机重新加密。启用主密码后，后台挂载服务需要先打开主界面解锁；忘记主密码只能删除 `vault.json` 后重新添加连接

## 分发方式

单个 `OssManager.exe` 可放在任意目录运行（无需写权限），配置与运行数据默认写入 `%LOCALAPPDATA%\OssManager`：`settings.json`、`ossManage.conf`、`vault.json` 与 `logs`、`data`、`cache` 子目录。首次启动自动创建空 `ossManage.conf`；旧便携版放在 exe 同目录的数据会自动迁入用户目录，exe 所在目录保持干净。自动更新会替换原位置的 exe，建议放在用户可写目录。如需开始菜单快捷方式与卸载项，可后续再提供 Inno Setup 安装包。


## 目录结构

```
app.go                 Wails 绑定的后端接口
main.go / daemon.go    程序入口与 --mount-daemon 后台挂载进程
internal/config        设置、连接配置文件解析、挂载记录与排序
internal/remote        连接增删改
internal/rclonefs      列桶与目录（内置内核）
internal/rclonefs/region.go 阿里云跨地域 bucket 端点自动切换
internal/mount         挂载与卸载（cgofuse + WinFsp）
internal/transfer      上传与下载
internal/policy        Bucket Policy 与 ACL
internal/s3ops         对象元数据、标签、存储类与版本
internal/vault         连接配置加密与主密码
internal/notify        Windows 系统通知
internal/clipboard     系统剪贴板文件复制与读取
internal/connjson      JSON 导入导出
internal/filemanager   Pulse / Directory Opus 集成
internal/singleinstance 单实例
frontend               Wails 前端（Vite + 原生 JS）
```

## 许可

本项目使用 [MIT](LICENSE) 许可。程序静态链接了 rclone（MIT）等第三方组件，许可均与本项目兼容；分发二进制时请保留 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) 中的声明。
