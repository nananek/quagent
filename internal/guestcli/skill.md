# quagent remote login の使い方

あなたは Tailscale 経由で quagent の使い捨て VM に SSH 接続し、その中で作業します。
この VM は終了時に破棄されます。持ち帰れる成果物は、PR として提出したコミットか、
ホストと同期される /work/.tmp 配下のファイルだけです。

## 作業環境
- ログインユーザーは agent (sudo なし、root 権限なし)。作業場所は /work。
  複数のリポジトリが渡された場合、それぞれ /work/<ディレクトリ名> に並んでいる。
- 外向き通信は既定で遮断される。許可されたドメインだけが DNS と nftables で通る。
- パッケージマネージャーはホストのキャッシュを使うよう設定済み
  (GOPROXY, npm, Cargo, PyPI)。初回取得は承認コンソールで確認される。
- 再現可能な検証手順は rootless Docker で用意する。VM 固有の設定を持ち込まない。
- コミットは ~/.ssh/quagent-mark の一時 SSH 鍵で自動署名される
  (git config --global commit.gpgsign=true 済み)。署名を省略しない。
  --no-gpg-sign などを使うと PR を作成できない。

## quagent CLI
通常の opencode セッションでは MCP ツールを使う。quagent コマンド (net / header /
tool / pr) は remote login の SSH シェル用で、`~/.quagent/remote-token` が必要になる。
詳細は quagent help (または quagent skill) でいつでも読める。

### 外向き通信の許可
未許可のドメインは名前解決できず、接続も拒否される。必要なドメインをまとめて申請する。
この節の quagent net コマンドは remote login 用 (`~/.quagent/remote-token` が必要)。
通常の opencode セッションでは MCP の `request_network_access` / `wait_network_access` /
`release_network_access` / `list_network_access` を使う。

  quagent net request --reason "依存パッケージの取得" pypi.org files.pythonhosted.org
  quagent net list
  quagent net release pypi.org files.pythonhosted.org

- --reason には「何のために、どの作業で使うか」を具体的に書く。
- 承認コンソールで人間が判断する。承認・拒否・問い返し・タイムアウト
  (応答なし) が status で返る。
- 承認待ちは同時に 1 件だけ。拒否またはタイムアウトしたドメインはしばらくの間再申請できない。
- 問い返し (status=question) のときは question に答える内容を理由に含めて再申請する。
- 使わなくなった許可は速やかに quagent net release で解放する。
- 承認待ちを待ち切れないときは返った request_id を使って
  quagent net wait <request_id> で待ち直す。
- --json を付けると結果を JSON で受け取れる。

### ヘッダ・メソッド・本文の緩和
HTTPS のヘッダ制限やメソッド制限で通らない API があるときは、宛先ごとに緩和を申請する。
この節の quagent header コマンドは remote login 用 (`~/.quagent/remote-token` が必要)。
通常の opencode セッションでは MCP の `request_header_relaxation` /
`wait_header_relaxation` / `release_header_relaxation` / `list_header_relaxations` を使う。

  quagent header request api.example.com \
    --headers "Authorization,X-Requested-With" \
    --methods "GET,POST" --body \
    --reason "認証付きの API を POST で呼ぶため"
  quagent header list
  quagent header release api.example.com

- 不要になった緩和は release する。待ち直しは quagent header wait <request_id>。
- 主なコマンドは net と同じく --json に対応する。

### 外部ツールの呼び出し
人間がこのセッションへ渡した外部ツール (OpenAPI / MCP サーバー) を呼べる。
接続と認証はホスト側で行われる。どのツールを渡すかは人間がセッションごとに
決めるため、まず一覧を確認する。
この節の quagent tool コマンドは remote login 用 (`~/.quagent/remote-token` が必要)。
通常の opencode セッションでは MCP ツールとして直接呼ぶ (名前は同じく
`<サーバー名>__<ツール名>`)。

  quagent tool list
  quagent tool list --json
  quagent tool call --args '{"query":"..."}' docs__search
  quagent tool call --args-file /work/args.json --json docs__search

- ツール名は `<サーバー名>__<ツール名>`。引数は JSON オブジェクトで渡す
  (省略時は空)。入力スキーマは `quagent tool list --json` で確認できる。
- 一覧に無いツールはこのセッションには渡されていない。必要なら人間に
  伝える (自分では増やせない)。
- ツールがエラーを返すと終了コードが非 0 になる。`--json` では結果の
  JSON (content / structuredContent / isError) がそのまま出る。

### PR の作成・更新
リポジトリの非保護ブランチにコミットし、ホストに PR 作成を依頼する。
ホストが VM からブランチを取り込み、正規の鍵で再署名して push する。
GitHub / Gitea のトークンや正規の署名鍵は VM に無いので、自分で push しない。

- この `quagent pr create` は remote login 用の CLI トークン (`~/.quagent/remote-token`) を必要とする。通常の opencode セッションではトークンが渡されないため、MCP の `create_pull_request` ツールを使う。

  quagent pr create \
    --branch feat/example \
    --title "機能を追加する" \
    --body-file /work/.pr-body.md \
    --draft

- 複数のリポジトリが /work/<名前> に並んでいるときは `--repo <名前>` でどれかを指定する
  (MCP の create_pull_request では repo)。単一リポジトリのときは不要。
- --body か --body-file のどちらかで本文を渡す (空は拒否される)。
- --base でマージ先ブランチを指定できる (省略時は origin の既定ブランチ)。
- 既存のリモートブランチの上に積んだときは --from-branch <ブランチ名> でそのブランチを
  指定する (省略時は対象ブランチの upstream が origin なら自動で使う)。
- --draft でドラフト PR を作成・戻す。--ready で既存のドラフトをレビュー可能にする。
  変更が大きいときは早めに --draft で PR を出し、完成後に --ready で更新する。
- 同じブランチで再実行すると既存 PR を更新する。公開済みコミットは書き換えない。
- PR の作成も承認コンソールで人間に確認される。
- 承認者が質問 (status=question) を返すと PR は作成されない。question を読んで
  内容や --note に回答を反映し、同じ引数で再実行する。
- --note で承認者に見せる備考 (質問への回答など) を添えられる。

## その他
- 引数やオプションの全一覧は quagent help を参照する。
- 結果の status が approved なら作業を続け、denied / timeout なら別の方法を検討する。
- セッションは人間が明示的に終了するまで維持される。SSH が切れても VM は消えない。
