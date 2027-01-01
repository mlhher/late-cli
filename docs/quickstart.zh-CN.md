# Late 快速入门指南

[English](quickstart.md) | [简体中文](quickstart.zh-CN.md) | [日本語](quickstart.ja.md)

只需几分钟，即可完成从安装到执行你的第一个自主编程任务。

## 安装

### Homebrew — Linux / macOS

```bash
brew tap mlhher/late && brew install late
```

### 通用安装方式 — Linux / macOS / Windows WSL

```bash
curl -sfL https://raw.githubusercontent.com/mlhher/late-cli/main/install.sh | bash
```

[GitHub Releases](https://github.com/mlhher/late-cli/releases) 中提供了 Linux、macOS 和原生 Windows 的手动下载版本。

---

## 本地模型：零配置

Late 会自动寻找运行在 `localhost:9931` 上的兼容 OpenAI 的 `llama-server`。

正常使用 GGUF 模型启动 `llama-server`，然后在你的项目中启动 Late：

```bash
cd your-project
late
```

就是这样。如果 `llama-server` 已经在 `:9931`（其默认端口）上运行，Late 会在不需要任何配置的情况下自动连接。

---

## 云端模型

Late 支持任何兼容 OpenAI 的 API，包括 DeepSeek、Claude、GPT、Kimi、GLM、OpenRouter 等。

设置环境变量：

```bash
# DeepSeek 示例
export OPENAI_BASE_URL="https://api.deepseek.com" # 你的 API 地址
export OPENAI_API_KEY="sk-123" # 你的 API 密钥
export OPENAI_MODEL="deepseek-flash" # 模型名称
```

然后运行：

```bash
cd your-project
late
```

稍后你可以将这些模型设置持久化保存在 Late 的 `config.json` 中，而不需要每次都导出环境变量。

---

## 配置

持久化配置文件位于：

* **Linux:** `~/.config/late/config.json`
* **macOS:** `~/Library/Application Support/late/config.json`
* **Windows:** `%APPDATA%\late\config.json`

配置的优先级顺序为：

1. 环境变量
2. `config.json`
3. Late 默认值

对于在 `localhost:9931` 上运行的标准本地 `llama-server`，你不需要创建配置文件。

### 工具授权模式（`permission-mode`）

你可以通过在所用平台对应的 `config.json`（位置见上文）中添加 `permission-mode` 条目，来选择 Late 对危险命令的监督程度：

```json
{
  "permission-mode": "ask-for-user-approval"
}
```

有两个可选值：

* `ask-for-user-approval` — 默认值。可能具有破坏性的命令需要你的批准。
* `i-promise-i-have-backups-and-will-not-file-issues` — 运行所有工具而不需要用户确认。

注意事项：

* 两个同名的 CLI 标志（`--ask-for-user-approval`、`--i-promise-i-have-backups-and-will-not-file-issues`）互斥，且会覆盖 `config.json` 中的值。
* 省略该条目（以及任何标志）时，默认为 `ask-for-user-approval`。
* 无效的值会被忽略并给出警告，同时应用安全的默认值。

### 高级模型配置（`models` 和 `agent_models`）

默认情况下，Late 为主编排器和子智能体使用同一个模型。不过，你可以将不同的模型映射到特定的智能体角色（例如，使用庞大的前沿模型进行规划，使用快速的本地模型进行执行）。

你可以在 TUI 中使用 `/model` 交互式地切换模型，或者通过 `models` 注册表将你的混合路由持久化保存在 `config.json` 中：

```json
{
  "models": [
    {
      "id": "deepseek",
      "url": "https://api.deepseek.com",
      "key": "sk-your-key",
      "model": "deepseek-flash"
    },
    {
      "id": "local-qwen",
      "url": "http://localhost:9931",
      "key": "",
      "model": "qwen3.6-35b-a3b"
    },
    {
      "id": "local-gemma",
      "url": "http://localhost:9931",
      "key": "",
      "model": "gemma-4-e4b"
    }
  ],
  "agent_models": {
    "orchestrator": "deepseek",
    "researcher": "local-qwen",
    "coder": "local-gemma"
  }
}
```

> 注意：为了保持向后兼容，旧的扁平化格式（如 `openai_base_url`、`late_subagent_model` 等）仍然受支持。

---

## TUI（终端用户界面）

Late 将编排器和活动中的子智能体展示在同一个终端界面中。

基本操作：

| 快捷键 / 命令       | 动作                                               |
| ------------------- | ---------------------------------------------------- |
| `Tab`               | 在编排器和活动中的子智能体之间切换 |
| `Ctrl+O`            | 附加文件                                        |
| `Ctrl+R` / 点击     | 展开或折叠工具输出（全部 / 单个调用）          |
| 双击消息            | 打开操作菜单：复制、复制代码块、回溯           |
| `Esc` / `Ctrl+G`    | 停止当前正在运行的智能体                     |
| `/model`            | 更改编排器或 Worker 的模型                 |
| `/rewind`           | 回溯到对话中更早的状态       |
| `/themes`           | 更改 TUI 主题                                 |
| `/compose`          | 在你的 `$EDITOR` 中编写长指令         |
| `Ctrl+D` / `Ctrl+C` | 退出                                                 |

在任何时候输入 `/` 即可打开命令选择器（`Tab` 补全高亮的命令以便继续输入参数，`Enter` 直接执行）；在 prompt 中任意位置输入 `@` 可按名称选择项目文件（模糊匹配，按 `Tab`/`Enter` 插入；被 `.gitignore`/`.llmignore` 忽略的文件不会列出）。

当 Late 创建子智能体时，它们会在工作期间显示在独立的标签页中，并在完成任务后消失。

每个已完成的工具调用都会在同一行显示结果：编辑显示 `✓ +3 -1`，失败的命令显示 `✗ exit 1 · FAIL`，被你拒绝的调用显示 `⊘ denied`。点击该行（或按 `Ctrl+R` 展开全部）即可查看详情：编辑的差异、命令的输出，或子智能体的完整报告。子智能体完成后其标签页会关闭，但其报告仍可在编排器的对话记录中通过这种方式查看。

双击任意消息即可在变暗的界面上打开其操作菜单。**复制**会将整条消息以 Markdown 格式复制到剪贴板。**复制代码块**仅在你点击代码块内部时出现，只复制该代码块。**回溯到此处**（仅限你自己的提示）会删除该提示及其之后的所有内容，并将提示放回输入框，方便你编辑后重新发送，效果与 `/rewind` 相同。悬停或使用 `↑`/`↓` 选择，点击或按 `Enter` 执行，按 `Esc` 或点击菜单外部关闭。

---

## 消息时间戳

* `/timestamps` 用于切换对话消息上低调的 `HH:MM:SS` 时间戳（显示在你的 prompt 卡片右下角，以及每条回复下方右对齐处）。
* 该开关会持久化到 `config.json`（`show-timestamps`）。

---

## 信息栏

* 状态栏下方有一行信息栏（默认显示；`/infobar` 可切换）。从左到右依次为：当前聚焦智能体的 endpoint 主机和模型（`localhost:9931 · qwen3.5-4b`）、授权模式（`approval ask`，无人监督运行时为 `approval off`）、待办进度（`todos 3/7`），以及正在运行或等待你授权的子智能体（仅在存在时显示）。
* 右侧的 `turn 1m42s` 记录当前轮次的耗时：从你发送消息时开始计时，只要有任何智能体在工作就持续计时，所有智能体空闲时停止。因此在你发送下一条消息之前，它会一直显示上一轮的耗时。
* 终端较窄时会整段隐藏（依次为主机、轮次耗时、待办、子智能体、授权模式），而不是截断一半；过长的主机名和模型名会以省略号截断。
* 该开关会持久化到 `config.json`（`show-info-bar`）。

---

## 待办面板

* 待办面板在对话记录右侧显示编排器的待办列表。在第一批待办创建之前它保持关闭，之后会自动打开一次，对话记录随之变窄以腾出空间。`/todos` 可随时切换；一旦你手动切换过，它就不会再自行开关。
* 在 `config.json` 中设置 `"show-todo-pane": true` 可在启动时直接打开；设置为 `false` 则保持关闭，且永不自动打开。
* 终端宽度小于 85 列时面板保持关闭；之后如果你把窗口拉宽，仍在等待打开的面板会随之打开。
* 点击面板内部（或按 `Ctrl+T`）即可聚焦并滚动；聚焦的面板会高亮并标记为 `[focused · esc to unfocus]`。按 `Esc` 或点击面板外任意位置即可取消聚焦；输入的第一个可打印字符同样会取消聚焦，且该字符仍会进入输入框，因此面板不会吞掉你的输入。

---

## 终端显示

**Windows：** 如果文字显示乱码、互相重叠，或屏幕上残留旧行的片段，请升级 Windows Terminal。1.22 之前的版本使用过时的控制台层（ConPTY），会错误地绘制 Late 的界面；升级到 1.22 或更高版本即可解决（[#162](https://github.com/mlhher/late-cli/issues/162)）。

**VTE 终端（Ptyxis、GNOME Terminal 等）：** 这些终端可能会用自身的背景色而不是 Late 的背景色绘制部分界面。Late 会自动检测这些终端并修正此问题。如果检测失败（例如通过 SSH 连接时），请使用 `--vte-compat on` 启动 Late。

---

## 工具执行授权

除非你已经为该范围授予了权限，否则可能具有破坏性的命令和文件更改都需要你的批准。

当弹出提示时，你可以批准：

* 仅限这一次；
* 对于当前会话；
* 对于当前项目；
* 全局允许。

提示会显示即将发生的操作：对于 shell 命令，显示命令及其工作目录；对于文件编辑和写入，显示带行号的逐行差异。提示还会列出 `s`、`p`、`g` 除本次调用外还会信任的内容，例如 `go test (flags: -race)`。

要拒绝，请按 `n`。如果想在拒绝的同时告诉智能体原因，请直接输入你的回复并按 `Enter`：智能体会同时收到拒绝和你的说明，从而改变做法，而不是自行猜测。

只读操作通常会自动处理。

授权会随着时间的推移而衰减，而不会成为永久信任。

---

## 命令超时与大量输出

Shell 命令、技能脚本和外部工具的运行时间超过 **120 秒**时，会连同它们启动的所有进程一起被终止。智能体可以通过 `timeout` 参数为单次调用申请更长时间，最多 30 分钟。等待你批准的时间不计入其中。超时后，智能体会收到到目前为止的输出，并被告知需要修改命令或提高超时时间。停止智能体时，正在运行的命令也会以同样的方式被终止。

当命令输出超过 32 KB 或 1,024 行时，智能体会看到开头和结尾。输出（最多 64 MB）会写入一个私有临时文件，智能体可以读取该文件，Late 退出时会将其删除。每次运行中，这些文件的总大小上限为 256 MB，超出后会先删除最旧的文件。

命令无法在多次调用之间保持后台运行。命令也没有终端，因此 `sudo` 等的密码提示会直接失败，而不会一直等待。

---

## 使用 Podman 运行完全自主的工作流

对于无人值守的任务、大规模重构或过夜运行，请使用 `late-podman`。

它会在一个隔离的、rootless 的 Podman 容器中运行 Late，而不是让智能体对你的主机拥有不受限制的访问权限。

在项目内部运行：

```bash
late-podman
```

Late 会自动寻找项目中的容器配置，包括 `.devcontainer/devcontainer.json`。如需参考示例，请查看 Late 自带的 [devcontainer.json](../.devcontainer/devcontainer.json)。

你也可以明确指定一个镜像：

```bash
late-podman --image your-development-image
```

`--` 之后的参数会被传递给 Late：

```bash
late-podman -- --continue
```

你当前的工作区会以读写模式挂载到 `/workspace`。Late 维护自己的会话和缓存卷，在可用时转发你的 SSH agent，并以只读模式挂载你的 Late 配置。默认情况下，主机的主目录和容器 socket 不会被暴露。

> **注意：** `late-podman` 需要安装了 Podman 的 Linux。它包含额外的 SELinux 支持，并在 Silverblue 和 Universal Blue 镜像上开箱即用。

> **注意：** Devcontainer 配置可以声明额外的挂载。Late 在构建容器时会遵守这些配置。

---

## 预设 Prompt 启动

适用于脚本或无人值守工作流：

```bash
late --prompt "Run the test suite, diagnose the failures, and fix them."
```

如果使用 `late-podman`：

```bash
late-podman -- --prompt "Refactor this package and verify all tests."
```

---

## 恢复先前的工作

Late 会自动保存会话。

恢复最近更新的会话，无论它属于哪个项目：

```bash
late --continue
```

恢复**当前项目**中最近更新的会话。项目会解析为包含当前工作目录的 git 仓库根目录（不在仓库中时回退为当前工作目录本身），因此在子目录中同样有效：

```bash
late --continue-project
```

这两个标志互斥：最多只能传入一个。其他项目中的会话——或在此功能引入之前创建的会话——可以使用 `late session list` 查找（使用 `-v` 查看每个会话的项目目录），并使用 `late session load <id>` 恢复：

```bash
late session list -v
late session load <id>
```

---

## MCP 集成

Late 支持 Model Context Protocol (MCP)，允许你接入自己的外部工具。将你的 MCP 服务器添加到以下位置之一：

* **Linux:** `~/.config/late/mcp_config.json`
* **macOS:** `~/Library/Application Support/late/mcp_config.json`
* **Windows:** `%APPDATA%\late\mcp_config.json`
* **项目局部:** `.late/mcp_config.json`

```json
{
  "mcpServers": {
    "my-server": {
      "command": "npx",
      "args": ["-y", "my-mcp-server"]
    }
  }
}
```

---

## Agent Skills

[Skills](https://agentskills.io/) 是可复用的 Markdown 指令集。它们会从以下位置被自动发现：

* **Linux:** `~/.config/late/skills/`
* **macOS:** `~/Library/Application Support/late/skills/`
* **Windows:** `%APPDATA%\late\skills\`
* **项目局部:** `.late/skills/`

无需配置。只需将你的 skills 放入相应的文件夹，Late 就会自动加载它们。

---

## 插件

插件将 **skills**、**slash 命令**、**MCP 服务器**、**hooks**、**主题** 和 **内联工具** 打包成一个可安装的单元。

你可以在 https://github.com/mlhher/late-plugins 找到默认注册表。

```bash
# 从默认注册表或 npm 回退安装
late plugin install notify-tool-approval

# 从 Git 仓库安装
late plugin install https://github.com/you/late-plugin.git

# 从本地路径安装以进行开发
late plugin install ./my-plugin
```

关于插件开发和清单格式，请参阅 [Plugin SDK](plugin-sdk.md)。

---

## 文件排除

Late 的原生搜索工具会自动遵守你项目的 `.gitignore`，通过排除 vendor 和构建目录来节省 LLM 上下文。

你也可以在 `.gitignore` 旁边创建一个 `.llmignore` 文件，以专门对智能体隐藏文件（例如，机密信息、大型二进制文件、测试 fixtures 或生成的代码），而不会影响你的 git 追踪。

---

## 流式重试

瞬时的 LLM API 故障会被自动重试，因此不稳定的网关很少会中断一次运行：

* 传输类错误——连接被拒绝/重置、超时，以及流式中断（服务器已接受请求，但响应体随后断开）——会被重试。
* HTTP 408、429 和 5xx 响应会被重试；HTTP 400 会获得少量快速重试。
* 每次重试都会等待叠加抖动的指数退避（以 500 ms 为基数，上限 30 s）。服务器返回的 `Retry-After` 会被作为等待下限遵守，并设有 5 分钟上限。
* 重试无法解决的故障会立即失败：TLS/证书错误、不支持的 URL scheme，以及在 HTTPS 端点上使用纯 HTTP。

重试预算按 CLI 标志 > 环境变量 > 内置默认值 的优先级解析：

* `--max-stream-retries <n>` — 每次流式调用的最大重试次数（默认：10）
* `LATE_MAX_STREAM_RETRIES` — 环境变量，在未传入标志时生效

设置为 `0`（或负值）会完全禁用流式重试。运行 `late -h` 可查看所有标志。

## 循环检测

小模型或采样参数不当的模型有时会陷入无限重复同一个工具调用。Late 会监控每一轮的工具调用**及其结果**：

* 如果最近 N 轮完全相同（调用相同、输出相同），或在两个相同的轮次之间交替（A、B、A、B……），Late 会注入一次性警告，要求模型改变思路或向你求助。
* 如果警告之后模型仍继续重复，运行将停止并提示模型一直在重复相同的工具调用。会话保持完好，发送新消息即可继续。
* 调用或输出发生任何变化都视为有进展并重置检测器，因此编辑后重新运行构建不会被误判。

阈值 N 按 CLI 标志 > 环境变量 > 内置默认值 的优先级解析：

* `--loop-threshold <n>` — 连续出现多少个相同轮次后发出警告（默认：5）
* `LATE_LOOP_THRESHOLD` — 环境变量，在未传入标志时生效

如果推理或正文持续重复，Late 也会停止生成。为允许文件包含重复数据，不检查工具参数。如需有意重复，可用 `--loop-threshold 0` 或 `LATE_LOOP_THRESHOLD=0` 禁用两种检测。负值也会禁用两种检测。

**如果本地模型经常循环**，请先检查服务端设置，这通常是原因所在：

* **温度过低。** 过低的值（如 0.1）很容易导致循环，MoE 模型尤其如此。请使用模型推荐的采样参数（如 Qwen：temperature 0.6–1.0、top-p 0.95、top-k 20）。
* **上下文平移 / “Truncate Middle”。** 静默丢弃上下文会让模型困惑。建议使用“达到上限即停止”，并增大上下文。
* **未启用 KV 缓存量化。** Q8（或 Q4）KV 缓存可以在相同显存下容纳大得多的上下文。

对于非编码用途（尤其是搭配自定义系统提示词时），你也可以参考 [Minh Nhat Nguyen et al., ICLR 2025: Turning Up the Heat: Min-p Sampling for Creative and Coherent LLM Outputs](https://arxiv.org/abs/2407.01082) 中关于采样设置的建议。

---

## 常用标志 (Common Flags)

| 标志 | 描述 |
| --- | --- |
| `--help` | 显示所有标志和命令 |
| `--version` | 显示版本信息 |
| `--continue` | 恢复最近更新的会话，不限项目目录 |
| `--continue-project` | 恢复当前项目中最近更新的会话（解析为当前工作目录所在的 git 仓库根目录；不在仓库中时回退为当前工作目录） |
| `--prompt "..."` | 使用给定的 prompt 立即启动智能体 |
| `--suppress-thinking-words` | 应用关于过度思考词汇的默认 Logit 偏置映射（仅限 `llama.cpp`） |
| `--logit-bias` 和 `--subagent-logit-bias` | 手动设置特定模型的 logit 偏置（仅限 `llama.cpp`） |
| `--gemma-thinking` | 为 Gemma 4 模型注入思考 token |
| `--subagent-max-turns <n>` | 设置每个子智能体的最大轮次（默认：500） |
| `--append-system-prompt "..."` | 在系统 prompt 附加文本（如：额外指令） |
| `--enable-images` | 将模型视为支持图像（适用于非 llama.cpp 的服务器）；也决定智能体通过 `read_file` 读取的图像以及从 MCP 工具接收的图像是否会被附加 |
| `--save-subagent-histories` | 将子智能体的对话记录持久化到磁盘 |
| `--max-async-subagents <n>` | 同时运行的子智能体数量上限（默认：1）。环境变量：`LATE_MAX_ASYNC_SUBAGENTS` |
| `--auto-switch-view-on-spawn` | 新子智能体创建时自动切换到其视图，无需按 TAB（默认：关闭；可通过 `config.json` 中的 `auto_switch_view_on_spawn` 持久化） |
| `--max-stream-retries <n>` | 每次 LLM 流式调用的最大重试次数，采用叠加抖动的指数退避（默认：10）；`0` 表示禁用流式重试。环境变量：`LATE_MAX_STREAM_RETRIES` |
| `--loop-threshold <n>` | 连续出现这么多个相同的工具调用轮次后先警告、再停止（默认：5）；`0` 表示禁用。环境变量：`LATE_LOOP_THRESHOLD` |
| `--ask-for-user-approval` | 要求对危险命令进行用户批准（默认值；覆盖 `config.json` 中的 `permission-mode`） |
| `--i-promise-i-have-backups-and-will-not-file-issues`, `--yolo` | 运行所有工具而不需要用户确认（覆盖 `config.json` 中的 `permission-mode`） |

上面的两个权限标志互斥：`--ask-for-user-approval` 和 `--i-promise-i-have-backups-and-will-not-file-issues`（别名 `--yolo`）最多只能传入一个。
