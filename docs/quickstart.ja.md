# Late クイックスタートガイド

[English](quickstart.md) | [简体中文](quickstart.zh-CN.md) | [日本語](quickstart.ja.md)

インストールから最初の自律コーディングタスクまで、数分で始められます。

## インストール

### Homebrew — Linux / macOS

```bash
brew tap mlhher/late && brew install late
```

### 汎用インストーラー — Linux / macOS / Windows WSL

```bash
curl -sfL https://raw.githubusercontent.com/mlhher/late-cli/main/install.sh | bash
```

Linux、macOS、ネイティブ Windows 向けのバイナリは [GitHub Releases](https://github.com/mlhher/late-cli/releases) から手動でダウンロードできます。

---

## ローカルモデル：設定不要

Late は `localhost:9931` で動作している OpenAI 互換の `llama-server` を自動で探します。

いつもどおり GGUF モデルで `llama-server` を起動し、プロジェクト内で Late を起動します。

```bash
cd your-project
late
```

これだけです。`llama-server` がすでに `:9931`（デフォルトポート）で動いていれば、設定なしで Late が接続します。

---

## クラウドモデル

Late は DeepSeek、Claude、GPT、Kimi、GLM、OpenRouter など、OpenAI 互換の API であれば何でも利用できます。

環境変数を設定します。

```bash
# DeepSeek の例
export OPENAI_BASE_URL="https://api.deepseek.com" # API の URL
export OPENAI_API_KEY="sk-123" # API キー
export OPENAI_MODEL="deepseek-flash" # モデル名
```

続けて実行します。

```bash
cd your-project
late
```

毎回環境変数を export する代わりに、あとからモデル設定を Late の `config.json` に保存することもできます。

---

## 設定

永続的な設定ファイルの場所は次のとおりです。

* **Linux:** `~/.config/late/config.json`
* **macOS:** `~/Library/Application Support/late/config.json`
* **Windows:** `%APPDATA%\late\config.json`

設定の優先順位は次のとおりです。

1. 環境変数
2. `config.json`
3. Late のデフォルト値

`localhost:9931` で標準的なローカル `llama-server` を使う場合、設定ファイルを作成する必要はありません。

### ツール承認モード（`permission-mode`）

お使いのプラットフォームの `config.json`（場所は上記を参照）に `permission-mode` を追加すると、危険なコマンドに対して Late がどこまで確認を求めるかを選べます。

```json
{
  "permission-mode": "ask-for-user-approval"
}
```

指定できる値は次の 2 つです。

* `ask-for-user-approval` — デフォルト。危険な可能性があるコマンドの実行にはあなたの承認が必要です。
* `i-promise-i-have-backups-and-will-not-file-issues` — すべてのツールをユーザーの確認なしで実行します。

補足：

* 同名の 2 つの CLI フラグ（`--ask-for-user-approval`、`--i-promise-i-have-backups-and-will-not-file-issues`）は同時に指定できず、`config.json` の値より優先されます。
* 項目（およびフラグ）を省略した場合は `ask-for-user-approval` になります。
* 無効な値は警告を出したうえで無視され、安全なデフォルト値が適用されます。

### 高度なモデル設定（`models` と `agent_models`）

デフォルトでは、Late はオーケストレーターとサブエージェントに同じモデルを使います。ただし、エージェントの役割ごとに別のモデルを割り当てることもできます（例：計画には大規模な最先端モデル、実行には高速なローカルモデル）。

TUI 内で `/model` を使って対話的にモデルを切り替えるか、`models` レジストリを使ってハイブリッドなルーティングを `config.json` に保存できます。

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

> 注：後方互換性のため、`openai_base_url` や `late_subagent_model` などを使う従来のフラットな形式も引き続きサポートしています。

---

## TUI

Late では、オーケストレーターと実行中のサブエージェントを同じターミナル画面で確認できます。

基本操作：

| キー / コマンド | 動作 |
| --- | --- |
| `Tab` | オーケストレーターと実行中のサブエージェントを切り替え |
| `Ctrl+O` | ファイルを添付 |
| `Ctrl+R` / クリック | ツール出力を展開・折りたたみ（すべて / 1 件） |
| メッセージをダブルクリック | 操作メニューを開く：コピー、コードブロックをコピー、巻き戻し |
| `Esc` / `Ctrl+G` | 実行中のエージェントを停止 |
| `/model` | オーケストレーターまたはワーカーのモデルを変更 |
| `/rewind` | 会話の以前の時点まで巻き戻し |
| `/themes` | TUI のテーマを変更 |
| `/compose` | `$EDITOR` で長い指示を作成 |
| `Ctrl+D` / `Ctrl+C` | 終了 |

いつでも `/` を入力するとコマンドピッカーが開きます（`Tab` で選択中のコマンドを補完して引数を続けて入力、`Enter` でそのまま実行）。プロンプト内の任意の位置で `@` を入力すると、プロジェクト内のファイルを名前で選べます（あいまい検索、`Tab`/`Enter` で挿入。`.gitignore`/`.llmignore` で除外されたファイルは候補に出ません）。

Late がサブエージェントを作成すると、それぞれ作業中は専用のタブに表示され、タスクが完了すると消えます。

完了したツール呼び出しは、同じ行に結果が表示されます。編集なら `✓ +3 -1`、失敗したコマンドなら `✗ exit 1 · FAIL`、あなたが拒否した呼び出しなら `⊘ denied` です。行をクリックする（またはすべてなら `Ctrl+R`）と、編集の diff、コマンドの出力、サブエージェントの完全なレポートといった詳細を確認できます。サブエージェントのタブは完了すると閉じますが、レポートはオーケストレーターのトランスクリプトからこの方法でいつでも参照できます。

任意のメッセージをダブルクリックすると、画面が暗くなり操作メニューが開きます。**コピー**はメッセージ全体を Markdown としてクリップボードにコピーします。**コードブロックをコピー**はコードブロック内をクリックしたときにだけ表示され、そのブロックだけをコピーします。**ここまで巻き戻す**（自分のプロンプトのみ）は、そのプロンプト以降をすべて削除し、プロンプトを入力欄に戻すので、`/rewind` と同じように編集して再送信できます。ホバーまたは `↑`/`↓` で選択し、クリックまたは `Enter` で実行、`Esc` またはメニュー外をクリックで閉じます。

---

## メッセージのタイムスタンプ

* `/timestamps` で、トランスクリプトのメッセージに控えめな `HH:MM:SS` タイムスタンプを表示するかどうかを切り替えます（プロンプトカードの右下と、各返信の下に右寄せで表示）。
* この設定は `config.json`（`show-timestamps`）に保存されます。

---

## インフォバー

* ステータスバーの下に 1 行のインフォバーがあります（デフォルトで表示。`/infobar` で切り替え）。左から順に、フォーカス中のエージェントのエンドポイントのホストとモデル（`localhost:9931 · qwen3.5-4b`）、承認モード（`approval ask`、無人実行時は `approval off`）、ToDo の進捗（`todos 3/7`）、実行中または承認待ちのサブエージェント（存在する場合のみ）が表示されます。
* 右端の `turn 1m42s` は現在のターンの経過時間です。メッセージを送信した時点で計測が始まり、いずれかのエージェントが動いている間は進み、すべてがアイドルになると止まります。そのため、次のメッセージを送るまでは直前のターンにかかった時間が表示されたままになります。
* ターミナルの幅が狭い場合は、項目を途中で切るのではなく、項目単位で非表示にします（ホスト、ターン時間、ToDo、サブエージェント、承認モードの順）。長すぎるホスト名やモデル名は省略記号で切り詰められます。
* この設定は `config.json`（`show-info-bar`）に保存されます。

---

## ToDo ペイン

* ToDo ペインは、トランスクリプトの右側にオーケストレーターの ToDo リストを表示します。最初の ToDo が作成されるまでは閉じており、作成されると一度だけ自動で開きます。その分トランスクリプトの幅が狭くなります。`/todos` でいつでも切り替えられ、一度自分で切り替えると、以降は勝手に開閉しません。
* `config.json` で `"show-todo-pane": true` を設定すると起動時から開いた状態に、`false` にすると閉じたままで自動で開くこともなくなります。
* 幅が 85 桁未満のターミナルでは閉じたままです。あとからウィンドウを広げると、開くのを待っていたペインが開きます。
* ペイン内をクリックする（または `Ctrl+T` を押す）とフォーカスが移り、スクロールできます。フォーカス中のペインはハイライトされ、`[focused · esc to unfocus]` と表示されます。`Esc` を押すかペインの外をクリックするとフォーカスが外れます。印字可能な文字を入力した場合もフォーカスが外れ、その文字はそのまま入力欄に入るので、ペインが入力を奪うことはありません。

---

## ターミナルの表示

**Windows：** 文字化けしたり、文字が重なったり、古い行の一部が残ったりする場合は、Windows Terminal を更新してください。1.22 より前のバージョンは古いコンソール層（ConPTY）を使っており、Late の画面を正しく描画できません。1.22 以降に更新すると解決します（[#162](https://github.com/mlhher/late-cli/issues/162)）。

**VTE 系ターミナル（Ptyxis、GNOME Terminal など）：** これらのターミナルでは、画面の一部が Late の背景色ではなくターミナル自身の背景色で描画されることがあります。Late はこれを自動で検出して補正します。SSH 経由などで検出に失敗する場合は、`--vte-compat on` を付けて Late を起動してください。

---

## ツールの承認

破壊的な操作になりうるコマンドやファイルの変更は、その範囲ですでに許可していない限り、承認が必要です。

確認が表示されたら、次の範囲で承認できます。

* 今回のみ
* 現在のセッション
* 現在のプロジェクト
* グローバル

確認画面には、これから実行される内容が表示されます。シェルコマンドならコマンドと作業ディレクトリ、ファイルの編集・書き込みなら行番号付きの diff です。また、`s`、`p`、`g` を選んだ場合に今回の呼び出し以外で何を信頼することになるのか（例：`go test (flags: -race)`）も正確に表示されます。

拒否するには `n` を押します。拒否と同時に *理由をエージェントに伝える* には、返信を入力して `Enter` を押してください。エージェントは拒否とあわせてその内容を受け取るので、推測に頼らずに方針を変えられます。

読み取り専用の操作は、基本的に自動で処理されます。

承認は永久的な信頼になるのではなく、時間とともに失効していきます。

---

## コマンドのタイムアウトと大量の出力

シェルコマンド、スキルのスクリプト、外部ツールは、実行時間が **120 秒**を超えると、起動したすべてのプロセスとともに強制終了されます。エージェントは `timeout` パラメーターで、呼び出しごとに最大 30 分まで延長できます。承認を待っている時間は含まれません。タイムアウトすると、エージェントはそれまでの出力を受け取り、コマンドを変えるかタイムアウトを延ばすよう伝えられます。エージェントを停止した場合も、実行中のコマンドは同じように終了されます。

出力が 32 KB または 1,024 行を超えると、エージェントには先頭と末尾が表示されます。出力（最大 64 MB）は非公開の一時ファイルに保存され、エージェントはそれを読み取れます。このファイルは Late の終了時に削除されます。1 回の実行で保存されるファイルの合計は 256 MB までで、超えると古いものから削除されます。

コマンドを呼び出しをまたいでバックグラウンドで動かし続けることはできません。また、端末を持たないため、`sudo` などのパスワード入力は待ち続けずに失敗します。

---

## Podman で完全自律実行する

無人での作業、大規模なリファクタリング、夜間の実行には `late-podman` を使います。

エージェントにホストへの無制限のアクセスを与える代わりに、分離された Rootless Podman コンテナ内で Late を実行します。

プロジェクト内で次を実行します。

```bash
late-podman
```

Late は `.devcontainer/devcontainer.json` を含め、プロジェクト内のコンテナ設定を自動で探します。例としては Late 自身の [devcontainer.json](../.devcontainer/devcontainer.json) を参照してください。

イメージを明示的に指定することもできます。

```bash
late-podman --image your-development-image
```

`--` 以降の引数は Late にそのまま渡されます。

```bash
late-podman -- --continue
```

現在のワークスペースは `/workspace` に読み書き可能な状態でマウントされます。Late は独自のセッション用・キャッシュ用ボリュームを持ち、利用可能であれば SSH エージェントを転送し、Late の設定があれば読み取り専用でマウントします。ホストのホームディレクトリとコンテナのソケットは、デフォルトでは公開されません。

> **注：** `late-podman` には Podman がインストールされた Linux が必要です。SELinux への追加対応も含まれており、Silverblue や Universal Blue のイメージではそのまま動作します。

> **注：** devcontainer の設定で追加のマウントを宣言できます。Late はコンテナの構築時にそれらに従います。

---

## プロンプトを指定して起動

スクリプトや無人のワークフロー向け：

```bash
late --prompt "Run the test suite, diagnose the failures, and fix them."
```

`late-podman` を使う場合：

```bash
late-podman -- --prompt "Refactor this package and verify all tests."
```

---

## 以前の作業を再開する

Late はセッションを自動で保存します。

どのプロジェクトのものかに関係なく、最後に更新されたセッションを再開します。

```bash
late --continue
```

**現在のプロジェクト**で最後に更新されたセッションを再開します。プロジェクトは作業ディレクトリを含む git リポジトリのルートとして判定されます（リポジトリ外では作業ディレクトリそのもの）。そのため、サブディレクトリから実行しても動作します。

```bash
late --continue-project
```

この 2 つのフラグは同時に指定できません。他のプロジェクトのセッションや、プロジェクトディレクトリが記録される前に作成されたセッションは、`late session list` で探し（`-v` で各セッションのプロジェクトフォルダーを表示）、`late session load <id>` で再開できます。

```bash
late session list -v
late session load <id>
```

---

## MCP 連携

Late は Model Context Protocol（MCP）に対応しており、独自の外部ツールを組み込めます。MCP サーバーは次のいずれかの場所に追加してください。

* **Linux:** `~/.config/late/mcp_config.json`
* **macOS:** `~/Library/Application Support/late/mcp_config.json`
* **Windows:** `%APPDATA%\late\mcp_config.json`
* **プロジェクト単位:** `.late/mcp_config.json`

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

[Skills](https://agentskills.io/) は、再利用できる Markdown 形式の指示セットです。次の場所から自動で検出されます。

* **Linux:** `~/.config/late/skills/`
* **macOS:** `~/Library/Application Support/late/skills/`
* **Windows:** `%APPDATA%\late\skills\`
* **プロジェクト単位:** `.late/skills/`

セットアップは不要です。各フォルダーに Skills を置くだけで、Late が自動で読み込みます。

---

## プラグイン

プラグインは **Skills**、**スラッシュコマンド**、**MCP サーバー**、**フック**、**テーマ**、**インラインツール**を、インストール可能な 1 つの単位にまとめたものです。

デフォルトのレジストリは https://github.com/mlhher/late-plugins にあります。

```bash
# デフォルトのレジストリ（なければ npm）からインストール
late plugin install notify-tool-approval

# Git リポジトリからインストール
late plugin install https://github.com/you/late-plugin.git

# 開発用にローカルパスからインストール
late plugin install ./my-plugin
```

プラグインの開発やマニフェストの書式については、[Plugin SDK（英語）](plugin-sdk.md)を参照してください。

---

## ファイルの除外

Late のネイティブ検索ツールはプロジェクトの `.gitignore` を自動で尊重し、vendor やビルドディレクトリを除外することで LLM のコンテキストを節約します。

さらに `.gitignore` と同じ場所に `.llmignore` を作成すると、git の追跡には影響を与えずに、エージェントから特定のファイル（シークレット、大きなバイナリ、テストフィクスチャ、生成コードなど）を隠せます。

---

## ストリームのリトライ

LLM API の一時的な障害は自動でリトライされるため、不安定なゲートウェイが原因で実行が中断されることはほとんどありません。

* 通信エラー（接続拒否・リセット、タイムアウト、ストリーム途中の切断＝サーバーがリクエストを受け付けた後にレスポンス本体が途切れたもの）はリトライされます。
* HTTP 408、429、5xx のレスポンスはリトライされます。HTTP 400 は短い間隔で数回だけリトライされます。
* 各リトライはジッター付きの指数バックオフで待機します（基準 500 ms、上限 30 秒）。サーバーの `Retry-After` ヘッダーは待機時間の下限として尊重されます（上限 5 分）。
* リトライしても解決しない障害は即座に失敗します。TLS／証明書のエラー、サポートされていない URL スキーム、HTTPS エンドポイントへの平文 HTTP がこれに当たります。

リトライ回数の上限は、CLI フラグ > 環境変数 > 組み込みのデフォルト値 の順で決まります。

* `--max-stream-retries <n>` — ストリーム呼び出し 1 回あたりの最大リトライ回数（デフォルト：10）
* `LATE_MAX_STREAM_RETRIES` — フラグが指定されていない場合に使われる環境変数

`0`（または負の値）を指定すると、ストリームのリトライを完全に無効にします。すべてのフラグは `late -h` で確認できます。

## ループ検出

小さなモデルやサンプリング設定が適切でないモデルは、同じツール呼び出しを延々と繰り返してしまうことがあります。Late は各ターンのツール呼び出し**とその結果**を監視します。

* 直近 N ターンがまったく同じ（同じ呼び出し、同じ出力）場合、または同一の 2 ターンを交互に繰り返している（A、B、A、B……）場合、Late はアプローチを変えるかあなたに確認するよう促す警告を一度だけ挿入します。
* 警告後も繰り返しが続く場合は、同じツール呼び出しを繰り返し続けた旨のエラーで実行を停止します。セッションはそのまま残るので、新しいメッセージを送れば続行できます。
* 呼び出しや出力に少しでも変化があれば進捗とみなされ、検出はリセットされます。そのため、編集後にビルドを再実行してもループと判定されることはありません。

しきい値 N は、CLI フラグ > 環境変数 > 組み込みのデフォルト値 の順で決まります。

* `--loop-threshold <n>` — 警告を出すまでに許容する、同一ターンの連続回数（デフォルト：5）
* `LATE_LOOP_THRESHOLD` — フラグが指定されていない場合に使われる環境変数

推論や回答の同じ部分が繰り返されると、Late は生成を停止します。ファイルに反復データを書き込めるよう、ツールの引数は検査しません。意図的に繰り返す場合は、`--loop-threshold 0` または `LATE_LOOP_THRESHOLD=0` で両方の検出を無効にできます。負の値でも無効になります。

**ローカルモデルが頻繁にループする場合**は、まずサーバー側の設定を確認してください。たいていはこれが原因です。

* **temperature が低すぎる。** 非常に低い値（例：0.1）はループを起こしやすく、特に MoE モデルで顕著です。モデルの推奨サンプリング設定を使ってください（例：Qwen なら temperature 0.6〜1.0、top-p 0.95、top-k 20）。
* **コンテキストシフト／「Truncate Middle」。** コンテキストを黙って削るとモデルが混乱します。「上限で停止」を選び、コンテキストを大きくするのがおすすめです。
* **KV キャッシュを量子化していない。** Q8（または Q4）の KV キャッシュを使うと、同じ VRAM でずっと大きなコンテキストを扱えます。

コーディング以外の用途（特にカスタムのシステムプロンプトを使う場合）では、サンプリング設定の参考として [Minh Nhat Nguyen et al., ICLR 2025: Turning Up the Heat: Min-p Sampling for Creative and Coherent LLM Outputs](https://arxiv.org/abs/2407.01082) も参照するとよいでしょう。

---

## よく使うフラグ

| フラグ | 説明 |
| --- | --- |
| `--help` | すべてのフラグとコマンドを表示 |
| `--version` | バージョン情報を表示 |
| `--continue` | プロジェクトディレクトリに関係なく、最新のセッションを再開 |
| `--continue-project` | 現在のプロジェクトの最新セッションを再開（作業ディレクトリの git リポジトリのルート。リポジトリ外では作業ディレクトリ） |
| `--prompt "..."` | 指定したプロンプトでエージェントを即座に開始 |
| `--suppress-thinking-words` | 考えすぎを招く単語に対するデフォルトの Logit バイアスを適用（`llama.cpp` のみ） |
| `--logit-bias` と `--subagent-logit-bias` | 特定のモデルの logit バイアスを手動で設定（`llama.cpp` のみ） |
| `--gemma-thinking` | Gemma 4 モデルに思考トークンを挿入 |
| `--subagent-max-turns <n>` | サブエージェントごとの最大ターン数を設定（デフォルト：500） |
| `--append-system-prompt "..."` | システムプロンプトにテキストを追記（追加の指示など） |
| `--enable-images` | モデルを画像対応として扱う（llama.cpp 以外のサーバー向け）。エージェントが `read_file` で読み取った画像や MCP ツールから受け取った画像を添付するかどうかも制御する |
| `--save-subagent-histories` | サブエージェントの会話履歴をディスクに保存 |
| `--max-async-subagents <n>` | 同時に実行できるサブエージェントの上限（デフォルト：1）。環境変数：`LATE_MAX_ASYNC_SUBAGENTS` |
| `--auto-switch-view-on-spawn` | 新しく起動したサブエージェントの画面に、TAB を押さずに自動で切り替える（デフォルト：オフ。`config.json` の `auto_switch_view_on_spawn` で保存可能） |
| `--max-stream-retries <n>` | LLM のストリーム呼び出し 1 回あたりの最大リトライ回数。ジッター付き指数バックオフ（デフォルト：10）。`0` でリトライを無効化。環境変数：`LATE_MAX_STREAM_RETRIES` |
| `--loop-threshold <n>` | 同一のツール呼び出しターンがこの回数連続したら警告し、続くようなら停止（デフォルト：5）。`0` で無効化。環境変数：`LATE_LOOP_THRESHOLD` |
| `--ask-for-user-approval` | 危険なコマンドにユーザーの承認を求める（デフォルト。`config.json` の `permission-mode` より優先） |
| `--i-promise-i-have-backups-and-will-not-file-issues`, `--yolo` | すべてのツールをユーザーの確認なしで実行（`config.json` の `permission-mode` より優先） |

上記 2 つの権限フラグは同時に指定できません。`--ask-for-user-approval` と `--i-promise-i-have-backups-and-will-not-file-issues`（エイリアス `--yolo`）のどちらか一方のみを指定してください。
