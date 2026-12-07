<p align="center"><img src="assets/late-icon.svg" width="64" alt="Late"></p>
<h1 align="center">Late</h1>

<p align="center">
  <a href="README.md">English</a> | <a href="README.zh-CN.md">简体中文</a> | <a href="README.ja.md">日本語</a>
</p>

<h3 align="center">250k+ トークンの作業量。コンテキストウィンドウは 54k。</h3>

<p align="center">
  一般的なコーディングエージェントは、自らの出力に埋もれて推論能力が落ちていきます。<br>
  Late はプランナーから書き込みツールを取り除き、Bash による抜け道もブロックします。<br>
  編集は使い捨ての並列サブエージェントに強制的に委譲され、探索も原則そちらで行われます。<br>
  長時間のタスクでも、モデルは冴えたままです。<br><br>
  <b>起動 &lt;10ms の Go バイナリ · 依存ゼロ · ローカルでもクラウドでも · Rootless Podman</b>
</p>

<p align="center">
  <a href="https://github.com/mlhher/late-cli/releases"><img src="https://img.shields.io/github/v/release/mlhher/late-cli?style=flat&color=3fb950" alt="Release"></a>
  <a href="https://github.com/mlhher/homebrew-late"><img src="https://img.shields.io/badge/Homebrew-tap-blue.svg?style=flat" alt="Homebrew"></a>
  <a href="https://github.com/mlhher/late-cli/"><img alt="GitHub Repo stars" src="https://img.shields.io/github/stars/mlhher/late-cli?style=flat&color=8a5cf5"></a>
  <a href="https://deepwiki.com/mlhher/late-cli"><img src="https://img.shields.io/badge/DeepWiki-docs-blue.svg?style=flat" alt="DeepWiki"></a>
</p>

<div align="center">
  <img src="assets/late-subagent-handoff.png" alt="late-podman 内で 1 回の自律ターン開始から 23 分後の Late：13 以上の並列サブエージェントで 254k トークンを消費しつつ、オーケストレーターは 54k を維持">
  <br>
  <sub><b><code>late-podman</code> 内での 1 回の自律ターン、開始から 23 分 16 秒：</b>13 以上の並列サブエージェントで計 254k トークン。<br/>オーケストレーターは 54k のまま、Late 自身の Go コードベースに 13 ユニットの機能とテストを実装。</sub>
</div>

<br/>

> **[Outperforming Claude Code and Codex for Local LLM Workflows](https://agentnativedev.medium.com/outperforming-claude-code-and-codex-for-local-llm-workflows-5de0e2b1add5)** — Agent Native<br>
> *「同じモデルなのに、Late だと賢く感じる。」* — Reddit<br>
> *「ローカル AI コーディングの悩みが解決した。」* — Reddit<br>
> *「Late-CLI はすごい……まさに隠れた逸品。」* — GitHub Discussions<br>
> **Built with Late：** Late 自体の開発も、主に Late の中で行われています。

## 10 秒クイックスタート

静的コンパイルされた Go バイナリ 1 つだけ。依存関係ゼロ。Python の venv も Node.js も不要です。

```bash
# Linux / macOS (Homebrew)
brew tap mlhher/late && brew install late
```

```bash
# 汎用インストール（Linux / macOS / Windows WSL）
curl -sfL https://raw.githubusercontent.com/mlhher/late-cli/main/install.sh | bash
```

```bash
# 任意のプロジェクトで対話モードで起動（:9931 の llama-server に自動接続）
cd your-project && late
```

*バイナリの手動ダウンロード：[Linux、macOS、ネイティブ Windows](https://github.com/mlhher/late-cli/releases)*

📖 永続設定、Podman での自律実行、MCP と Skills、Git worktree、キーバインドについては [**クイックスタートガイド**](./docs/quickstart.ja.md) をご覧ください。

---

## 一般的なエージェントが劣化する理由（と Late の対策）

**問題：** 一般的なコーディングエージェントは、コードベースのスキャン結果、コンパイラのトレース、ファイルの読み込み、失敗した diff を、ひたすら伸び続ける 1 本のトラジェクトリに詰め込みます。実行時のノイズが KV キャッシュを埋め尽くすと、モデルの推論は破綻します。モデルが弱いのではなく、ハーネスがコンテキストを汚染しているのです。

> **1. 40% の崩壊：** ロングコンテキスト LLM は、コンテキスト使用率が 40〜50% を超えると、すべてのトークンが技術的にタスクに関連していても**推論精度が最大約 45% 低下**します（[Weiwei Wang et al., arXiv 2026: Intelligence Degradation in Long-Context LLMs](https://arxiv.org/abs/2601.15300)）。
>
> **2. 考えすぎのコスト：** 推論モデルは**トラジェクトリの 27%〜51%** を、精度向上につながらない冗長な自己反省ループ（「Wait...」「Hmm」）に費やしています（[Chenlong Wang et al., EMNLP 2025: Wait, We Don't Need to "Wait"! Removing Thinking Tokens Improves Reasoning Efficiency](https://arxiv.org/abs/2506.08343)）。

<br/>

**Late のアプローチ：** Late は**中央のコンテキストを希少なリソース**として扱います。

1. **ツールの強制的な削減（プロンプトでのお願いではない）：** オーケストレーターにはそもそもファイル書き込みツールがなく、リポジトリを変更する Bash のリダイレクトは AST レベルでブロックされます。サブエージェントにはオーケストレーション用のツールがなく、エージェントを再帰的に起動することもできません。
2. **使い捨てのワーカーコンテキスト：** すべての編集と大半のコードベース分析は、毎回まっさらな Researcher または Coder のスクラッチパッドで実行されます。完了すると grep 結果、コンパイルログ、失敗した diff はすべて破棄され、構造化された要点のみの診断結果だけがオーケストレーターに返されます。
3. **並列サブエージェント：** 互いに依存しない計画ステップは、分離されたワーカーで並行実行され（`--max-async-subagents`）、KV キャッシュのプレフィックスを崩すことなく、すべての結果が 1 ターンでオーケストレーターに返されます。ローカル（`llama-server --parallel`）でもクラウド（例：[DeepSeek-Flash](https://api-docs.deepseek.com/quick_start/pricing)）でもスケールできます。
4. **ハイブリッドなモデルルーティング（`/model`）：** コンテキストの小さいオーケストレーターの席には最先端の推論モデルを置き、大量の実行トークンは安価な API やローカルのワーカーに任せられます。もちろん GPU 1 枚で 100% ローカル実行も可能です。
5. **リアルタイム Logit バイアス（EMNLP 2025）：** `llama.cpp`/`llama-server` 上では、冗長なつなぎの思考トークン（「Wait...」「Hmm」）をその場で抑制し、精度を犠牲にせずに無駄な CoT の計算量を取り戻します（効果はモデルによって異なります）。

[機能比較](#機能比較)、[FAQ](#faq)、[アーキテクチャ詳細（英語）](./docs/architecture.md) もあわせてご覧ください。

```mermaid
flowchart TD
    U["ユーザープロンプト"] --> O["リードオーケストレーター（計画と検証のみ · 書き込みツールなし）"]
    O -->|"範囲を限定した調査タスク"| R["Researcher サブエージェント（新規コンテキスト · 1..N 並列）"]
    O -->|"範囲を限定した編集タスク"| C["Coder サブエージェント（新規コンテキスト · 1..N 並列）"]
    R --> W["スクラッチパッド破棄（grep・ログ・diff を削除）"]
    C --> W
    R -->|"構造化された診断結果のみ"| O
    C -->|"構造化された診断結果のみ"| O
```

**コンテキスト予算が 64k のモデルでも、64k 規模のタスクに縛られません。** 作業全体は数十万トークン規模まで伸ばせる一方、オーケストレーターは性能を保てる範囲にとどまるため、同じモデルがより賢く感じられます。

---

## 機能比較

| | Late | モノリシック型 / サブエージェント任意型のエージェント |
| :--- | :--- | :--- |
| **オーケストレーターがファイルを編集できるか** | **物理的に不可（AST ブロック + ツール削減）** | 可能（中央のコンテキストが劣化） |
| **ワークフロー** | **常に計画を担うオーケストレーター** | Plan / Build モードを手動で切り替え |
| **ワーカー** | **編集では必須、調査ではデフォルト（使い捨て）** | 委譲は任意。ノイズがメインコンテキストに漏れる |
| **KV キャッシュ** | **決定的でキャッシュが安定したプレフィックス** | モード切り替えやプロンプトの変動でキャッシュが無効化 |
| **モデルルーティング** | **ハイブリッド（`/model`：最先端モデルを頭脳に + 安価／ローカルなワーカー）** | メインモデルが実行ノイズに最先端モデルのトークンを浪費 |
| **Logit バイアス** | **EMNLP 2025 の CoT 抑制をネイティブ搭載** | なし（毎ターン考えすぎのコストを全額負担） |
| **起動時間** | **<10ms のネイティブ Go（依存ゼロ）** | 1〜3 秒以上（Node.js / Python ランタイム） |
| **システムプロンプト** | **約 1,000 トークン** | 300〜10,000+ トークン |
| **夜間の自律実行** | **Rootless Podman を内蔵（`late-podman`）** | 同等のワークフローなし |
| **ローカル LLM の設定** | **設定不要（`:9931` の `llama-server` に自動接続）** | プロバイダー／エンドポイントを手動設定 |
| **テレメトリ** | **なし** | デフォルトで有効なことが多い |

<p align="center"><b>Late でモデルが賢くなったと感じたら、<a href="https://github.com/mlhher/late-cli">GitHub で ⭐ をお願いします</a>。</b></p>

---

## モデルとの接続

Late はモデルを選びません。100% ローカル、クラウド、あるいはオーケストレーターとワーカーで別々のモデルをその場で使い分けることもできます。

**ローカルモデル（設定不要）：**
任意の GGUF で `llama-server` をポート `:9931` で起動し、`late` を実行するだけです。

**クラウドプロバイダー（DeepSeek、Claude、GPT、Kimi、GLM、OpenRouter）：**

```bash
export OPENAI_BASE_URL="your-api-url"
export OPENAI_API_KEY="your-api-key"
export OPENAI_MODEL="model-name"
```

TUI 内で `/model` を入力するとモデルをその場で切り替えられます。オーケストレーター／ワーカーのハイブリッドルーティングを `config.json` に保存する方法は、[高度なモデル設定](./docs/quickstart.ja.md#高度なモデル設定models-と-agent_models) を参照してください。

---

## その他の機能

* **夜間オートパイロット（`late-podman`）：** 分離された Rootless コンテナ内で Late を無人実行できます。devcontainer と `--yolo` モードに対応しており、大規模なリファクタリングでもホストマシンを危険にさらしません。
* **汎用プラグインシステム：** カスタムスラッシュコマンド、MCP サーバー、テーマ、ライフサイクルフック（`onSessionStart`、`onMessageSend`、`onToolCall`、`onToolResult`）で、任意の言語から Late を拡張できます。`late plugin install <package>` でインストールできます。有効なプラグインはサブエージェントにも自動で引き継がれます。
* **開発者向けの使い勝手：** `/compose`（`$EDITOR` で複数行プロンプトを作成）、`/rewind`（履歴を視覚的にたどり、ターンから分岐）、`/infobar` と `/timestamps`（設定が保持されるトグル）、`late --prompt "..."`（スクリプトから使えるセッション）。
* **完全一致 diff と Sentinel ガード：** 厳密な `search`/`replace` 編集で、不一致時は自動で自己修復します（編集は失敗をはっきり報告し、黙ってファイルを壊すことはありません）。さらにループを事前に検知し、軌道修正のヒントを与えます。
* **監査可能なサブエージェントのトランスクリプト：** オプトインで、すべてのワーカー実行のトランスクリプトとメタデータをディスクに保存できます。オーケストレーターのコンテキストを汚さずに、夜間ジョブのデバッグを完全に追跡できます。
* **ネイティブツールとエコシステム：** オフラインの `cl100k` BPE トークナイザーを内蔵。`.gitignore`/`.llmignore` を考慮したコードベース検索、オーバーヘッドなしの **MCP** と **Agent Skills**、ブランチごとに並行セッションを走らせる **Git Worktree** に対応しています。

---

## FAQ

<details>
<summary><b>他のコーディングエージェントにも、もうサブエージェントはあるのでは？</b></summary>

多くのツールでは、サブエージェントはメインのエージェントが都合次第で無視できる、任意の脇道にすぎません。Late は分離を**アーキテクチャとして強制**します。

* **計画ファーストの分解を強制：** コードに手を付ける前に、タスクを検証可能な最小単位のステップに分解します。
* **すぐに使える診断レポート：** サブエージェントは生のログではなく、構造化された要点のみのレポートを返すため、オーケストレーターは計画と検証だけに集中できます。
* **ツールレジストリの物理的な削減：** オーケストレーターにはファイル書き込みツールがなく、委譲を回避できません。サブエージェントにはオーケストレーション用のツールがなく、エージェントを再帰的に起動できません。

</details>

<details>
<summary><b>簡単な変更なら、メインのエージェントに直接編集させればよいのでは？</b></summary>

任意の委譲はアーキテクチャ上の境界にはならないからです。メインのエージェントがファイルを読み、ビルドを回し、diff を編集し、パッチを再試行することをメインのトラジェクトリ上でできてしまうと、その瞬間から実行ノイズが溜まり、推論は中途半端な修正へと劣化していきます。Late では直接編集そのものが不可能です。コードベースへの変更はすべて使い捨てのワーカーを経由するため、すべての目標が完了するまで中央のプランナーはクリーンなままです。

</details>

<details>
<summary><b>他のエージェントでも、プラグインを使えば同じワークフローを再現できるのでは？</b></summary>

できません。サードパーティのプラグインは、厳密な分離を前提に設計されていないオーケストレーションループの上で動きます。ツール名前空間の物理的な削減、シェル出力リダイレクトの AST レベルでのブロック、再帰しないフラットなワーカー分離（`Depth = 1`）は、モノリシックなハーネスの中でプロンプトや拡張フックを使っても再現できません。

</details>

<details>
<summary><b>小さなモデルや量子化されたローカルモデルで、本当に複雑な実務タスクをこなせるのですか？</b></summary>

はい。まさにそのために Late は作られました。

`llama-server` で **3-bit 量子化した 35B-A3B モデル**を使ってローカルで繰り返しテストしたところ、一貫した傾向が見られました。Late では、ワーカー全体で使う計算量が、オーケストレーターが保持する量をはるかに上回ります。代表的な実行例では、エージェント全体で **200,000 トークン以上**を消費しながら、オーケストレーターは **64k トークン未満**にとどまりました。そして、ファイル横断のリファクタリング、重複したロジック、見つけにくいリグレッションが絡み合った 6 ファイルにわたるマージコンフリクトを自律的に解決し、使い捨ての `late-podman` コンテナ内でビルドを通してすべてのテストをパスさせました。同じモデルは、モノリシックなハーネスでは何度も失敗していたタスクです。

コンテキスト容量を使い捨てのワーカーの計算量に置き換えることで、小さなローカルモデルでも 1 本のトラジェクトリの限界をはるかに超えるタスクをこなせるようになります。

</details>

<details>
<summary><b>エージェント間で情報が抜け落ちる「伝言ゲーム」にならないのですか？</b></summary>

実際にはむしろ逆です。サブエージェントは、具体的な変更内容、テスト結果、計画からの逸脱、覆された前提を、簡潔かつ構造化されたレポートで返すよう指示されています。

テストでは、`Qwen3.6-35B-A3B` やそのファインチューンモデルが返す情報だけで、オーケストレーターは失敗時にすぐ方針を切り替えられました。何千行もの grep、git コマンド、lint エラー、ビルドログを引き継ぐ必要はありません。モデルは変わっていません。変わったのは、意思決定に使うコンテキストを守るアーキテクチャです。

</details>

<details>
<summary><b>ツールの承認を毎回求められないようにするには？</b></summary>

`late --yolo`（`--i-promise-i-have-backups-and-will-not-file-issues` のエイリアス）で起動するか、`config.json` で `"permission-mode"` を設定してください。無人モードは公式サポート外です。詳しくは [ツール承認モード](docs/quickstart.ja.md#ツール承認モードpermission-mode) を参照してください。分離されたコンテナで完全に自律実行するには、[Podman で完全自律実行する](docs/quickstart.ja.md#podman-で完全自律実行する) をご覧ください。

</details>

<br>
<p align="center"><b>疑問は解決しましたか？ <a href="https://github.com/mlhher/late-cli">GitHub で Late に ⭐ を付けて</a>、他の人にも見つけてもらいましょう。</b></p>

---

## ライセンス

Late の目的はエンジニアリングのレバレッジを生み出すことであり、AI スタートアップに無料のインフラを提供することではありません。

* **開発者は無料で利用可能：** 商用を含むあらゆるプロジェクトのコードを書くために、Late を自由に使えます。生成された成果物はあなたのものです。
* **商用インフラとしての利用：** Late そのものを収益化することはできません。オーケストレーションエンジンを有料サービスに組み込むには、商用契約が必要です。*（2030 年 2 月 21 日に GPLv2 へ移行します。）*
