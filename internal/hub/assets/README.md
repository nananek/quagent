# hub のブラウザ資産

`index.html` / `sessions.html` / `settings.html` / `session_detail.html` / `startup.html` /
`login.html` / `app.css` / `app.js` / `login.js` / `passkey.js` / `theme.js` は quagent 本体に同梱しています
(`internal/hub/assets.go` の `//go:embed`)。`theme.js` は描画前にテーマを確定するための
自前スクリプトです (CSP でインライン script を使えないため外部ファイルにしています)。
`passkey.js` は WebAuthn の challenge / credential id の base64url 変換と応答の
組み立てをログイン (`login.js`) とパスキー管理 (`app.js`) で共有します。`images.js` は
ベースイメージ管理画面 (`images.html`) の一覧・更新・削除を扱います。`login.js` は
ログイン画面のパスワードログインとパスキーログインを、`app.js` は設定画面の
パスキーセクション (一覧・登録・名前変更・削除)、構造化されたセッション操作画面
(`session_detail.html`) の端末・承認パネル・終了操作、起動ログ画面 (`startup.html`) の
ポーリングとフォーク、端末画面 (`index.html`) の詳細ダイアログと終了操作を扱います。
セッション一覧・端末画面・構造化された操作画面の終了ボタンは、共通の確認ダイアログ
(`<dialog>`) で確定したときだけ既存の終了 API を呼びます。`/session/<ID>/detail` は
端末画面 (remote agent は `/sessions/<ID>`) へ転送します。
端末表示に使う
次のファイルは本体の実装とは独立に更新できるよう、
`make hub-assets` で取得して同梱しています。

| ファイル | 取得元 | ライセンス |
| --- | --- | --- |
| `xterm.js` | `@xterm/xterm` 5.5.0 (`lib/xterm.js`) | MIT |
| `xterm.css` | `@xterm/xterm` 5.5.0 (`css/xterm.css`) | MIT |
| `addon-fit.js` | `@xterm/addon-fit` 0.10.0 (`lib/addon-fit.js`) | MIT |
| `XTERM-LICENSE` | `@xterm/xterm` 5.5.0 (`LICENSE`) | MIT |

版を上げるときは `Makefile` の `XTERM_VERSION` / `XTERM_FIT_VERSION` を書き換えて
`make hub-assets` を実行します。

- 取得物は**改変せずそのまま**同梱しています (末尾の `sourceMappingURL` は
  マップを同梱していないため開発者ツールで 404 になりますが、動作に影響は
  ありません)。
- xterm.js は CSP の `script-src 'self'` で動きます (`eval` / `new Function` を
  使いません)。`<style>` を注入するため `style-src` には `'unsafe-inline'` が
  必要です (`internal/hub/hub.go` の `csp` を参照)。
- `make hub-assets` を実行していない場合でも hub は起動し、承認パネルは動作
  します。端末ビューだけが「未同梱」の案内表示になります。
