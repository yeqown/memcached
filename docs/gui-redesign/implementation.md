# 构建迁移与测试计划

[返回设计提案](./README.md) · [功能与验证清单](./capabilities.md)

## 当前实现与验证记录

| 项目 | 本次结果 |
| --- | --- |
| 窗口与构建 | Wails v3.2.0 的 `NewFluidUIWindow` 和 `project.native`。移除 v2、前端资源、JS 绑定及 Node 构建步骤。macOS 包通过 `otool -L` 仍可见系统 WebKit 依赖，应用没有创建页面或提供 WebView 回退 |
| 客户端与 GUI | Go 1.26 下两个模块的 `go vet` 与 `go test -race` 通过。GUI 另测 `GOWORK=off`。客户端新增 `WithDialContext`，修复普通值和 Meta 值的长度读取、`mn` 请求及 W/X/Z 标记 |
| 服务端 | 使用 Memcached 1.6.37 测试单节点和双节点，覆盖 23 个缓存方法。清空操作仅在单独启动的私有 Unix socket 实例上执行，同时验证 `-Y` 认证。调参、停服和所有托管服务组合未做实机验收 |
| 交互回归 | 真实实例验证单键与多键切换、重复键和未命中、筛选后按原节点读值、两种扫描结束标记。布局测试核对设置与状态栏等高，曲线测试覆盖并行采样时间差与断点 |
| 窗口层级 | macOS 主窗口使用普通层级。在独立副本运行 `make gui-dev`，通过窗口 API 在两块 2× 屏幕间移动并调整大小，4 轮往返未崩溃。测试中主动升至浮动层级 3，失焦后回到 0。用独立进程创建重叠窗口，确认另一个应用排在前面。未稳定复现最初报告的持续遮挡 |
| macOS | Apple M2 的 Metal 硬件渲染已验证，覆盖浅色、深色和窄窗。已处理首次布局前读取表格列宽以及无焦点时原生辅助功能调用递归的问题。已读取原生菜单和表单焦点。快捷键行为由 FluidUI 测试覆盖，仍需系统级、输入法与 VoiceOver 验收 |
| 打包 | macOS arm64 和 amd64 构建及本地临时签名校验通过。Windows amd64 与 Linux amd64 仅交叉编译，Linux 使用 purego。其余平台安装、默认 Linux cgo 运行、缩放、性能分位数、Developer ID 签名和公证尚未验证 |

**已知边界**　密码只在会话内使用。TLS 和认证仅适用于静态流式连接，TLS 要求 TCP。命令一律等待确认，暂未启用静默写入。查询补全可使用会话内的历史键，不向外导出遥测。窗口记忆尺寸和侧栏宽度。部分技术字段和错误提示保留英文，部分视图切换会重置选区或滚动位置。JSON 树限制为 64 KiB、2,000 个节点和 48 层嵌套，超过限制仍可查看源内容。多键查询每项最多保留 1 KiB 预览，双击会重新读取。键浏览单次最多接收 10,000 行，仅支持普通文本键。

下文保留总体迁移计划，供后续平台验收对照。

## 1. 先验证 FluidUI 的边界

[v3.2.0 发布说明](https://github.com/wailsapp/wails/releases/tag/v3.2.0)将 FluidUI 和 Constructor 列为可选实验功能。Wails 仍支持 WebView。这里选择 [FluidUI](https://github.com/wailsapp/wails/blob/v3.2.0/docs/mpress/content/experimental/fluidui/index.md) 的 Go 组件路线，独立固定 CLI 与 Go 模块版本，升级时同时复跑交互和打包检查。

- **入口**　参照[官方分栏示例](https://github.com/wailsapp/wails/blob/v3.2.0/v3/examples/fluidui-list-detail/main.go)，用 `application.New`、`app.Window.NewFluidUIWindow`、`window.Content` 和 `fluidui.Element`。在 `wails.yaml` 设置 `project.native: true`，使用 Wake。只引用公开包。应用代码不创建 WebView、浏览器子控件、资源服务器或 JS 绑定。
- **构建**　保留 Go 1.26 工作区。安装 `go install github.com/wailsapp/wails/v3/cmd/wails3@v3.2.0`。原型从 `fluid-starter` 取最小配置，放在独立临时目录验证，避免覆盖现有模块。运行 `wails3 doctor` 和 `wails3 build --plan` 检查实际依赖、环境与生成物。
- **依赖边界**　目标是应用开发、测试、打包均不依赖 Node/npm，不加载页面或执行前端脚本。Wails 共享模块中可能仍包含 Web 相关包名。将应用层依赖、系统动态库、实际创建的窗口与进程分别列入验收记录。

| 平台 | 需要在 M0 取得的证据 |
| --- | --- |
| macOS arm64 / amd64 | 使用 Xcode 命令行工具构建。验证 Metal 硬件渲染、Retina 与外接屏切换、系统菜单、输入法、VoiceOver 和关闭最后一个窗口的行为。macOS 需要可用 GPU |
| Windows amd64 | 验证 D3D11、125% / 150% / 200% 缩放、微软拼音、Narrator、系统快捷键、窗口吸附及无应用 WebView2 实例 |
| Linux amd64 | 旧 CI 使用 Ubuntu 22.04、GTK 3 和 WebKitGTK 4.0。按官方文档先在支持 GTK 4、WebKitGTK 6.0 的环境验证默认 cgo 构建，再对照 `CGO_ENABLED=0` 构建。用 `ldd`、运行时加载记录及干净桌面启动验证系统依赖。分别测 Wayland、X11、输入法和 Orca |

Windows、Linux 无 GPU 时单独测试显式启用 `WAILS_FLUIDUI_SOFTWARE=1`，在结果中标明软件渲染。不能用它替代硬件验收。若无法消除某个平台的系统 WebKit 依赖，应记录具体库及影响，继续验证原生后端，不能宣称已实现零 WebKit 依赖。

依据为 v3.2.0 的[安装说明](https://github.com/wailsapp/wails/blob/v3.2.0/docs/mpress/content/experimental/fluidui/install.md)、[构建说明](https://github.com/wailsapp/wails/blob/v3.2.0/docs/mpress/content/experimental/fluidui/build.md)、[宿主能力表](https://github.com/wailsapp/wails/blob/v3.2.0/v3/internal/fluidui/docs/host-capabilities.md)和[已知限制](https://github.com/wailsapp/wails/blob/v3.2.0/docs/mpress/content/experimental/fluidui/what-to-expect.md)。

## 2. Go 模块中的职责

| 建议位置 | 职责 |
| --- | --- |
| `cmd/gui/main.go` | 建立应用、菜单、窗口与退出流程，装配依赖。取代现有 `app.go` 中仅保存 Wails 上下文的壳 |
| `cmd/gui/internal/ui` | FluidUI 组件、窗口和系统菜单、主题、快捷键、对话框、无障碍标签。按查询、服务器监控和设置组织页面 |
| `cmd/gui/internal/ui` 中的 `state` | 保存连接选择、请求编号、草稿和选区、确认范围、当前状态。菜单、右键和键盘共用同一动作与可用性判断 |
| `cmd/gui/service` | 重用已有配置模型和操作测试，拆开配置读写、会话和命令执行。直接使用 Go 参数、字节、结构化结果和错误，去掉为 JS 设计的字符串结果封装 |
| 根客户端模块 | 负责路由、协议编解码、压缩和传输。需要补齐的通用协议能力独立提交和测试，GUI 不复制协议解析器。扩展优先另设可选接口，避免破坏已有 `Client` 实现 |

### 运行和数据边界

1. **绑定与任务**　用稳定 ID、Property 和 Computed 保持输入、选择和分栏状态。按[事件模型](https://github.com/wailsapp/wails/blob/v3.2.0/docs/mpress/content/experimental/fluidui/events.md)，输入回调只做快速操作。窗口 `Do` 队列串行，批量读取、文件处理、采样和流式任务放入受控后台任务。通过属性或 `ui.Post` 更新窗口。
2. **会话**　每次切换创建新会话编号和可取消上下文。先在锁外验证新连接，成功再替换。结果携带会话和请求编号，过时结果丢弃。断开或退出时先停止派发，取消轮询和任务，关闭流、客户端及其资源。客户端 `Close` 不等待所有已借出的请求完成，界面应有界等待并忽略迟到回调。
3. **目标地址**　优先从本地请求 span 中关联选中地址，不把推测当实测。每节点统计通过受限、复用且随成员移除而关闭的单地址客户端获取。编辑写回固定到原节点并复核路由。从键浏览打开值时使用扫描时选定的节点。
4. **类型和错误**　值保留字节，元数据带可用性，保留完整 64 位数值。分类处理 `ErrNotFound`、`ErrExists`、`ErrNotStored`、`ErrNoEligibleNodes`、取消、超时、解码失败和服务端错误。写出后未获确认与请求未发送分开。写入保护在执行前复核，不只依赖按钮状态。
5. **存储**　读取原 `os.UserConfigDir()/memcached-gui/contexts.json` 中的 ID、名称、有序服务器。首次修改前备份，使用带版本的新配置与原子替换，保留旧文件供回退。损坏时提供打开目录、恢复备份和重试，不自动覆盖。密码存系统凭据库，无法使用时仅保留在会话内。
6. **偏好与隐私**　窗口、主题和固定键由本机配置管理。旧主题、当前命令、键历史属于 WebView 的 localStorage，默认不迁移。补全历史在内存中按连接保留最多 100 个键，可在「设置 → 通用」关闭和清理。导出前预览脱敏范围。

## 3. 切换清单

M0 先记录旧版的 8 个命令、连接文件样本、快捷键和错误行为。M1 达到同等可用性后，在同一切换中完成以下变更。生产包只保留一种 UI。

| 范围 | 改动与验证 |
| --- | --- |
| GUI 源码与资源 | 移除 `cmd/gui/frontend/`，包括 Svelte、TS、CSS、Vite、npm 清单与锁、wailsjs 和生成资源。移除 `frontend/dist` 嵌入、`AssetServer`、`Bind`、v2 入口和 `wails.json`。迁移图标、应用标识、版本与安装元数据，清理废弃脚本和忽略规则 |
| Go 依赖 | 在 `cmd/gui/go.mod` 固定 `github.com/wailsapp/wails/v3 v3.2.0` 并整理 `go.sum`，移除 v2。开发继续通过 `go.work` 接入本地客户端。独立发布前对齐包含所需接口的客户端版本，另测 `GOWORK=off` |
| 开发入口 | 保留根 Makefile 的 `gui-dev`、`gui-build`、`gui-test`、`gui-clean`。改用 `wails3 dev/build`，测试覆盖整个 GUI 模块，清理只针对新生成物。同步清除旧前端检查和路径 |
| 发布与文档 | 更新 `.github/workflows/gui-release.yml`，删除 setup-node、v2 CLI 和旧 Linux 依赖组合，固定 CLI 版本。按 `wails3 build` 的实际 `bin/` 路径验证文件与归档，保持原发布平台。移除 `.github/dependabot.yml` 的 GUI npm 配置，更新 GUI、构建与测试说明及中英文入口 |

## 4. 测试与放行

| 层级 | 必测内容 |
| --- | --- |
| 客户端兼容 | [协议回归](../testing.md#desktop-compatibility)覆盖按长度读取含 CRLF 的值、复用连接后的下一次请求和 `mn/MN` 往返。GUI 服务测试使用真实实例验证 Meta 的 W/X/Z 响应标记 |
| Go 单元与竞态 | 在 `cmd/gui` 单独运行 `go test -race ./...`，覆盖旧配置迁移、损坏恢复、只读守卫、TTL 的 0 / 30 天 / 31 天、边界键、空值、二进制、最大 CAS、过时响应和取消。根模块测试不会自动遍历嵌套模块 |
| 服务端集成 | 沿用[测试指南](../testing.md)中的专用 Memcached 1.6.37 实例，增加多节点、Meta 不可用、压缩、拓扑变化、网络中断、CAS 冲突与部分失败用例。清空、调参与停服仅对可丢弃实例测试 |
| 视觉回归 | 预置固定数据，用 `wails3 shot` 输出浅色、深色、窄窗的首帧。覆盖未连接、命中、未命中、冲突、部分离线、只读与危险确认。再通过真实窗口验证输入法、快捷键、辅助技术、文件对话框和缩放 |
| 发布验证 | 无 Node 的干净环境检查构建计划、依赖、打包、安装、首次启动、升级与回退。记录签名和公证状态，按平台检查没有应用 WebView。测量首帧、输入延迟、滚动和静置资源占用，核对[体验标准](./README.md#5-原生体验的验收标准) |

若实验 API 或平台行为未达标，在相应平台保留上一版的可下载发布物，记录阻塞项。新版不嵌入旧版前端。
