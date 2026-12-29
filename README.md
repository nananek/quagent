# quagent

quagent は、外向き通信をホスト側で厳格に遮断した使い捨て QEMU VM 上で、コーディングエージェント（opencode、Claude Code、agy、Codex）を自律かつ安全に動かすための実行環境です。外部エージェントに VM を提供する remote login モードにも対応します。

対象読者は、Linux 環境で各種コーディングエージェントを安全に動かしたい開発者です（Linux 基本コマンドと tmux の操作を前提とします）。初回は「特徴」から「基本操作」までを通して読み、それ以降は必要に応じて参照してください。疑問や不具合は [GitHub Issues](https://github.com/nananek/quagent/issues) へお寄せください。

## 目次

- [特徴](#特徴)
- [動作環境](#動作環境)
- [インストール](#インストール)
- [基本操作](#基本操作)
- [実行モード](#実行モード)（本番コピー / リモートリポジトリ / remote login / Web 遠隔操作）
- [LLM 接続](#llm-接続)
- [外部通信と承認](#外部通信と承認)
- [セキュリティ機能](#セキュリティ機能)
- [PR 作成と再署名](#pr-作成と再署名)
- [拡張機能](#拡張機能)
- [トラブルシューティング](#トラブルシューティング)
- [関連ドキュメント](#関連ドキュメント)
- [ライセンス](#ライセンス)

## 特徴

- **ホスト側での厳格な通信遮断:** 未許可のアウトバウンド通信は VM の外側ですべて遮断されます。ゲスト OS 内の root 権限からもルールを参照・改変できません。
- **機密情報を VM に渡さない:** API キーや Git 署名鍵はホスト側のプロキシが保持し、VM 内には一時認証トークンのみを渡します。
- **完全使い捨ての VM 環境:** セッションごとにスナップショットから起動し、終了時に破棄されます。
- **安全な PR 作成:** VM 内で作成されたコミットをホスト側が検証し、正規の鍵で再署名して GitHub / Gitea へ push します。

アーキテクチャや脅威モデルの詳細は [docs/design.md](docs/design.md)、開発やコーディング指針については [docs/development.md](docs/development.md) を参照してください。

## 動作環境

- **仮想化・名前空間:** `qemu-system-x86_64` (KVM), `qemu-img`, `xorriso`, `slirp4netns`, `unshare` / `nsenter` / `prlimit` (util-linux), `nft`, 非特権ユーザー名前空間, vsock (`/dev/vhost-vsock`)
- **ツール・CLI:** `git`, `tmux` (GitHub へ PR を作る場合は `gh`。Gitea / Forgejo は追加の CLI 不要)
- `nft` が PATH に無い環境 (Debian で `/usr/sbin/nft` にある場合など) では、設定ファイル最上位の `nft_bin` で場所を指定してください (任意。省略すると PATH から探します)
- **イメージビルド時:** `gpg` / `gpgv` (全レシピで署名検証), OVMF (UEFI レシピを使う場合)

## インストール

```sh
make build                     # bin/quagent (VM 内にも持ち込むため CGO_ENABLED=0 の静的リンクでビルド)
make install                   # ~/.local/bin/quagent にインストール (PREFIX で変更可)
```

まずは `make build` でバイナリを作成し、`quagent` を実行してベースイメージのビルドと対話セッションを試してください。

## 基本操作

### 起動（TUI / CLI）

対象リポジトリのディレクトリで `quagent` を実行すると TUI が起動します。

```sh
cd <repo> && quagent           # TUI: 起動設定とベースイメージ管理
```

CLI から直接操作することも可能です。

```sh
quagent image recipes          # 利用可能なレシピ (OS) の一覧表示
quagent image build arch       # ベースイメージのビルド (--refresh 対応)
quagent image ls / rm IMAGE    # ビルド済みイメージの一覧表示・削除
quagent cache ls / clean       # キャッシュの一覧表示・全削除
quagent run --image arch       # VM を起動 (--mount-tmp: .tmp をホスト・ゲスト間で同期)
quagent run --repo ~/src/api --repo ~/src/web
                               # 複数リポジトリを /work/api と /work/web に横並びで渡す
quagent run --copy --work-size 20G
                               # git ではないディレクトリをデータごと /work へコピー
quagent hub                    # Web 遠隔操作モードを起動 (Tailscale 越しにブラウザから操作)

```

- **対象ディレクトリの初期値:** TUI を実行したカレントディレクトリです。git 管理下なら toplevel を「git の履歴ごと」、そうでなければそのディレクトリを「そのままコピー」の初期値にします。前回の起動先は引き継ぎません（カレントディレクトリを取れないときだけ前回の値を使います）。
- **複数リポジトリ:** CLI では `--repo` を繰り返し指定します。TUI では「対象ディレクトリ」に実行カレントとその直下のディレクトリがチェック項目として並ぶので、渡すものを選びます（git モードでは直下の git リポジトリを初期選択します）。CLI で複数の git リポジトリが直下に並ぶ親ディレクトリを 1 つ指定してまとめて渡すこともできます。1 つだけなら従来どおり `/work` 直下に、複数なら `/work/<ディレクトリ名>` に横並びに置きます。`--copy` で複数指定した場合も同じ並びになります。複数指定時の `--mount-tmp` は、全リポジトリが同じ親ディレクトリの下にあるときその親の `.tmp` と `/work/.tmp` を受け渡します。PR を作る場合は `create_pull_request` の `repo`（remote login の CLI は `quagent pr create --repo`）でディレクトリ名を指定します。
- **操作:** キーボードでもマウスでも操作できます。選択肢や「起動 / 戻る」のボタンはクリックで選べ、ホイールで一覧や説明を送れます。キーボードは Tab / ↑↓ で移動、Enter で決定、Space で複数選択の切り替え、a / n で複数選択の全選択 / 全解除、Esc で戻る、Ctrl-C で中断です。
- **イメージの管理:** 初回起動時など利用可能なイメージが存在しない場合は、管理画面（ベースイメージの管理）へ案内されます。CPU コア数やメモリ容量の指定、不要イメージの一括削除（prune）が可能です。ビルドは毎回レシピから新しく焼き直します。
- **対応エージェント:** `quagent run` では `--agent` オプション（TUI でも選択可）でエージェントを指定します。
  - `opencode` (既定。VM 内で `opencode --auto /work` の TUI を起動し、同じ TUI が立ち上げるバックグラウンドサービスへホスト側プロキシ経由のブラウザ Web UI / HTTP API からも接続できる)
  - `claude` (Claude Code、`--dangerously-skip-permissions` 付与)
  - `agy` (Antigravity CLI、`--dangerously-skip-permissions` 付与)
  - `codex` (Codex CLI、`--dangerously-bypass-approvals-and-sandbox` 付与)
  - `none` (VM 内でエージェントを自動起動せず、API 中継も提供しない。remote login と組み合わせて使う)
  ※ VM による強固な隔離環境下で動作するため、エージェント側の実行前プロンプト確認はスキップして自律実行されます。
  ※ remote login (Tailscale 経由の SSH) は `--remote` でエージェントの選択とは独立に有効化できます (後述)。旧 `remote` の指定は廃止したため、`--agent none --remote` へ移行してください。

### opencode をブラウザから使う

`--agent opencode`（既定）では、VM 内で `opencode --auto /work` の TUI を起動します。TUI はバックグラウンドサービス (`opencode serve --service`) を立ち上げ、VM の `service.json` に待ち受け URL とパスワードを書きます。ホスト側のプロキシがこのサービスへ中継するので、TUI とブラウザの Web UI / HTTP API の両方から操作できます。

- **ローカルのブラウザ:** run を起動すると `opencode web: http://127.0.0.1:<ポート>/?password=<トークン>` が表示されます。この URL を手元のブラウザで開くと、opencode の Web UI でセッションの閲覧・操作ができます。URL のトークンは run ごとに変わり、初回に開くと URL から消去されてブラウザに保存されます。
- **HTTP / SSE API:** 同じアクセストークンを Basic 認証 (`opencode:<トークン>`) に使って直接叩けます（例: `curl -u "opencode:<トークン>" http://127.0.0.1:<ポート>/api/session`）。イベントストリームは `GET /api/event` (SSE) です。トークンは表示された URL の `password` クエリと同じです。
- **hub 経由 (`--hub`):** セッション詳細画面の上部ツールバーに「端末を開く」、OpenCode セクション内に「OpenCode を開く」ボタンがあり、端末画面 (`/session/<セッション ID>`) と OpenCode の Web UI を切り替えられます。「OpenCode を開く」は hub とは別オリジン (通常は同じホストの別ポート、Tailscale では別 HTTPS ポート) で配信し、VM 制御の HTML を hub と同じオリジンで実行しないようにしています。別オリジン側は hub のセッション Cookie と Origin 検査で守り、上流の Set-Cookie は中継しません。hub 本体の `/opencode/<ID>/...` には従来どおり CSP sandbox 付きの隔離ページを残しています。OpenCode セクションには hub が VM の opencode HTTP API (`GET /api/session`) を代理で呼んで取得したセッション一覧 (タイトル・更新時刻・ディレクトリ) を表示し、ターン実行中 (`time.busy > time.idle`) のセッションには実行中インジケーターを出します。SSH コマンド履歴と OpenCode は同じ枠のタブで切り替え表示し、既定は OpenCode タブを見せます。承認パネルは従来どおり hub のセッション画面に残ります。
- **待ち受けと認証:** ローカルのプロキシは `127.0.0.1` にだけ待ち受け、パスを正規化してから root と明示的な静的資産以外の全リクエストにアクセストークンを要求します。Host / Origin の検査と Referer・Cookie の除去も行います。VM 内の `service.json` にあるパスワードは VM にだけ置き、ブラウザには渡しません。サービスが再起動してパスワードが変わったときは、上流の 401 を契機に VM の `service.json` を読み直して 1 回だけ再試行します。
- **端末と TUI:** `--agent opencode` の上ペインには `opencode --auto /work` の TUI が表示され、終了するとシェルに戻って `↑` で再起動できます。承認コンソールは下ペインに残ります。端末画面 (`/session/<ID>`) は opencode の run でも開けます。

### 画面構成

`quagent run` を実行すると tmux セッションが作成されます。

- **上部ペイン:** VM 内のエージェントが自律動作します。終了時は対話シェルに戻り、`↑` + Enter で即座にエージェントを再起動できます。
- **下部ペイン:** 承認コンソールが開き、接続先申請や動的緩和、PR 作成などの承認・対話を行います。
- **tmux の中で起動した場合:** 外側のセッションを `switch-client` で切り替えず、その場の窓の中で入れ子の tmux として開きます。終了すると元のシェルに戻ります。内側をデタッチした場合は、`quagent run` を動かしている端末に再アタッチの案内が出ます。

### セッションの終了と再起動

エージェントペインのシェルを終了するか、承認コンソールで `quit` を入力すると tmux セッションが閉じ、ホスト側の TUI に戻ります。

- **エージェントを選び直して再起動:** VM を破棄せず、エージェントや設定のみを差し替えて即座に再起動します。
- **終了:** VM を破棄します。終了時のみ、該当 VM のホスト側ログを残すか選択できます。

`Ctrl-b d` でデタッチしたときは、`quagent run` を動かしている端末がそのまま案内を出します。**Enter** で同じ端末から再アタッチでき、**`q` + Enter** で終了します（デタッチ中も VM は保持されます）。戻るためだけに別の SSH 接続を張る必要はありません。別の端末から戻る場合は `tmux attach -t quagent-<...>` を使います。tmux の中で起動した場合は内側の tmux がデタッチされ、外側のペインに同じ案内が出ます。

## 実行モード

通常は対象リポジトリを git の履歴ごと VM へ渡します。用途に応じて、git でないディレクトリをコピーする本番コピー、外部エージェントへ VM を提供する remote login、ブラウザから操作する Web 遠隔操作（hub）を使えます。

### 本番コピー（`--copy`）

`--copy` を付けると、git の履歴ではなく `--repo`（既定はカレントディレクトリ）の中身をそのまま VM の `/work` へコピーします。docker-compose 一式、DB の実データを置いたバインドディレクトリ、アップロードファイルなど、git 管理外のファイルを含めて渡せます。

```sh
cd ~/misskey-prod-copy
quagent run --copy --work-size 40G
```

- **ホストの原本は変更しません。** VM の `/work` は run ごとに作る可変サイズの qcow2 ディスクで、コピーした内容は終了時にディスクごと破棄されます。試験中に DB を書き換えてもホストへは返りません。結果を持ち帰りたいファイルだけ `--mount-tmp` で `<コピー元>/.tmp` と受け渡してください（`.tmp` はコピー対象から外れます。`<コピー元>/.tmp` が無ければ受け渡し用に作られます）。
- **容量:** `--work-size` を省略すると、コピー元の見かけの大きさに余裕を足して自動で決めます。自動で決められるのは 256 GiB までです。それ以上は `--work-size` を明示してください。サイズは仮想容量で、ホストの実消費は書いた分だけです。
- **コピーされるもの:** 通常ファイル、ディレクトリ、シンボリックリンク、ハードリンクを保持します。パイプ・ソケット・デバイスファイルはコピーしません。所有者は VM の作業ユーザー `agent` になり、パーミッションは umask の範囲で引き継ぎます。
- **秘密情報:** `.env`、`default.yml`、DB ダンプなどはそのままエージェントから読めます。VM の外向き通信は既定で遮断されますが、テスト用の値に置き換えられるものは置き換えてください。
- **PR は使いません。** `--copy` は試験用のモードなので `create_pull_request` は理由付きで拒否されます。コード変更を PR にしたい場合は `--copy` を外し、git の履歴ごと渡してください。
- **Docker イメージ:** 完全にオフラインの環境では、必要なイメージをあらかじめホスト側の Pull-through キャッシュに載せるか、コピー元に `docker save` した tar を置いて VM 内で `docker load` してください。VM から外部レジストリへ直接取りに行くことはありません。
- **rootless Docker の所有者:** コピーしたファイルは VM の `agent` 所有になります。コンテナ内の非 root ユーザーがバインドディレクトリへ書く構成では、uid マッピングの都合で権限エラーになることがあります。PostgreSQL 公式イメージのように起動時に `chown` するものはそのまま動きますが、うまくいかない場合は named volume に切り替えるか、compose の `user:` を調整してください。

Misskey のアップグレード試験なら、本番の compose 一式を次のような形でコピーしておきます。

```text
misskey-prod-copy/
  docker-compose.yml
  .config/default.yml       # DB のパスワード等は試験用の値に置き換える
  db/                       # PostgreSQL のデータディレクトリ
  files/                    # アップロードファイル
  images/                   # 任意: docker save した misskey / postgres / redis の tar
```

```sh
cd misskey-prod-copy
quagent run --copy --work-size 60G
```

VM の中では `/work` がこのディレクトリのコピーになっています。あとはエージェントに「ネットワークは使わず、`/work` の compose で現行版を起動して動作確認し、新しいイメージに切り替えてマイグレーションと起動確認をして」と指示します。イメージを `images/` に置いた場合は、先に `docker load -i images/<名前>.tar` で読み込ませてください。

### remote login

remote login は、エージェント (API 中継) の選択とは独立した起動オプションです (CLI では `--remote`、TUI と hub では起動時の選択肢)。有効にすると、**VM ごとに ephemeral な Tailscale ノード**をホスト側で起動し、SSH 接続を vsock 経由で VM に中継します。外部エージェントは Tailscale 経由で SSH し、VM 内の `quagent` コマンドで MCP 相当の操作 (通信許可・ヘッダ緩和・PR 作成・外部ツールの呼び出し) を行います。エージェントとも組み合わせられ、SSH で入って VM 内で `opencode run` のようなヘッドレス実行もできます。`--agent none` と組み合わせると VM 内でエージェントを自動起動せず、上部ペインは開いているリポジトリと接続先の情報、コピーボタン、区切り線を固定表示し、その下の SSH で実行されたコマンド履歴だけがスクロールします。下部の承認コンソールは従来どおり使えます。

- **上部ペイン:** SSH コマンド履歴はホイール、`↑`/`↓`、`j`/`k`、`PgUp`/`PgDn`、`g`/`G` でスクロールできます。2 秒ごとに再取得しますがスクロール位置を保ち、最下部を見ているときだけ新しい履歴に追随します。`[接続情報をコピー]` / `[SSHコマンドをコピー]` ボタンのクリック、または `c` / `s` キーで、ホスト側の接続情報をクリップボードへコピーできます。コピーは OSC 52 を使うため、tmux 経由では `set-clipboard on` が必要な場合があります (`q` では終了しません。終了は `Ctrl-C`)。
- **前提:** ホストに `tailscale` と `tailscaled` が必要です (userspace-networking で root 不要)。Tailscale の auth key はホスト側の `tailscaled` にだけ渡し、VM には置きません。auth key にはタグ (例: `tag:quagent-vm`) と ephemeral 属性を付け (ephemeral な auth key を使い)、ACL でそのタグから SSH ポートだけを許可してください。コマンドの場所は `remote.tailscale_bin` / `remote.tailscaled_bin` で指定できます (どちらも任意で、省略すると PATH から探します)。Debian では `tailscaled` が `/usr/sbin/tailscaled` にあり、一般ユーザーの PATH に `/usr/sbin` が入っていないことがあるため、その場合は `remote.tailscaled_bin` に `"/usr/sbin/tailscaled"` を指定してください。
- **認証情報と接続先:** auth key は環境変数 `TS_AUTHKEY` (既定) または `remote.auth_key_env` / `auth_key_file` / `auth_key_command` で指定します。SSH の公開鍵は `remote.authorized_keys`、省略時は `~/.ssh/authorized_keys` を使います。
- **VM 内の CLI:** `quagent help` でスキル (使い方) を表示します (同じ本文を [internal/guestcli/skill.md](internal/guestcli/skill.md) にも置いてあるので、外部エージェント側のスキルとしても登録できます)。`quagent net request/wait/release/list`、`quagent header request/wait/release/list`、`quagent pr create`、`quagent tool list/call` が使え、結果は `--json` にも対応します。通信許可と PR 作成は従来どおり承認コンソールで人間が判断します。
- **隔離:** ゲストの sshd は `127.0.0.1:22` だけで待ち受け、ホストの SSH ブリッジが vsock 経由で中継します。ゲストから tailnet やインターネットへ直接出る経路は追加されず、外向き通信は従来の許可制のままです。
- **ライフサイクル:** SSH が切れても VM は維持されます。承認コンソールやシェルから明示的に終了すると Tailscale ノードをログアウトし、VM を破棄します。

設定例 (`~/.config/quagent/config.json`):

```json
{
  "remote": {
    "auth_key_env": "TS_AUTHKEY",
    "authorized_keys_file": "~/.ssh/authorized_keys",
    "hostname_prefix": "quagent",
    "ssh_port": 22,
    "tailscale_bin": "/usr/bin/tailscale",
    "tailscaled_bin": "/usr/sbin/tailscaled"
  }
}
```

- `tailscale_bin` と `tailscaled_bin` は任意です。省略すると `tailscale` / `tailscaled` を PATH から探します。上の例のパスは Debian での一例で、環境に無い場合はその項目を削除するか、実際のパス (例: `~/.local/bin/tailscaled`) に書き換えてください。
- `tailscale` ノード名は `quagent-<run id>` の形になり、起動ログと上部ペインに `ssh agent@<node>.<tailnet>.ts.net` が表示されます。
- `auth_key_command` で `pass` などから都度取り出すこともできます。OAuth クライアントからの auth key 発行には現在対応していません。
- エージェント (API 中継) は同じ VM のまま切り替えられますが、remote login の有効・無効は VM 起動時に決めたまま変わりません。

### リモートリポジトリ（`--remote-repo`）

`--remote-repo` に URL を渡すと、ホスト側で clone してから VM へ渡します（既定はカレントディレクトリのローカルリポジトリ）。clone はホストの git 設定（credential helper など）のままホストで行い、VM へは git bundle だけを渡すので、ホストの資格情報は VM に入りません。

```sh
quagent run --remote-repo https://github.com/org/app.git \
            --remote-repo git@github.com:org/lib.git
```

- **配置:** 1 つだけなら従来どおり `/work` 直下に、複数なら `/work/<名前>` に横並びに置きます（ローカルで `--repo` を複数指定したときと同じ並びです）。PR を作る場合は `create_pull_request` の `repo`（remote login の CLI は `quagent pr create --repo`）でディレクトリ名を指定します。
- **許可ホスト（必須）:** 設定ファイルの `remote_repos.allowed_hosts` が空なら、リモートからのスポーン自体を拒否します。`--remote-repo` と `--repo` は併用できません。
- **取得する ref:** v1 では各リモートの既定ブランチ（`origin/HEAD`）だけを bundle に載せます。`--local-head` とリモートの併用はできません（未 push のローカルコミットは対象外）。
- **`.tmp` の受け渡し:** `--mount-tmp` はホストの作業ディレクトリが必要なので、リモート指定では使えません（終了時の `.tmp` 回収もありません）。`--copy` も併用できません。
- **一時領域:** host の run ディレクトリ配下に mirror clone と bundle を作り、bundle は VM へ取り込んだあと、mirror は run の終了時にまとめて削除します（PR 作成時に origin と既定ブランチを引くため、mirror はセッション中だけ保持します）。

設定例 (`~/.config/quagent/config.json`):

```json
{
  "remote_repos": {
    "allowed_hosts": ["github.com", "gitea.example.com:8443", "github.com/org/private"],
    "urls": ["https://github.com/org/app.git", "git@github.com:org/lib.git"]
  }
}
```

- `allowed_hosts` は `host[:port]` のほか、`host/owner/repo` のようにリポジトリのパス接頭辞まで指定できます。大文字小文字・末尾のスラッシュ・`.git` の有無・既定ポート (`22` / `443` / `80`) は同じものとして照合します。パスの接頭辞は `/` の区切り単位で照合します（`org/repo` は `org/repo2` に一致しません）。
- 対応する URL は `https://`、`ssh://`、`git@host:path`（scp 形式）と、`allowed_hosts` に `file:///path/prefix` を明示したときだけ `file://` です。`http://` や `git://`、`ext::` は拒否します。
- 資格情報入り URL（`https://user:token@host/...` など）と、query / fragment 付きの URL は拒否します。エラーやログ、meta.json、hub への登録には資格情報を出しません。
- `urls` は `--remote-repo` も `--repo` も付けず、`--copy` / `--mount-tmp` / `--local-head` も付けていないときの既定値です。`--remote-repo` を指定すると設定の `urls` は使いません。

### Web 遠隔操作（hub）

`quagent hub` を起動しておくと、登録したセッションの端末（エージェント TUI）と承認パネルを、ブラウザから操作できます。スマートフォンからの利用を想定し、Tailscale 越しのアクセスを前提とします。

```sh
quagent hub                     # 別の端末/プロセスで常駐させる
quagent run --hub               # `--hub` を付けた run (または TUI の「hub に登録する」) が hub に登録される
```

- **起動後の切り離し:** `quagent run --hub` または TUI から `--hub` 付きで起動した run は、VM の起動と hub 登録が済むと端末から切り離され、バックグラウンドで動き続けます。登録できなかったときは切り離さず、警告を出したまま端末の TUI で続けます。切り離し後のログは run の `run.log` に残り、終了後にログ保存先へ写されます。hub から起動した run は既に切り離されているので、さらに切り離しません。
- **画面から起動する:** セッション一覧の「リモートリポジトリから起動する」から起動すると、起動ログの画面へ移り、ログが SSE で流れます。登録が済むとセッションの操作画面へ自動で移り、失敗した場合はログと理由を表示したまま止まります。ベースイメージの更新・削除は「イメージ」画面から行えます。
- **アクセス URL:** 登録時に `http://<Tailscale の IP>:8787/s/<シークレット>` が表示されます。**この URL を知っている人だけ**がアクセスでき、初回に開くとシークレットは Cookie に交換されて URL は無効になります（以降は再発行が必要）。
- **hub 再起動後の再接続:** run は自身の作業ディレクトリに `run.sock` (0600) を置くので、hub を再起動しても state を走査して run を再発見し、登録を復元します。run 側はそのまま動き続けます。
- **版の確認:** 接続のたびに hub と run が登録プロトコルの版を申告し合います。不一致や申告の無い古い run は拒否せず、`/api/session` の `version_status`（`match` / `mismatch` / `unknown`）で確認できます。
- **URL の再発行:** 承認コンソール (TUI) で `r` を押すと、新しいワンタイム URL が表示されます。接続済みの端末はそのまま使え、新しい端末を追加できます。
- **端末と承認:** ブラウザの端末 (xterm.js) でエージェントを操作でき、承認パネルで接続先申請や PR 作成などの判定を行えます。opencode セッションでも「端末を開く」で xterm の端末を開け、「OpenCode を開く」で opencode の Web UI / API を開けます（承認パネルは同じ画面に残ります）。接続時に現在の画面と端末モード (マウス操作・ブラケットペースト・代替画面) を復元するので、起動後に開いたブラウザでもマウスや貼り付けを使えます。承認パネルは TUI と同じ「承認待ち / ログ / 履歴」のタブを持ちます。端末側の承認コンソールと並立して使えます。ブラウザ資産は quagent に同梱され、外部 CDN に依存しません。セッションが終了して登録が消えると、端末画面や操作画面は切断のまま留まらずセッション一覧へ自動で戻ります。
- **貼り付け:** 端末への貼り付けは tmux のバッファ経由で送るため、長い文字列や複数行の貼り付けも速く流せます（打鍵は従来どおり `send-keys` で送ります）。
- **配色 (ブラウザ UI):** 端末と承認パネルは既定で OS のライト / ダーク設定に追従します。ヘッダ右のボタンで「システムに合わせる → ライト → ダーク」を順に切り替えられ、選んだ設定はブラウザに保存されます。ライトは白磁色を基調にした配色です。
- **配色 (エージェント TUI):** エージェントは端末に背景色を問い合わせ (OSC 11)、その答えに合わせて自分の配色を変えます。quagent はこの問い合わせに直接答えるので、tmux に実端末が付いているかどうかで配色が揺れません (実端末をデタッチしても黒く転びません)。既定では `quagent run` を実行した端末の背景色から自動判定し、`--term-theme light|dark` で固定できます。hub の起動フォームから起動した run はブラウザの配色を起動時に引き継ぎます。判定できなかったときは、hub に接続中のブラウザの配色 (OS 追従またはヘッダのボタンで選んだもの) を書き込んだファイルを読んで答えます。ブラウザからの配色は接続時と切り替え時に送られます。
- **待ち受け:** 既定では Tailscale の IP にだけバインドします（`0.0.0.0` には公開しません）。HTTPS を使いたい場合は `tailscale serve` を併用します。
- **パスワードログインとパスキー:** `hub.operator.username` と `hub.operator.password_hash` (Argon2id の PHC 文字列) を設定すると、ログイン画面からユーザー名とパスワードでログインできます。ハッシュは次のコマンドで対話入力から生成して保存します (平文は argv にも設定ファイルにも置きません)。

  ```sh
  quagent hub set-password alice
  ```

  パスワードログインで得た運用者セッションはセッション一覧画面 (`/`) に移動し、パスキーでログインした場合も同じ一覧画面に移動します。右側のパスキーパネルには登録済みパスキーの一覧 (名前・登録日時・最終使用日時) が表示され、未登録のときは登録の案内、登録済みのときは「追加で登録」からこの端末のパスキーを追加できます。各行から名前変更と削除 (確認あり) ができ、登録後はパスキーでもログインできます。`hub.operator.password_hash` が無ければパスワードログインの経路は開きません。連続失敗は同一送信元 + ユーザー名で 5 回まで許し、5 分間拒否します。
- **内蔵 Tailscale (tsnet):** `hub.tsnet.enabled` を `true` にすると、ホストの Tailscale とは別のノードとして内蔵 Tailscale (tsnet) で HTTPS を待ち受けます。`hostname` の既定は `quagent-hub`、`port` の既定は `443` です。認証キーは付けないので、初回はログに出力されるログイン URL からログインします。state は `~/.local/state/quagent/tsnet` に 0700 で保存され、再起動後も同じノードとして復帰します。`base_url` が未指定なら `https://<ノードの DNS 名>` を導出し、WebAuthn の RP ID / Origin もそこから決まります（`base_url` を明示した場合はそちらを優先します）。

設定ファイル: `~/.config/quagent/config.json`

```json
{
  "hub": {
    "enabled": true,
    "listen": "tailscale",
    "port": 8787,
    "operator": {
      "username": "alice",
      "password_hash": "$argon2id$v=19$m=65536,t=3,p=2$..."
    }
  }
}
```

- `listen` は `"tailscale"`（既定）または `"127.0.0.1:8787"` のような明示アドレスを指定します。`base_url` を指定すると、URL 生成に使う基点を上書きできます。
- `operator` はパスワードログイン用の運用者です。`password_hash` は `quagent hub set-password USERNAME` が作る Argon2id の PHC 文字列を置きます (平文は書かない)。ハッシュが無ければパスワードログインは無効です。

**デスクトップ通知 (`notify_command`)**

承認待ち (接続先申請・ヘッダ緩和・PR 作成・Docker 取得・パッケージ一括取得・クリップボード) が発生したときに、ホスト側でデスクトップ通知などを実行できます。設定ファイルの最上位にコマンドと引数を配列で指定します。

```json
{
  "notify_command": ["notify-send", "quagent", "承認待ちのリクエストがあります"]
}
```

- 新しい承認待ちが発生したときに実行されます。シェルを介さず、引数配列のまま直接実行します。
- 承認内容 (ドメイン、理由、コマンドなど) は含めません。設定した引数をそのまま実行するだけです。
- 実行は承認処理を止めません (5 秒で打ち切り、失敗しても承認処理は続けます)。

**承認まわりの時間設定 (`approval`)**

接続先申請や承認待ちのタイムアウト、および拒否・タイムアウト後に同じドメインを再申請できない期間を設定ファイルの最上位で変更できます。未指定または空文字なら既定値 (どちらも 10 分) を使います。

```json
{
  "approval": {
    "decision_timeout": "10m",
    "deny_cooldown": "10m"
  }
}
```

- 値は Go の duration 形式の文字列です (`"30s"`, `"5m"`, `"1h"` など)。
- `decision_timeout` は承認待ちのタイムアウトで、範囲は `1m`〜`24h` です。
- `deny_cooldown` は拒否・タイムアウト後の再申請禁止期間で、範囲は `0s`〜`24h` です。`0s` を明示するとクールダウンを無効にできます。
- 構文エラー・負値・範囲外の値は `config.Load()` のエラーになり、`run` / `hub` / `discord-hub` は起動しません。変更した設定を反映するには各プロセスを起動し直してください。

**常駐させる（systemd user unit）**

hub は run と同じユーザーで動かす必要があります（`hub.sock` は 0600、tmux サーバーはユーザーごとに 1 つ）。`systemd --user` ならこの条件を満たします。サンプルは [contrib/systemd/quagent-hub.service](contrib/systemd/quagent-hub.service) です。

```sh
make install            # ~/.local/bin/quagent を配置
make install-hub-unit   # ~/.config/systemd/user/quagent-hub.service を配置
systemctl --user daemon-reload
systemctl --user enable --now quagent-hub
loginctl enable-linger "$USER"   # ログインしていない間も動かす場合
```

- Tailscale が上がる前に起動すると待ち受けに失敗しますが、`Restart=on-failure` で再試行します。
- `tailscale` と `tmux` に PATH が通っている必要があります。通っていない場合は unit の `Environment=PATH=...` を有効にしてください。

## LLM 接続

API キー等の認証情報は VM 内には配置しません。ホスト側の認証プロキシが正規の認証情報を付与して上流 API へリクエストを転送します。

設定ファイル: `~/.config/quagent/config.json`

- **機密情報の取得方法:** `secret_command`（コマンド実行）、`secret_env`（環境変数）、`secret_file`（ファイルパス）から選択できます。

### opencode

```json
{
  "providers": {
    "opencode-go": {
      "upstream": "https://opencode.ai/zen/go/v1",
      "secret_command": ["pass", "show", "opencode/go"]
    }
  },
  "opencode": { "model": "opencode-go/deepseek-v4.1-flash" }
}
```
※ OpenCode の API キーは Zen（Free モデルを含む全モデル）と Go（サブスクリプション）で共通です。`opencode-go` または `opencode` のどちらか一方を設定すると、もう片方のエンドポイントも同じ認証情報で自動的にプロキシへ登録されます。これにより、VM 内の OpenCode から Go モデルと Zen の Free モデル（`opencode/big-pickle` 等）を切り替えて使えます。

### Claude Code

```json
{
  "providers": {
    "anthropic": {
      "upstream": "https://api.anthropic.com",
      "secret_command": ["pass", "show", "anthropic/claude-oauth-token"]
    }
  },
  "claude": { "subscription": "max" }
}
```
※ サブスクリプション利用時は、ホスト側で `claude setup-token` により長期トークンを作成して機密情報に指定します。モデルを指定する場合は `"claude": { "subscription": "max", "model": "claude-sonnet-5.5" }` のように追記します。

### agy（Antigravity CLI）

- **API キーで利用:**
  ```json
  {
    "providers": {
      "gemini": {
        "upstream": "https://generativelanguage.googleapis.com",
        "header": "x-goog-api-key", "prefix": "",
        "secret_command": ["pass", "show", "gemini/api-key"]
      }
    },
    "agy": { "model": "gemini-3.8-flash-high" }
  }
  ```
- **サブスクリプションで利用 (ホスト側でログイン済み):**
  ```json
  {
    "agy": {
      "subscription": true,
      "refresh_token_command": ["pass", "show", "secret-service/Default/password_for_antigravity_on_gemini__gl2m"]
    }
  }
  ```
  ※ ホスト側の OAuth ログイン情報から一時トークンを生成してプロキシが付与します（長期トークンは VM に渡りません）。`refresh_token_command` のほか、環境変数（`refresh_token_env`）やファイルパス（`refresh_token_file`）も指定可能です。詳細は [docs/design.md](docs/design.md#llm-api-の認証プロキシ-一時トークンで中継し本物の-api-キーを-vm-に渡さない) を参照してください。

### Codex（Codex CLI）

- **サブスクリプションで利用 (ChatGPT Plus / Pro 等、ホスト側でログイン済み):**
  ```json
  {
    "codex": {
      "subscription": true
    }
  }
  ```
  ※ ホスト側の OAuth ログイン情報（`~/.codex/auth.json`）から一時トークンを生成してプロキシが付与します（長期トークンは VM に渡りません）。`refresh_token_command` のほか、環境変数（`refresh_token_env`）やファイルパス（`refresh_token_file`）も指定可能です。モデルを指定する場合は `"model": "gpt-5.2-codex-medium"` などを追記します。
- **API キーで利用:**
  ```json
  {
    "providers": {
      "openai": {
        "upstream": "https://api.openai.com/v1",
        "secret_command": ["pass", "show", "openai/api-key"]
      }
    },
    "codex": { "model": "gpt-5.2-codex-medium" }
  }
  ```

## 外部通信と承認

### 申請と承認（MCP）

VM からの新規アウトバウンド通信は既定ですべて遮断されています。エージェントが外部通信を必要とする場合、MCP ツール（`request_network_access`）を通じて申請を行い、ユーザーが承認コンソールで判定します。

| 入力 | 動作 |
| --- | --- |
| `1` | 今回のみ許可 (5分間、新規接続を許可) |
| `2` | このセッション中のみ常に許可 (以降の確認をスキップ) |
| `3` | 今後常に許可 (全プロジェクト共通。汎用パッケージリポジトリ等を想定) |
| `d` | 拒否 |
| `q` | 質問・指示を返す (エージェント側で理由に反映して再申請させる) |

- 既定では 10 分間無応答の場合は自動拒否されます (設定ファイルの `approval.decision_timeout` で変更できます)。不要になった許可は `release_network_access` で明示的に解放できます。
- 「今後常に許可」したドメインは `~/.local/share/quagent/always-allow.json` に保存され、`quagent always ls` / `quagent always rm` から確認・削除できます。
- 許可ドメインであっても、プライベート IP や内部向けアドレスへの通信、および SNI/Host ヘッダーが一致しない通信は即座に切断されます。

### Discord Bot による承認（任意）

`discord` を設定すると、承認依頼を Discord のチャンネルへ embed とボタンで投稿し、承認コンソールと同じように判定できます。設定しなければ従来どおり承認コンソールだけで動作します。

```json
"discord": {
  "bot_token_command": ["pass", "show", "quagent/discord-bot"],
  "channel_id": "123456789012345678"
}
```

- **承認ハブ (`quagent discord-hub`):** Bot トークンと Gateway 接続は常駐プロセス `quagent discord-hub` が 1 つだけ持ちます。`discord` を設定したら、run を始める前に `quagent discord-hub` を起動しておきます (systemd user unit などで常駐)。各 run は `discord-hub.sock` 経由で承認依頼を送り、Bot トークンを持ちません。
- **接続先:** 既定は本物の Discord API (`https://discord.com/api/v10`) です。noticord などの Discord 互換サービスを使うときだけ、`"api_base_url": "http://127.0.0.1:8080/api/v10"` のように明示します。
- **Bot トークン:** `bot_token_env` / `bot_token_file` / `bot_token_command` のいずれか 1 つでホスト側に置きます。トークンは VM には渡さず、ログにも出しません。Bot を投稿先チャンネルへ招待しておいてください（特権 Gateway intent は不要です）。
- **ボタンとモーダル:** 接続先の申請は「承認（今回のみ）」「承認（このセッション）」「承認（以後確認しない）」「拒否」「質問」の 5 つ、ヘッダ緩和は「承認（今回のみ）」「承認（このセッション）」「拒否」「質問」の 4 つで、質問を押すとモーダルが開き、書いた内容がエージェントへの問いとして返ります。パッケージ取得は「承認（今回のみ）」「承認（このセッション）」「拒否」、PR 作成・Docker イメージ取得・クリップボードは「承認」「拒否」（PR 作成は追加で「質問」）で判定します。
- **結果の反映:** 決着すると元のメッセージを編集して結果を表示し、ボタンを消します。承認コンソールと Discord のどちらを先に操作しても、先に届いた判断だけを採用し、後から届いた操作は「既に処理済み」として無効になります。
- **opencode の入力通知と回答:** VM 内の opencode が質問や Web 検索の許可・プロバイダー選択のフォームを出したとき、その内容を承認コンソール (TUI、hub のセッション画面の承認パネル、Web の /approvals) と Discord へ通知カードとして表示し、回答またはキャンセルされると結果を反映します。TUI / Web からも回答でき、最初に届いた経路の回答だけが採用されます。Discord では回答できるフォームに「回答」ボタンが付き、押すと項目ごとの入力欄 (1 項目 500 文字以内、最大 5 項目) を持つモーダルが開きます。選択肢付きの単一項目の質問にはセレクトメニューも付き、選ぶとそのまま回答として送信されます (複数選択にも対応)。選択肢は値・ラベル・番号のいずれでも入力でき、複数選択はカンマ区切りです。項目が 5 個を超えるフォームなど回答できない形のものは通知のみになり、同時に回答待ちにできるフォームは 8 件までです。

### Pull-through キャッシュ

- VM 内の rootless Docker および主要言語パッケージマネージャー（Go, Cargo, npm, pip, Maven / Gradle / pub）による取得は、vsock 経由でホスト側のローカルキャッシュ（VM 直実行では `127.0.0.1:51337`）へ自動転送されます。
- **Docker API の制限:** rootless Docker daemon は bwrap の内側で動き、機密ディレクトリを参照できません。Docker API では `--privileged`、`--cap-add`、`--device`、`--pid=host`、seccomp / AppArmor の `unconfined`、`/`・`/run`・`/proc`・`/sys`・`/dev` 配下の bind mount などを拒否します。コンテナ内では `no_new_privs` が継承されるため、setuid バイナリや file capabilities に依存する処理は動きません。
- **キャッシュヒット時:** 完全オフラインかつ承認不要で即座に高速返却されます。
- **依存関係事前解決とバッチ集約承認 (連打防止):** キャッシュミス時に外部からダウンロードする際は、プロキシが上流メタデータから依存関係ツリーを事前に走査・解決し、必要な全パッケージ一覧をまとめて承認コンソールで一括確認します。承認待ちのダイアログが未決のあいだに届いた取得要求は同じダイアログへ合流するため、go / cargo / npm / pip / maven / gradle / pub が同時に動いても 1 枚にまとまります。1 枚で確認するのは 10 件までで、超えた分は次のダイアログに分けます。合流で一覧が更新された場合、古い一覧への承認は拒否され、内容を確認して再承認する必要があります。`[y]` は今回の一括取得のみ、`[s]` はダイアログに含まれるエコシステム (go / cargo / npm / pip / maven / gradle / pub) をこの run 中まとめて許可、`[n]` は拒否です。`[s]` の許可は run の終了で消え、まとめて許可した事実は承認コンソールのログに残ります。Maven / pub は依存関係の事前解決を行わず、取得する成果物ごとに承認を求めます。
- **メタデータ参照の承認:** 依存解決やバージョン確認のために npm / PyPI / Cargo / Maven (`.pom`, `.module`, `maven-metadata.xml`, チェックサム, `.asc`) / pub (パッケージ情報 JSON) のメタデータを読む必要があるため、最初の参照時に 1 回だけ承認を求め、この run 中はまとめて許可します。参照したパッケージ名は承認コンソールのログに残ります。拒否すると、そのエコシステムの未キャッシュ取得は失敗します。
- **エコシステム対応:** Docker Hub (`docker.io`), `ghcr.io`, Go (`proxy.golang.org`), Cargo (`crates.io`), npm (`registry.npmjs.org`), PyPI (`pypi.org`), Maven (Google Maven `dl.google.com/dl/android/maven2`, Maven Central `repo1.maven.org/maven2`, Gradle Plugin Portal `plugins.gradle.org/m2`, `download.flutter.io`), Gradle distribution (`services.gradle.org/distributions`), pub.dev (`/pub/...`) に標準対応。
- **保存先:** ホスト側の `~/.cache/quagent/proxy/` 配下に統一されています（Docker は `docker/blobs/`, `docker/manifests/`、言語パッケージは `go/`, `cargo/`, `npm/`, `pypi/`, `maven/<repo>/<path>`, `gradle/<name>.zip`, `pub/...`）。保存先と容量上限は `~/.config/quagent/config.json` の `cache`（`dir`, `max_size_gib`）で変更できます。
- **管理:** `quagent cache ls` で各エコシステムのキャッシュ状況の確認、`quagent cache clean [ecosystem]` または TUI から削除が可能です。
- **Android / Flutter / Docker コンテナから使うとき:** レスポンス内の URL（npm tarball, PyPI リンク, Cargo の `dl`, pub の `archive_url`）は、リクエストの `Host` ヘッダを基準に `http://<Host>/...` へ書き換わります。VM 直実行では `127.0.0.1:51337`、Docker コンテナ内からはホスト側の NAT アドレス `10.0.2.2:51337` で届くため、コンテナからのビルドでは `http://10.0.2.2:51337` を参照する設定になります。VM の `/etc/quagent/gradle-init.d/quagent.gradle` は Maven リポジトリ URL を `QUAGENT_PKG_PROXY`（未設定なら `http://127.0.0.1:51337`）配下へ書き換える init script ですが、Gradle はこのディレクトリを自動では読みません（Gradle が自動で読むのは `$GRADLE_USER_HOME/init.d` です）。使うにはこのディレクトリを `$GRADLE_USER_HOME/init.d` へマウントするか、Gradle に `-I /etc/quagent/gradle-init.d/quagent.gradle` を渡してください。コンテナ内で使うときは `$GRADLE_USER_HOME/init.d` へのマウント（または `-I` で init script を渡す）に加え、`GRADLE_USER_HOME` と `QUAGENT_PKG_PROXY=http://10.0.2.2:51337` を設定してください。Gradle wrapper のディストリビューションは VM 起動時に `/work` 配下の `gradle-wrapper.properties` を検出し、バックグラウンドで `http://127.0.0.1:51337/gradle/<zip名>` から `$GRADLE_USER_HOME/wrapper/dists/...` へ先取り展開します（`distributionSha256Sum` があれば照合します）。VM 内の Gradle が承認なしでこの事前展開済みディストリビューションを使うには、`GRADLE_USER_HOME` を同じ場所（既定 `/home/<user>/.gradle`）にしてください。

### 外部プロセスからの承認（`quagent ctl`）

`quagent ctl` は動いている run の承認待ちを読み、判断を 1 つだけ送ります。hub を起動していなくても使えます。

```sh
quagent ctl list [--json]                  # run の一覧 (alive / repo / agent)
quagent ctl watch [--run ID] [--json]      # 承認の流れを購読する
quagent ctl decide --kind network 3 deny   # 判断を 1 つ送る
```

- `--kind` は `network` / `relax` / `pr` / `docker` / `batch`、判断は `allow` / `deny` / `question` です。`question` のときは `--question` で問いを渡します。
- `--scope` は `network` / `relax` では `once` / `session` / `always`、`batch` では `once` / `session` です。`batch` に恒久許可はありません (任意のパッケージ名で外部へ出せる経路になるため)。
- `decide` は egress を開ける権限そのものです。`console.sock` (0600) を使う同一ユーザーのローカル実行に限られ、TCP/HTTP には公開しません。
- 自動承認や、失敗時の再送はありません。`--scope always` を明示したときだけ `~/.local/share/quagent/always-allow.json` に永続化し、その旨を stderr に警告します。
- 判断は run の `host.log` に 1 行残します。書けない場合は判断を送らずに終了します。`QUAGENT_CTL_ACTOR` があれば併記します。
- `ctl watch --json` は 1 行 1 イベントです。`log` と `clip` は既定で流さず、`--events log` のように明示したときだけ含めます。
- `reason` / `title` などの VM 由来の文字列は制御文字と Bidi をエスケープして出します。`body` は `--json` のときだけ生のままなので、Discord などに表示する下流ではメンションと Markdown をエスケープしてください。

## セキュリティ機能

### データ持ち出し防止（Content Guard / DLP）

quagent は VM から外部への意図しない機密情報漏洩や不正な通信チャネルの確立を多層で防止します。

- **Content Guard / DLP (コンテンツ検査エンジン):**
  Web 透過プロキシを通過する HTTP リクエスト（URL、ヘッダ、ボディ）を走査し、機密情報のパターンを検知した場合は即座に HTTP 403 で遮断します。
  - **検知対象:** 秘密鍵（RSA/EC/OpenSSH）、各種認証情報（AWS, GitHub PAT, Google, Slack, OpenAI, JWT 等）
  - **設定:** 無効化する場合は `config.json` で `"content_guard": { "enabled": false }` を指定します。
- **DNS トンネリング検知:** 許可ドメイン配下であっても、不正な FQDN 長、異常なエントロピー、深層サブドメイン、TXT/ANY クエリ等の兆候を検知して即座に遮断（REFUSED 応答）します。
- **宛先別動的緩和 (MCP):** エージェントが特定 API 呼び出し等で追加ヘッダやボディ送信を必要とする場合、MCP の `request_header_relaxation` を通じて動的緩和を申請できます。不要になった緩和は `release_header_relaxation` で解放できます。

### HTTP リクエストの絞り込み

`header_policy` を有効にすると、VM から外部への HTTP リクエストから不要なヘッダ（Cookie, Referer, 独自ヘッダ等）を除去し、User-Agent を固定します。リクエストボディの送信遮断や HTTP メソッドの制限も可能です。

```json
"header_policy": {
  "enabled": true,
  "user_agent": "quagent",
  "deny_request_body": true,
  "allowed_methods": ["GET", "HEAD"],
  "hosts": {
    "*.example.com": { "allow": ["X-Example-*"] },
    "registry.example.org": { "allow_request_body": true, "allowed_methods": ["POST", "PUT"] }
  }
}
```

### クリップボード共有（OSC 52）

VM 内のエージェントが端末経由でクリップボードへ書き込もうとすると (OSC 52)、ホスト側で捕捉して承認コンソール上で確認を求めます（`[y] コピー / [n] 拒否`）。クリップボードの読み出し要求は常に拒否されます。

反映方法は `config.json` の `clipboard` で設定します:
- `"clipboard": { "method": "tmux" }` (既定)
- `"clipboard": { "method": "osc52" }` (端末へ OSC 52 を再送)
- `"clipboard": { "method": "command", "command": ["wl-copy"] }`

## PR 作成と再署名

エージェントは `/work` の作業ブランチでコミットを作成し、MCP の `create_pull_request` ツールを通じて PR 作成を依頼します。

- **安全なコミット再署名:** VM 内では一時的な使い捨て鍵でコミットが作成され、ホスト側がこれを取り込んで正規の鍵で再署名した上で push します（GitHub / Gitea のトークンや秘密鍵は VM に渡りません）。
- **PR 作成の承認:** 既定で承認制（`--pr-approval`）となっており、push 前に承認コンソール上でブランチ名・マージ先・タイトル・本文の確認を求めます。承認者が質問を返した場合は PR を作成せず、エージェントは質問文を受け取って回答を `note` に添え再度 `create_pull_request` を呼べます。
- **複数リポジトリ:** 複数のリポジトリを `/work/<名前>` に渡した場合、`create_pull_request` の `repo` にそのディレクトリ名を渡します（remote login では `quagent pr create --repo <名前>`）。承認コンソールにもリポジトリ名が表示されます。
- **ドラフト PR:** `create_pull_request` の `draft` で制御します。`draft: true` は新規作成時にドラフトにし、既存 PR はドラフトに戻します。既存のドラフト PR をレビュー可能にするには `draft: false` を渡します。`draft` を省くと、新規作成は通常の PR、既存 PR は現在のドラフト状態を維持します。GitHub でドラフトを解除するには `gh` 2.32 以降が必要です。
- **対応する PR サービス:** 既定は GitHub で `gh` CLI を使います。`config.json` の `pr.forge` に `"gitea"` を指定すると、Gitea / Forgejo の REST API で PR を作成・更新します（`gh` も `tea` も不要）。`"auto"` にすると、origin のホストが `pr.gitea.url` と同じリポジトリだけ Gitea、それ以外は GitHub になり、両方を 1 つの設定で併用できます。

GitHub と Gitea を併用する場合の設定例:

```json
{
  "pr": {
    "forge": "auto",
    "protected_branches": ["main"],
    "gitea": {
      "url": "https://git.example.com",
      "token_command": ["pass", "show", "gitea/token"]
    }
  }
}
```

- `gitea.url` は Gitea の base URL です。サブパス設置なら `https://example.com/gitea` のように書き、API は `<url>/api/v1` になります。
- `forge` が `"auto"` のときは origin のホスト名が `gitea.url` のホスト名と同じなら Gitea、それ以外は GitHub です。ポートやパスは見ません。origin を読めないリポジトリでは run の開始時にエラーになります。特定の forge だけを使うなら `"github"` か `"gitea"` を明示します。
- トークンは `token_env` / `token_file` / `token_command` のいずれか 1 つで指定します。ホスト側でのみ使い、VM には渡しません。`pass` のようにメタデータ行を含む出力を返す場合は、1 行目だけを取り出してください（例: `["sh", "-c", "pass show gitea/token | sed -n 1p"]`）。
- `gitea.owner` / `gitea.repo` は任意です。origin の URL から owner/repo を解釈できないリモートのときだけ指定します。
- トークンには対象リポジトリで PR を作成・更新できる権限が必要です（repository の read/write、Gitea のスコープ表記では `write:repository`）。
- 自己署名証明書の Gitea へ接続する場合は、ホストの信頼ストアに CA を追加します（quagent はホストの既定の TLS 検証を使います）。
- push の認証は従来どおりホスト側 Git の設定（SSH 鍵や credential helper）を使います。GitHub / Gitea のトークンを push には使いません。
- 再署名、保護ブランチ、force push の防止、承認フローは GitHub / Gitea によらず同じように動きます。詳細は [docs/design.md](docs/design.md) を参照してください。

## 拡張機能

### 外部ツール連携（OpenAPI / MCP）

OpenAPI 仕様で公開された外部サーバー（Open WebUI のツールサーバー等）と、外部の MCP サーバーを、エージェントから利用できます。どちらもホスト側が接続して呼び出しを中継するため、認証の秘密は VM に渡りません。通常のエージェントには組み込み MCP のツールとして、remote login には VM 内の `quagent tool list/call` として渡ります。ツール名は `<設定キー>__<ツール名>` です。

```json
"tool_servers": {
  "my-tools": {
    "url": "http://192.168.1.10:8000",
    "secret_env": "MY_TOOLS_KEY"
  },
  "public-tools": {
    "url": "https://tools.example.com",
    "openapi_path": "/weather/openapi.json"
  },
  "local-api": {
    "socket": "/run/user/1000/local-api.sock",
    "path": "/api"
  }
},
"mcp_servers": {
  "docs": {
    "url": "https://example.com/mcp",
    "secret_env": "DOCS_MCP_KEY"
  },
  "local-mcp": {
    "socket": "~/.local/state/local-mcp/mcp.sock",
    "path": "/mcp"
  },
  "local-tools": {
    "command": ["my-mcp-server", "--stdio"],
    "env": { "API_KEY": "${MY_API_KEY}" },
    "enabled": false
  }
}
```

- `tool_servers` は `url` か `socket` のどちらか一方を指定します。`mcp_servers` は `url`（Streamable HTTP）、`socket`（Unix domain socket 上の Streamable HTTP）、`command`（ホスト上で起動する stdio サーバー）のどれか 1 つを指定します。`command` はホストのユーザー権限でそのまま実行されるため、信頼できるものだけ書いてください。`env` の `${VAR}` はホストの環境変数で展開されます。
- `socket` にはホスト上の Unix domain socket の絶対パス、`~/...`、または `@名前` の抽象ソケットを書きます。HTTP リクエストはその socket へ直接送り、`Host` ヘッダーは `localhost` になります。`path` は socket 接続のときだけ指定でき、MCP ではエンドポイントのパス（既定 `/mcp`）、OpenAPI では base path（省略時はルート）として使います。
- `url` / `socket` 接続の認証は `secret_env` / `secret_file` / `secret_command` で指定し、ホスト側でヘッダに付けます（既定は `Authorization: Bearer ...`）。URL に認証情報を埋め込む形式は使えません。秘密はサーバーを読み込むときに取り出すため、入れ替えたらセッションで選び直してください。
- 中継するのはツールだけです。MCP の resources / prompts や、サーバーからの sampling・roots の要求には対応しません。
- 同じ名前を `tool_servers` と `mcp_servers` の両方には書けません（ツール名の前置きが重なるため）。

どのサーバーを渡すかはセッションごとに選べます。既定は各サーバーの `enabled`（省略時は有効）で、起動時に上書きできます。

```sh
quagent run --tools docs,my-tools   # この 2 台だけ渡す
quagent run --tools none            # 1 台も渡さない
quagent run --tools all             # enabled に関係なく全部渡す
quagent run --with-tool local-tools --without-tool public-tools
```

TUI で起動する場合は「外部ツール」の項目で選びます（前回の選択が初期値になります）。同じ VM のままエージェントを再起動するときも、その場で選び直せます。remote login では、渡されたツールだけが `quagent tool list` に現れます。

```sh
quagent tool list                                  # 渡されているツールの一覧
quagent tool list --json                           # 入力スキーマ付き
quagent tool call --args '{"query":"..."}' docs__search
```

### 共通スキルの配置

プロジェクトや使用エージェントを問わず共通して利用したいスキル（調査手順やコーディング規約等）は、ホスト側のスキルディレクトリに配置することで、VM 起動時に自動的にすべての対応エージェントへ反映されます。

- **配置場所 (ホスト側):** `~/.config/quagent/skills/<スキル名>/SKILL.md` (既定)
- **ディレクトリ変更 (任意):** `config.json` の `"skills_dir": "/path/to/skills"` で任意の場所を指定可能
- **サイズ上限 (任意):** 既定は合計 16 MiB。超える場合は `config.json` の `"skills_max_mib": 64` のように上限を上げる（スキルは起動時に VM へまるごとコピーするため、合計サイズが大きいほどメモリと起動時間が増える）
- **対応エージェント:** `opencode`、`claude`、`agy` のすべてに自動でシンボリックリンクが展開されます。セッション中のエージェント再起動・切り替え時にもそのまま利用可能です。
- **転送と安全設計:** 合計サイズの上限（既定 16 MiB）内で通常ファイルとディレクトリのみを vsock 経由で安全にコピーします（VM 側からホストのファイルは変更されません）。

## トラブルシューティング

| 症状 | 主な原因 | 対処法 |
| :--- | :--- | :--- |
| `quagent run` で仮想化エラーが出る | ホストで KVM が無効、またはアクセス権限不足 | `/dev/kvm` のパーミッションを確認してください。VM 内でさらに実行する場合は `--nested-virt` を指定します。 |
| agy 起動時に認証エラーで終了する | ホスト側の agy OAuth ログインが未完了 | ホスト側で `agy models` を実行して再ログインを完了させてから起動してください。 |
| 外部リクエストが HTTP 403 で遮断される | Content Guard がリクエスト内の認証情報を検知 | 送信内容が正当な場合は、承認コンソールまたは MCP で動的緩和を申請してください。 |
| 外部接続の申請がタイムアウトした | 既定では 10 分間 (`approval.decision_timeout`) 承認コンソールで応答しなかった | 既定では拒否後 10 分間 (`approval.deny_cooldown`) は再申請できません。承認コンソールで内容を確認して再実行してください。 |

## 関連ドキュメント

- [docs/design.md](docs/design.md) — 内部アーキテクチャ、隔離の仕組み、多層防御一覧表、脅威モデル、詳細仕様
- [docs/development.md](docs/development.md) — 開発ガイドライン、ビルド・テスト手順、コーディング指針、更新ワークフロー
- [.opencode/skills/recipe-authoring/](.opencode/skills/recipe-authoring/SKILL.md) — ベースイメージレシピの作成・修正規約
- [.opencode/skills/document-authoring/](.opencode/skills/document-authoring/SKILL.md) — ドキュメント構成・作成規約

## ライセンス

MIT
