<p align="center"><img src="assets/late-icon.svg" width="64" alt="Late"></p>
<h1 align="center">Late</h1>

<p align="center">
  <a href="README.md">English</a> | <a href="README.zh-CN.md">简体中文</a> | <a href="README.ja.md">日本語</a>
</p>

<h3 align="center">250k+ tokens 的工作量，上下文窗口只占 54k。</h3>

<p align="center">
  传统编程智能体会被自己产生的输出淹没，直到推理能力下降。<br>
  Late 拿掉了规划者的写入工具，并拦截一切 Bash 绕过手段。<br>
  所有编辑都强制交给一次性的并行子智能体，代码探索也默认在那里进行。<br>
  你的模型在长周期任务中始终保持敏锐。<br><br>
  <b>&lt;10ms 启动的 Go 二进制 · 零依赖 · 本地或云端 · Rootless Podman</b>
</p>

<p align="center">
  <a href="https://github.com/mlhher/late-cli/releases"><img src="https://img.shields.io/github/v/release/mlhher/late-cli?style=flat&color=3fb950" alt="Release"></a>
  <a href="https://github.com/mlhher/homebrew-late"><img src="https://img.shields.io/badge/Homebrew-tap-blue.svg?style=flat" alt="Homebrew"></a>
  <a href="https://github.com/mlhher/late-cli/"><img alt="GitHub Repo stars" src="https://img.shields.io/github/stars/mlhher/late-cli?style=flat&color=8a5cf5"></a>
  <a href="https://deepwiki.com/mlhher/late-cli"><img src="https://img.shields.io/badge/DeepWiki-docs-blue.svg?style=flat" alt="DeepWiki"></a>
</p>

<div align="center">
  <img src="assets/late-subagent-handoff.png" alt="Late 在 late-podman 中单次自主运行 23 分钟：13+ 个并行子智能体共消耗 254k tokens，而编排器保持在 54k">
  <br>
  <sub><b>在 <code>late-podman</code> 中单次自主运行 23 分 16 秒：</b>13+ 个并行子智能体共消耗 254k tokens，<br/>编排器始终保持在 54k，在 Late 自身的 Go 代码库中实现了一个包含 13 个单元的功能及测试。</sub>
</div>

<br/>

> **[在本地 LLM 工作流中超越 Claude Code 和 Codex](https://agentnativedev.medium.com/outperforming-claude-code-and-codex-for-local-llm-workflows-5de0e2b1add5)** — Agent Native<br>
> *“同一个模型，用 Late 感觉更聪明。”* — Reddit<br>
> *“你帮我解决了本地 AI 编程的问题。”* — Reddit<br>
> *“Late-CLI 太惊艳了……真正的宝藏项目。”* — GitHub Discussions<br>
> **Built with Late：** Late 本身主要就是用 Late 开发的。

## 10 秒快速上手

单个静态编译的 Go 二进制文件。零依赖。不需要 Python venv，也不需要 Node.js。

```bash
# Linux / macOS (Homebrew)
brew tap mlhher/late && brew install late
```

```bash
# 通用安装方式（Linux / macOS / Windows WSL）
curl -sfL https://raw.githubusercontent.com/mlhher/late-cli/main/install.sh | bash
```

```bash
# 在任意项目中以交互模式启动（自动连接 :9931 上的 llama-server）
cd your-project && late
```

*手动下载二进制文件：[Linux、macOS、原生 Windows](https://github.com/mlhher/late-cli/releases)*

📖 [**阅读快速入门指南**](./docs/quickstart.zh-CN.md)，了解持久化设置、Podman 自主运行、MCP 与 Skills、Git worktree 以及快捷键。

---

## 为什么传统智能体会退化（以及 Late 如何避免）

**问题所在：** 传统编程智能体会把代码库扫描、编译器报错、文件读取和失败的 diff 全部堆进同一条不断增长的轨迹。当执行噪音填满 KV 缓存，模型的推理能力随之崩溃——不是你的模型不行，而是 harness 污染了它的上下文。

> **1. 40% 崩塌：** 即使所有 token 在技术上都与任务相关，一旦上下文利用率超过 40–50%，长上下文 LLM 的**推理准确率最多会下降约 45%**（[Weiwei Wang et al., arXiv 2026: Intelligence Degradation in Long-Context LLMs](https://arxiv.org/abs/2601.15300)）。
>
> **2. 过度思考税：** 推理模型会把 **27%–51% 的轨迹**浪费在冗余的自我反思循环上（“Wait...”、“Hmm”），却没有带来任何准确率提升（[Chenlong Wang et al., EMNLP 2025: Wait, We Don't Need to "Wait"! Removing Thinking Tokens Improves Reasoning Efficiency](https://arxiv.org/abs/2506.08343)）。

<br/>

**Late 的方案：** Late 把**核心上下文视为稀缺资源**：

1. **硬性工具裁剪（而非 Prompt 建议）：** 编排器根本没有文件写入工具，会修改仓库的 Bash 重定向会在 AST 层面被拦截。子智能体没有编排工具，也无法递归创建智能体。
2. **一次性 Worker 上下文：** 所有编辑和大部分代码库分析都在全新的临时 Researcher 或 Coder 草稿上下文中执行。完成后，grep 结果、编译日志和失败的 diff 全部清除——只有结构化、高信息密度的诊断结果返回给编排器。
3. **并行子智能体：** 互不依赖的计划步骤在相互隔离的 Worker 中并发执行（`--max-async-subagents`），所有结果在同一轮内返回给编排器，且不会破坏其 KV 缓存前缀。可在本地扩展（`llama-server --parallel`），也可使用云端服务（例如 [DeepSeek-Flash](https://api-docs.deepseek.com/quick_start/pricing)）。
4. **混合模型路由（`/model`）：** 让前沿推理模型坐在上下文极小的编排器位置上，把大量执行 token 交给廉价的 API 或本地 Worker——也可以在单张 GPU 上 100% 本地运行。
5. **实时 Logit 偏置（EMNLP 2025）：** 在 `llama.cpp`/`llama-server` 上，Late 会实时抑制冗余的填充型思考 token（“Wait...”、“Hmm”），在不牺牲准确率的前提下回收被浪费的 CoT 算力（效果因模型而异）。

另请参阅[功能对比](#功能对比)、[常见问题](#常见问题)和[架构详解](./docs/architecture.zh-CN.md)。

```mermaid
flowchart TD
    U["用户 Prompt"] --> O["主编排器（仅规划与验证 · 无写入工具）"]
    O -->|"限定范围的调研任务"| R["Researcher 子智能体（全新上下文 · 1..N 并行）"]
    O -->|"限定范围的编辑任务"| C["Coder 子智能体（全新上下文 · 1..N 并行）"]
    R --> W["草稿上下文清除（丢弃 grep、日志、diff）"]
    C --> W
    R -->|"仅返回结构化诊断"| O
    C -->|"仅返回结构化诊断"| O
```

**64k 上下文预算的模型，不再只能做 64k 规模的任务。** 累计工作量可以扩展到数十万 tokens，而编排器始终保持在自己的最佳状态区间内，让同一个模型显得更聪明。

---

## 功能对比

| | Late | 单体式 / 可选子智能体的智能体 |
| :--- | :--- | :--- |
| **编排器能否编辑文件？** | **物理上禁止（AST 拦截 + 工具裁剪）** | 允许（核心上下文随之退化） |
| **工作流** | **编排器始终处于规划状态** | 手动切换 Plan / Build 模式 |
| **Worker** | **编辑必须使用，调研默认使用（用完即清）** | 委托可选，噪音会渗入主上下文 |
| **KV 缓存** | **确定性、缓存稳定的前缀** | 模式切换和 prompt 变动导致缓存失效 |
| **模型路由** | **混合路由（`/model`：前沿模型做大脑 + 廉价/本地 Worker）** | 主模型把前沿 token 浪费在执行噪音上 |
| **Logit 偏置** | **原生 EMNLP 2025 CoT 抑制** | 无（每一轮都要付完整的过度思考税） |
| **启动时间** | **<10ms 原生 Go（零依赖）** | 1s–3s+（Node.js / Python 运行时） |
| **系统 Prompt** | **约 1,000 tokens** | 300–10,000+ tokens |
| **通宵自主运行** | **内置 rootless Podman（`late-podman`）** | 无对应工作流 |
| **本地 LLM 配置** | **零配置（自动连接 `:9931` 上的 `llama-server`）** | 需手动配置 provider / endpoint |
| **遥测** | **无** | 通常默认开启 |

<p align="center"><b>如果 Late 让你的模型变得更聪明，<a href="https://github.com/mlhher/late-cli">欢迎在 GitHub 上点个 ⭐</a>。</b></p>

---

## 模型接入

Late 与模型无关——可以 100% 本地运行、使用云端，或随时拆分编排器和 Worker 所用的模型。

**本地模型（零配置）：**
用任意 GGUF 在 `:9931` 端口启动 `llama-server`，然后运行 `late` 即可。

**云端 Provider（DeepSeek、Claude、GPT、Kimi、GLM、OpenRouter）：**

```bash
export OPENAI_BASE_URL="your-api-url"
export OPENAI_API_KEY="your-api-key"
export OPENAI_MODEL="model-name"
```

在 TUI 中输入 `/model` 可实时切换模型；如需在 `config.json` 中持久化编排器/Worker 混合路由，请参阅[高级模型配置](./docs/quickstart.zh-CN.md#高级模型配置models-和-agent_models)。

---

## 更多功能

* **通宵自动驾驶（`late-podman`）：** 在隔离的 rootless 容器中无人值守运行 Late，支持 devcontainer 和 `--yolo` 模式，大规模重构也不会危及宿主机。
* **通用插件系统：** 可用任意语言扩展 Late，支持自定义 slash 命令、MCP 服务器、主题以及生命周期 hooks（`onSessionStart`、`onMessageSend`、`onToolCall`、`onToolResult`），通过 `late plugin install <package>` 安装。子智能体会自动继承已启用的插件。
* **开发者体验：** `/compose`（在 `$EDITOR` 中编写多行 prompt）、`/rewind`（可视化历史回溯与对话分支）、`/infobar` 和 `/timestamps`（持久化开关），以及 `late --prompt "..."`（可脚本化的会话）。
* **精确匹配 Diff 与 Sentinel 守卫：** 严格的 `search`/`replace` 编辑，匹配失败时自动自我修复（编辑会明确报错，绝不悄悄损坏文件），并提前检测循环、注入纠正提示。
* **可审计的子智能体记录：** 可选择将每次 Worker 运行的完整记录和元数据保存到磁盘。调试通宵任务时完全透明，又不会污染编排器的活动上下文。
* **原生工具与生态：** 内置离线 `cl100k` BPE tokenizer、遵循 `.gitignore`/`.llmignore` 的代码库搜索、零开销的 **MCP** 与 **Agent Skills** 支持，以及用于并行分支会话的 **Git Worktree**。

---

## 常见问题

<details>
<summary><b>其他编程智能体不是已经有子智能体了吗？</b></summary>

很多现代工具都把子智能体作为一条可选支路，主智能体随时可以绕过。Late 则在**架构层面强制**隔离：

* **强制先规划再拆解：** 在动代码之前，任务会先被拆分成原子化、可验证的步骤。
* **可执行的诊断报告：** 子智能体返回结构化、高信息密度的报告，而不是原始日志，让编排器专注于规划和验证。
* **物理裁剪工具注册表：** 编排器没有文件写入工具，无法绕过委托；子智能体没有编排工具，也无法递归创建智能体。

</details>

<details>
<summary><b>简单的改动为什么不让主智能体直接编辑文件？</b></summary>

因为“可选委托”算不上架构边界。一旦主智能体可以在主轨迹里读文件、跑构建、改 diff、重试补丁，执行噪音就会不断累积，推理也会逐渐退化到只给出部分修复。Late 让直接编辑变得不可能——每一次代码库修改都经由一次性 Worker 完成，核心规划者在所有目标完成之前始终保持干净。

</details>

<details>
<summary><b>不能在其他智能体上用插件重建这套工作流吗？</b></summary>

不能。第三方插件运行在一个并非围绕硬隔离设计的编排循环之上。在单体式 harness 里，靠 prompt 或扩展 hook 无法复现物理的工具命名空间裁剪、在 AST 层面拦截 Shell 输出重定向，以及扁平、不可递归的 Worker 隔离（`Depth = 1`）。

</details>

<details>
<summary><b>小型或量化的本地模型真的能完成复杂的真实任务吗？</b></summary>

能——Late 正是为此而生。

我们通过 `llama-server` 反复用 **3-bit 量化的 35B-A3B 模型**在本地测试，观察到一个稳定的规律：Late 投入的 Worker 总算力可以远超编排器自身保留的量。在一次有代表性的运行中，所有智能体累计消耗了 **200,000+ tokens**，而编排器始终低于 **64k tokens**，自主解决了一个牵涉 6 个文件、相互交织的 merge conflict，其中包含跨文件重构、重复逻辑和隐蔽的回归问题——最终在一次性的 `late-podman` 容器中顺利编译并通过全部测试。而同一个模型在单体式 harness 中屡屡失败。

把上下文容量转化为一次性的 Worker 算力，较小的本地模型也能完成远超单条轨迹极限的任务。

</details>

<details>
<summary><b>这样不会变成“传话游戏”，在智能体之间丢失上下文吗？</b></summary>

实际情况恰好相反。子智能体被要求返回简洁、结构化的报告，内容包括具体改动、测试结果、与计划的偏差以及被推翻的假设。

在测试中，`Qwen3.6-35B-A3B` 及其微调版本等模型返回的信息足以让编排器在失败时立即调整方向，而不必继承成千上万行的 grep、git 命令、lint 错误和构建日志。模型没有变——变的是保护它决策上下文的架构。

</details>

<details>
<summary><b>如何让 Late 不再请求工具授权？</b></summary>

运行 `late --yolo`（`--i-promise-i-have-backups-and-will-not-file-issues` 的别名），或在 `config.json` 中设置 `"permission-mode"`。无人监督模式不受官方支持；参见[工具授权模式](docs/quickstart.zh-CN.md#工具授权模式permission-mode)。如需在隔离容器中完全自主运行，参见[使用 Podman 运行完全自主的工作流](docs/quickstart.zh-CN.md#使用-podman-运行完全自主的工作流)。

</details>

<br>
<p align="center"><b>问题都解答了？<a href="https://github.com/mlhher/late-cli">在 GitHub 上给 Late 点个 ⭐</a>，帮助更多人发现它。</b></p>

---

## 许可证

Late 的目标是创造工程杠杆，而不是给 AI 创业公司提供免费的基础设施。

* **开发者免费使用：** 你可以免费使用 Late 为任何项目编写代码，包括商业项目。生成的代码归你所有。
* **商业基础设施：** 不得将 Late 本身商业化。将 Late 的编排引擎包装成付费服务需要签订商业协议。*（将于 2030 年 2 月 21 日转为 GPLv2。）*
