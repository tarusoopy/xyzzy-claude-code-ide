# xyzzy 用 Claude Code 連携 (試作版 0.1.1)

xyzzy から Claude Code CLI に接続して、VS Code 拡張機能のように使うための試作です。
claude-code-ide.el と同じ仕組み（Claude Code の IDE 連携プロトコル）を使っています。

```
Windows のコンソール: claude ──WebSocket(MCP)── xyzzy-claude-bridge.exe ──標準入出力── xyzzy (claude-ide.l)
                       ~/.claude/ide/<port>.lock を中継プログラムが作る
```

xyzzy の中でターミナルを動かす必要はありません。claude は普通のコンソールで動かします。

変更履歴は [CHANGELOG.md](CHANGELOG.md) にあります。

## できること

| 機能 | 内容 |
|---|---|
| 選択範囲の共有 | xyzzy で選択した範囲（なければカーソル位置）が Claude に伝わる。claude の入力欄の下に表示される |
| @参照の挿入 | `M-x claude-ide-send-at-mention` で、選択範囲（なければ現在行）を `@ファイル#L10-20` として claude の入力欄に入れる |
| 変更案の確認 | Claude がファイルを編集するとき、xyzzy に差分と変更案が表示される。`C-c C-c` で採用、`C-c C-k` で却下。変更案は編集してから採用できる |
| ファイルを開く | Claude が「このファイルを開いて」と言うと、xyzzy で該当行を開く |

## ファイル構成

| パス | 内容 |
|---|---|
| `bridge/` | 中継プログラムのソース（Go、標準ライブラリのみ） |
| `bin/xyzzy-claude-bridge.exe` | ビルド済みの中継プログラム |
| `lisp/claude-ide.l` | xyzzy 側の Lisp（UTF-8 で管理。インストール時に Shift_JIS に変換） |
| `install.ps1` | xyzzy の site-lisp にコピーするスクリプト |
| `test/fake_cli_test.py` | Claude Code と xyzzy のふりをして中継プログラムを試すテスト |
| `CHANGELOG.md` | 変更履歴 |

## 準備

1. Claude Code CLI（`claude` コマンド）をインストールし、コンソールから `claude` が起動できるようにしておきます。
2. 中継プログラムをビルドします（`bin` にビルド済みのものがあれば不要）。

   ```powershell
   cd bridge; go build -trimpath -ldflags "-s -w" -o ..\bin\xyzzy-claude-bridge.exe .
   ```

3. xyzzy に入れます。xyzzy の場所が違う場合は `-XyzzyDir` で指定します。

   ```powershell
   powershell -ExecutionPolicy Bypass -File install.ps1
   ```

4. `.xyzzy` に次を追加して、xyzzy を再起動します。

   ```lisp
   (require "claude-ide")
   ;; キー設定の例
   (global-set-key '(#\C-c #\a) 'claude-ide-send-at-mention)
   ```

### 新しい版に更新するとき

1. **先に xyzzy を終了します。** 中継プログラムが動いたままだと exe を上書きできず、インストールが途中で失敗します。
2. もう一度 `install.ps1` を実行してから、xyzzy を起動します。

## 使い方

1. xyzzy で `M-x claude-ide-start` を実行し、作業するフォルダ（プロジェクトのルート）を指定します。
   ミニバッファに「準備完了 (port 番号)」と出れば起動しています。
2. claude を接続します。次のどちらかの方法を使います。
   - **方法 A**：`M-x claude-ide-launch-claude` を実行します。新しいコンソールで claude が起動し、自動で接続されます。
   - **方法 B**：自分で開いたコンソール（Windows Terminal など）で、手順 1 と同じフォルダに移動して `claude` を起動します。`/ide` を実行して「xyzzy」を選びます。
3. 接続するとミニバッファに「Claude Code が接続しました」と出ます。
4. 終わるときは `M-x claude-ide-stop` を実行します（xyzzy を終了したときも自動で止まります）。

### うまく動かないとき

- `*Claude IDE Log*` バッファに中継プログラムのログが出ています。
- 「関数が定義されていません: write-string」とログに出て何も送信されないのは、0.1.0 の不具合です。0.1.1 以降に更新してください。
- 「ファイルに関連付いたバッファではありません」と出るのは、`*scratch*` やログなど、ファイルを開いていないバッファで `claude-ide-send-at-mention` を実行したときです。送りたいファイルのバッファに切り替えてから実行してください。
- 選択範囲やカーソル位置が自動で伝わるのは、`claude-ide-start` で指定したフォルダの中のファイルだけです。

## 設定できる変数

| 変数 | 初期値 | 意味 |
|---|---|---|
| `*claude-ide-bridge-path*` | `site-lisp/claude-ide/xyzzy-claude-bridge.exe` | 中継プログラムの場所 |
| `*claude-ide-claude-command*` | `"claude"` | 方法 A で起動するコマンド |
| `*claude-ide-share-cursor*` | `t` | 選択していないときもカーソル位置を送る |
| `*claude-ide-selection-interval*` | `0.3` | 選択範囲を送る間隔（秒） |
| `*claude-ide-max-selection-chars*` | `20000` | 送る選択テキストの上限 |

## テスト

中継プログラムだけを試すテストです（xyzzy も claude も不要）。

```powershell
python test\fake_cli_test.py (Resolve-Path bin\xyzzy-claude-bridge.exe)
```

## 試作版の制限

- **IDE 連携プロトコルは非公式です。** VS Code 拡張と claude-code-ide.el の実装に合わせていますが、Claude Code の更新で変わる可能性があります。
- **差分表示は UTF-8 のファイル前提です。** Shift_JIS のファイルは差分が文字化けします（変更案バッファ自体は正しく表示されます）。
- **改行コード**：採用時に返す内容は LF 改行です。CRLF のファイルがどう書き戻されるかは Claude Code 次第です。
- **診断情報（getDiagnostics）は常に空です。** xyzzy に LSP のような仕組みがないためです。
- 採用後、xyzzy で開いているファイルは自動では再読み込みされません。xyzzy の「ファイルが更新された」確認に従ってください。
- xyzzy を強制終了すると `~/.claude/ide/` に lock ファイルが残りますが、次回の起動時に自動で消えます。
- 選択範囲は xyzzy の「セレクション」（Shift+カーソルなど）だけが対象です。マークとポイントのリージョンは対象外です。矩形選択はカーソル位置だけが伝わります。
