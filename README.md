# WebAi_to_LocalAgent (网页AI 桥接中枢)

将网页端 AI（Gemini / ChatGPT）与本地 Agent（豆包工作版、Trae CN、本地文件队列控制台）打通的 Windows 桌面双工桥接中枢，让 AI 指挥 AI，充分发挥网页端模型的规划与发散能力。

---

## 核心特性

- **双工队列与持久化中枢**：基于本地 HTTP / WebSocket（默认监听 `127.0.0.1:8765`）在浏览器扩展与本地适配器之间可靠转发图文及多格式文件（Markdown / JSON / CSV / TXT / Excel / Word / PDF / 图片 / Canvas），所有队列与运行状态持久化保存于 `bridge/`。
- **多浏览器扩展协同**：`extension-mv3/` 支持同时连接多个 Chrome / Edge 扩展实例，可在桌面端指定主控扩展，并支持 Web 会话锁定 / 解锁、折叠代码块过滤与内嵌 PDF 预览自动抓取。
- **可扩展本地适配器架构**：
  - `file_queue`：被动文件队列模式（通过 `bridge/inbox`、`bridge/outbox` 与外部脚本/控制台收发）。
  - `doubao_work`：豆包工作版 CDP 适配器（默认连接 `127.0.0.1:9223`），支持主动推送、`active_push` 状态同步、锁定本地会话、切走时自动接管后台锁定页签、交互式提问面板自动识别与作答（单选/多选/自定义/单题跳过/全部跳过），以及图文/本地多附件双向收发。
  - `trae_cn`：Trae CN CDP 适配器（默认连接 `127.0.0.1:9224`），支持对话监听与主动推送、会话锁定、交互式问题选择器自动识别与逐题作答（单选/多选/自定义/单题跳过/全部跳过），以及图文/本地文件附件双向收发。
- **桌面控制端与托盘（Fyne GUI）**：
  - **总控**：运行状态概览、本地适配器卡片切换、主控扩展与会话锁定、Auto-Ack 握手开关、熔断保护快捷开关、历史清理开关、实时日志面板。
  - **对话**：展示汇总图文对话记录，支持直接向 Web 端发消息与附带本地文件/图片。
  - **队列**：查看队列消息详情，死信/待处理状态追踪。
  - **安全**：集中管理时间窗口频率熔断（默认 `12 分钟 / 5 条`）、自定义终止口令、动态头部提醒（防长上下文失忆，支持自定义起始轮次/间隔/双向开关与实时预览）、闲聊自动终止（单向连续偏短回复与可自由增删关键词检测，支持 `AND` / `OR` 判定与附件豁免，触发后消息进待发送不丢失）。
  - **环境**：按适配环境分页管理路径探测、Junction 联接创建、一键 CDP 启动与桌面快捷方式生成。
- **历史自动清理**：
  - 支持可配置的 **N 天前历史清理**（默认 7 天，可在总控界面开启/关闭、修改保留天数或手动执行一次清理）：仅清理已结束（`acked` / `discarded`）的历史消息及其附件目录，保留待处理（`queued` / `dispatched`）、死信（`dead_letter`）与配置状态（`state.json`）；日志文件亦自动按 7 天周期清理。

---

## 当前支持端

| 端侧 | 客户端 / 平台 | 接入方式 | 支持能力 |
| --- | --- | --- | --- |
| **Web 端** | **Google Gemini / ChatGPT** | Chrome / Edge MV3 扩展 | 文本 / 图片 / 多格式文件双向收发（含 ChatGPT 多图/混合文件自动下载与后台标签唤醒）、会话锁定 |
| **本地 Agent 端** | **豆包工作版** | CDP 主动推送（默认 `9223`） | 文本 / 图片 / 多文件双向收发、提问面板自动作答、会话锁定与后台接力 |
| **本地 Agent 端** | **Trae CN** | CDP 主动推送（默认 `9224`） | 文本 / 图片 / 多文件双向收发、问题选择器自动作答、会话锁定 |
| **本地通用模式** | **文件队列（`file_queue`）** | `bridge/inbox` & `outbox` | 通用文件队列与桌面端手动收发 |

> 更多 Web AI 与本地 Agent 适配器持续扩展中。

---

## 界面预览

<table>
  <tr>
    <td align="center" width="50%">
      <img src="doc/home_screenshot.png" width="420" alt="总控界面" />
      <br />
      <sub>总控界面</sub>
    </td>
    <td align="center" width="50%">
      <img src="doc/chat_screenshot.png" width="420" alt="对话界面" />
      <br />
      <sub>对话界面</sub>
    </td>
  </tr>
</table>

---

## 目录结构

```text
WebAi_to_LocalAgent\
├── main.go                   # 程序入口（装配 core / adapters / ui）
├── go.mod / go.sum           # Go 模块依赖
├── VERSION                   # 应用版本号
├── assets/                   # 静态嵌入资源
├── internal/
│   ├── core/                 # 中枢核心（存储队列、历史清理、WS/HTTP 服务、AgentAdapter 接口）
│   ├── adapters/
│   │   ├── cdp/              # 通用 Chromium/Electron CDP 客户端
│   │   ├── doubao_work/      # 豆包工作版 CDP 适配器（含提问面板交互）
│   │   └── trae_cn/          # Trae CN CDP 适配器（含问题选择器交互）
│   ├── platform/             # Windows 平台能力
│   └── ui/                   # Fyne 桌面 GUI 与系统托盘
├── dist/                     # 打包输出目录（默认输出 webAi-bridge.exe）
├── doc/                      # 文档目录
├── bridge/                   # 运行时持久化数据目录
└── extension-mv3/            # 浏览器 MV3 扩展（Chrome / Edge 共用）
```

---

## 快速开始

### 1. 安装浏览器扩展

1. 打开 Chrome 或 Edge 浏览器，进入扩展管理页（`chrome://extensions` 或 `edge://extensions`）。
2. 开启右上角 **开发者模式**。
3. 点击 **加载已解压的扩展程序**，选择本项目的 `extension-mv3/` 目录。
4. 打开目标 Web AI 页面，扩展将自动连接本地中枢 `ws://127.0.0.1:8765/ws/extension`。

### 2. 启动桌面控制端

- 直接运行打包产物 `dist/webAi-bridge.exe`（或通过 `go run .` 启动）。
- 若需接入 **豆包工作版**：
  1. 切换到桌面端 **环境** -> **豆包工作版** 页签，确认本地安装路径并按引导启动调试实例（程序会自动接管）。
  2. 返回 **总控**，在 **本地适配器** 卡片中选择 `豆包工作版 (DoubaoWork CDP)`，按需锁定目标会话后点击右上角 **开启桥接**。

---

## 开发与构建

### 运行环境要求

- Windows（UI 与平台探测模块依赖 Windows API）
- Go `1.24+`
- MinGW GCC（启用 CGO 所需）

### 常用命令

```powershell
# 运行全量单元测试
go test -v ./...

# 编译 Windows 无控制台窗口 GUI 可执行文件至 dist 目录
go build -ldflags="-H windowsgui" -o dist/webAi-bridge.exe .
```
