# 設計と脅威モデル

quagent は「隔離の主体はホスト側に置く」原則のもと、非特権名前空間、nftables、vsock 単一通信路、および VM 内部サンドボックスを組み合わせた多層防御アーキテクチャを採用します。

外部監査者および開発者向けに、内部アーキテクチャ、アクセス制御ロジック、脅威モデルの詳細仕様を規定します。基本的な利用方法は [README.md](../README.md)、開発規約は [development.md](development.md) を参照してください。

## 多層防御の全体像: ホスト境界制御を主軸に 6 層の硬化策で防衛する

quagent は境界制御と内部制限を組み合わせた多層防御を採用しています。

| 防御層 | 主な硬化策 |
| --- | --- |
| **第1層: ホスト & VM 境界** | ・QEMU (KVM) による完全隔離と非特権名前空間の分離<br>・QEMU プロセスのサンドボックス化（seccomp / Landlock / tmpfs）<br>・ホスト・VM 間通信の vsock 単一化（sshd 排除）<br>・ホスト側リソース監視と動的保護（容量検査、ACPI 停止） |
| **第2層: ゲストOS & サンドボックス** | ・非特権 `agent` ユーザーと rootless Docker<br>・カーネル硬化（Lockdown、モジュール署名、32bit ABI 廃止）<br>・VM 内コマンドの seccomp / Landlock 制限<br>・プロセス間権限分離（窓口 PID 検証、設定ファイル不可視化） |
| **第3層: ネットワーク & Egress 遮断** | ・ホスト側 nftables による Default Deny と IPv6 遮断<br>・自前 DNS による名前解決制御と内部向け IP 遮断<br>・Web 透過プロキシによる SNI / Host 検証<br>・Content Guard / DLP による機密情報漏洩遮断と動的緩和 |
| **第4層: 機密情報の非保持** | ・LLM API キー、GitHub / Gitea のトークン、GPG 鍵を VM に置かない<br>・ホスト側 LLM 認証プロキシ（推論・モデル一覧のみ転送）<br>・OpenAPI / MCP ツールサーバーのホスト側プロキシ<br>・使い捨て鍵とホスト正規鍵による二重署名 Git PR<br>・rootless Docker 向け OCI Pull-through Cache（vsock 経由・読み取り専用） |
| **第5層: コントロール & 承認** | ・承認コンソールによる対話確認（通信申請、動的緩和、Docker イメージ取得、PR 作成）<br>・Discord Bot による承認操作（任意、Bot トークンはホスト側に保持）<br>・Web 遠隔操作 (hub) のワンタイム URL 認証と Tailscale バインド<br>・Git オブジェクト取り込み時の `transfer.fsckObjects` 検査<br>・画面偽装防止（制御文字・Bidi エスケープ）<br>・各種リソース上限と改変不能なホスト監査ログ (`host.log`) |

| **第6層: ビルド & サプライチェーン** | ・静的リンクバイナリ (`CGO_ENABLED=0`)<br>・ベースイメージの GPG 署名検証 (Arch)<br>・Dependabot 更新の 7 日間遅延適用 |

## 隔離の仕組み: 非特権名前空間と vsock 単一化で QEMU を封じ込める

QEMU は非特権な user/mount/net/pid/ipc/uts 名前空間の内部で動作します。ホスト側の全処理は非 root（非特権）ユーザーで実行されます。

ホスト上の QEMU プロセス自体に対しても、以下のサンドボックスを多層で適用します。

- **QEMU ネイティブ seccomp:** `-sandbox on,spawn=deny` 等を適用
- **ホスト側 cBPF seccomp:** 危険なカーネル攻撃システムコール 31 種の拒否、32bit/x32 ABI 偽装の強制終了
- **Landlock:** ファイル書き込み権限を作業ディレクトリおよび追加ディスクのみに限定
- **ホームディレクトリの保護:** Mount 名前空間内で必要な quagent ディレクトリ以外を tmpfs で不可視化
- **リソース制限:** コアダンプ無効化 (`RLIMIT_CORE = 0`)、FD 上限、プロセス数上限、プロセス優先度（nice 10 / OOM スコア 500）の調整

QEMU が外部へ確立しようとするソケット通信は、netns 内の nftables ルールを経由します。許可リストに登録されていない接続先への新規アウトバウンド通信はすべて拒否されます。ルールは VM の外部（ホスト側 netns）に存在するため、ゲスト OS 内の root 権限からも参照・改変できません。

ホスト側によるアクセス制御に加えて、VM 内部で実行されるコマンドに対してもエージェント自身では解除できない制限（seccomp / Landlock）を適用します。隔離の根幹は VM 境界およびホスト側の制御にあり、VM 内部の制限は危険なシステムコールの侵入経路を減らす追加の防御層として機能します。

```
host ── vsock ──────────────────────────────────────► guest (quagent __guest)
host ◄─ vsock (run ごとのポート、この VM の CID だけ) ◄─ guest 127.0.0.1:7070
                                                       (quagent.host: LLM / MCP)
        qemu ── tap0 ──► slirp4netns ──► host (uplink)
        └ 子 netns: nftables (許可した IP への TCP 80/443 以外を reject) + 自前 DNS
                     + Web の透過プロキシ (SNI/Host を許可名と照合。任意で TLS 終端してヘッダ制限)
```

ホストから VM の操作（コマンド実行、仮想端末、リポジトリ同期、PR 作成用の git fetch など）はすべて vsock 経由で行われます。通常のネットワークを経由しないため、nftables や DNS の影響を受けず、SSH も使用しません。VM 内部では quagent 自身が作業ユーザー権限で vsock 接続を待ち受けます。実行ごとに cloud-init の seed ISO でバイナリを持ち込むため、quagent を更新してもベースイメージを再ビルドする必要はありません。また、接続はホストからのもののみを受け付け、同時接続上限（64本）を設けています。

VM 内部で実行される一般コマンドに対しては、seccomp フィルタにより `AF_VSOCK` ソケットの作成自体を遮断しています。そのため、エージェントやビルドプロセスからホスト側 vsock の任意待受ポートへ直接接続・ポートスキャンすることはできません。ホスト側の LLM/MCP 窓口への通信は、`quagent.host:7070` 経由で常駐デーモン `quagent-guest` が中継します。

通常モードでは sshd は完全に停止・無効化されます。systemd-ssh-generator が生成する vsock / UNIX ソケットの sshd も含めてすべて mask され、停止していない場合は VM の起動を中断します。quagent の VM 操作はすべて vsock 経由で行われ、SSH 接続経路は一切存在しません。remote login モードだけは例外で、sshd を 127.0.0.1:22 のみで待ち受けさせ、ホスト側 Tailscale ブリッジから vsock 専用ポート経由で中継します (詳細は後述)。

## VM 内部仕様: 使い捨てスナップショットと非特権 agent ユーザー

- **ベースイメージ:** 各 OS のレシピからビルドされます。いずれのイメージも rootless Docker（docker compose / buildx プラグインを含む）、opencode、Claude Code、agy、Codex を同梱しており、root 権限で動く Docker デーモンは動作させません。
- **作業ユーザー `agent`:** sudo 権限を持たない一般ユーザーです。作業ディレクトリは `/work` であり、ここに対象リポジトリを履歴ごとクローンし、ホストと同じブランチをチェックアウトします。同期されるのは現在チェックアウト中のブランチと origin のリモート追跡ブランチのみであり、他のローカルブランチやタグは持ち込みません。ブランチの先頭コミットは既定では upstream（fetch 済みのリモート先端）です。ローカルの未 push コミットを渡す場合は `--local-head`（TUI オプション）を指定します。未コミットの変更はいずれの場合も同期されません。`--copy` のときは git の履歴を使わず、ディレクトリの中身をそのまま `/work` へコピーします（後述）。複数のリポジトリを渡したときは、それぞれ `/work/<ディレクトリ名>` に同じ方法で配置します。`--repo` の繰り返しまたは複数のリポジトリがある親ディレクトリで指定し、PR 作成時はディレクトリ名でリポジトリを選びます。
- **使い捨て環境:** VM は毎回ベースイメージの overlay スナップショットから起動され、終了時に破棄されます。対話セッション終了時に TUI でエージェントを選び直して再起動する場合は、VM を破棄せず、エージェントの設定のみを差し替えます。終了を選んだときはホスト側のログを残さない選択も可能です。残存した作業ディレクトリは次回起動時に自動クリーンアップされます。
- **仮想化支援 (KVM):** VM には CPU の仮想化支援機能（svm / vmx）を公開しないため、VM 内部では KVM を使用できません。VM 内部でさらに VM を実行する場合（quagent 本体の開発など）は `--nested-virt`（TUI オプション）を指定します。
- **`.tmp` ディレクトリの同期 (`--mount-tmp`):** ホスト側の `<repo>/.tmp` と VM 内の `/work/.tmp` を相互同期します。VM 内の `/work/.tmp` は専用の独立した仮想ディスク（64 MiB、noexec マウント）であり、ホスト側のディレクトリを直接マウントしません。起動時にホスト側 `.tmp` の通常ファイル（合計 32 MiB まで）を VM へコピーし、終了時に VM 内の内容をホスト側へ回収します。回収対象は通常ファイル（パーミッション 0644）とディレクトリのみです。シンボリックリンクや実行権限はホスト側に作成されません。
- **作業ディスクとディレクトリの取り込み (`--copy`):** git 管理外のディレクトリ（docker-compose 一式や DB のバインドディレクトリなど）を渡すときは、run ごとに可変サイズの qcow2 ディスクを作り、guest の `/work` としてマウントします。ホストのディレクトリを 9p などで直接見せることはせず、起動後に tar を vsock 経由で流し込むため、VM からホストの他のパスへは触れません。コピー元の見かけの大きさに余裕を足して自動サイズを決め、`--work-size` で明示もできます。ホストの空き容量が実データ量＋安全余裕を下回る場合は起動しません。コピーするのは通常ファイル・ディレクトリ・シンボリックリンク・ハードリンクだけで、パイプ・ソケット・デバイスファイルは渡しません。所有者は作業ユーザー `agent` に統一され、VM 内の変更は終了時にディスクごと破棄されます。`--copy` では PR 作成は無効になります。
- **共通スキルの配置 (`skills_dir`):** ホスト側の共通スキル（既定: `~/.config/quagent/skills`）を起動時に vsock 経由で VM 内の `~/.quagent/skills` へ安全にコピーします（合計サイズは `skills_max_mib` で変更でき、既定は 16 MiB、通常ファイルとディレクトリのみ）。共有マウントは行わず単方向コピーであるため、VM 側からホスト側のスキルが書き換えられることはありません。VM 内では各エージェントのスキルディレクトリへシンボリックリンクが展開されます。実体が `~/.quagent/skills` に配置されるため、後述の設定ファイル不可視化の制約を受けず、エージェント本体およびサブプロセスの両方から安全に参照できます。
- **共通運用ルールの配置:** 使い捨て VM 環境の制約（成果物やスキルの永続化ルール、一時 SSH 署名鍵の必須利用、rootless Docker による再現可能な検証手順、Claude Code 等のメモリー機能への依存禁止、時間のかかる変更でのドラフト PR の早期提出、環境・ルールの不備の積極的な報告）をまとめたルールを VM 内の `~/.quagent/rules.md` に自動配置し、各エージェントのグローバル設定パス（`~/.config/opencode/AGENTS.md`、`~/.claude/CLAUDE.md`、`~/.gemini/config/GEMINI.md`、`~/.codex/instructions.md` 等）へシンボリックリンクを展開します。これによりリポジトリのワーキングツリーを汚さずにエージェントへ規範を強制します。

## opencode の表示経路: VM 内の TUI とバックグラウンドサービスをホスト側プロキシでブラウザへ出す

opencode エージェントは VM 内で `opencode --auto /work` の TUI を起動します。opencode v2 の TUI は同じユーザーのバックグラウンドサービス (`opencode serve --service`) を立ち上げ、`${XDG_STATE_HOME:-$HOME/.local/state}/opencode/service.json` (0600) に loopback URL とパスワードを書きます。サービスは HTTP API と Web UI を同じポートで提供し、イベントは SSE (`GET /api/event`) で流れます。ホスト側の `internal/opencodeweb` がこの HTTP/SSE を 2 つの経路へ中継します。

- **VM 側:** guest の受け口 (`quagent-guest`) が host 限定の vsock ポート `7002` (`guest.OpenCodeProxyPort`) を待ち受け、接続ごとに VM の `service.json` を読んで loopback の HTTP サービスへ生 TCP を中継します。待ち受けポートを固定しないので、opencode の再起動でポートが変わっても追従します。`service.json` の `url` は loopback の HTTP とポートを必須にし、host からの接続だけを `hostOnly` で通し、同時接続数は 64 本、接続ごとに 5 秒のダイヤルタイムアウトを設けます。VM 内の一般コマンドは seccomp で `AF_VSOCK` を作れないため、ゲスト内のプロセスがこの経路を使って host に接続することはできません。
- **ホスト側のループバック:** run は `127.0.0.1:0` に per-run の HTTP リバースプロキシを立て、`http://127.0.0.1:<port>/?password=<アクセストークン>` をログに表示します。プロキシは Host を `127.0.0.1:<port>` / `localhost:<port>` に限定し、Origin があれば同じ loopback 基点だけを許します。認証判定の前にパスを正規化して dot segment と重複スラッシュを除去し、認証免除は root (`/`) と明示的な静的資産 allowlist (Web UI の JS/WASM/fonts/snippets/icons/i18n/manifest) の GET/HEAD だけにします。それ以外の全パス・全メソッドには per-run のアクセストークンで Basic 認証 (`opencode:<アクセストークン>`) を要求します（定数時間比較）。ブラウザの Cookie・Authorization・Proxy-Authorization・Referer は上流へ渡さず、上流には VM の `service.json` にあるパスワードをプロキシが付与します。上流の Set-Cookie は中継しません。
- **パスワードの取得と再試行:** ホストはパスワードを事前生成せず、初回リクエスト時に VM の `service.json` を読んで得ます。ブラウザや hub には `service.json` のパスワードを渡さず、per-run のアクセストークンだけを見せます。上流が 401 を返したときは `service.json` を読み直し、パスワードが変わっていれば小さな本文 (1 MiB まで) は再生して 1 回だけ再試行します。再試行できない本文でも新しいパスワードを次のリクエストから使います。TUI は `--auto` 付きで起動するため、`opencode.json` に permission の設定は追加しません。
- **hub 経由の経路 (別オリジン):** run は作業ディレクトリの `opencode.sock` (0600) にも同じプロキシを待ち受け、`--hub` の登録時にそのパスを hub へ申告します。hub は OpenCode セクション内の「OpenCode を開く」リンクを `OpenCodeBaseURL/opencode/<ID>/` の別オリジン (通常は hub と同じホストの別ポート、tsnet では別 HTTPS ポート) に向け、セッション Cookie 認証と Origin 検査の後でこの unix socket へ中継します。VM 制御の HTML を hub と同じオリジンで実行しないので、opencode Web UI が使う localStorage・service worker・history を壊さず、opaque origin の CORS 制約も受けません。別オリジンでは hub の CSP sandbox を付けず上流の CSP をそのまま通し、Set-Cookie・Clear-Site-Data は削除します。パス接頭辞を落とし、HTTP/SSE/WebSocket のストリームをフラッシュしつつ、hub の Cookie・Authorization・Referer と URL の `password` 等の認証パラメーターを上流へ渡しません。
- **CSP サンドボックスの隔離経路:** hub 本体の `/opencode/<ID>/...` は CSP sandbox 付きの隔離経路として残します。VM 制御の HTML を hub と同じオリジンで信頼して実行しないよう、上流の CSP を信用せず `sandbox` (allow-same-origin を含めない) を含む強制 CSP を付けて配信します。opencode Web UI の資産/API 要求は、セッション画面のリンクに含まれる capability パスで認可し、opaque origin からの fetch に必要な CORS/preflight 応答と `Access-Control-Allow-Origin: *` を capability 付きの要求だけに返します。上流の Set-Cookie・Clear-Site-Data は削除します。hub 自身が `/opencode/` 配下で返す 401/404 などの応答には通常の CSP・nosniff・no-store を付けます。セッション画面の上部ツールバーには「端末を開く」(`/session/<ID>`) を置き、OpenCode を開くボタンは OpenCode セクション内に置きます。端末 (xterm) も従来どおり使えるようにしています。
- **セッション一覧と実行中表示:** セッション詳細画面の OpenCode セクションは、hub が unix socket 経由で VM の opencode へ `GET /api/session?parentID=null&archived=false&order=desc&limit=50` を代理送信し、`GET /api/sessions/<ID>/opencode` としてブラウザへ返します。ブラウザは sandbox ページや別オリジンの opencode Web UI を経由せずに、hub の画面内でセッション一覧 (タイトル・ディレクトリ・更新時刻) と `time.busy > time.idle` の実行中インジケーターを表示します。応答は件数 50 件、本文 4 MiB、表示文字列の長さを上限にし、3 秒でタイムアウトします。SSH コマンド履歴と OpenCode は同じ枠のタブで切り替え表示し、既定は OpenCode タブを見せます。これにより承認コンソールの領域を圧迫しません。
- **上限:** プロキシのリクエスト本文は 64 MiB まで（Content-Length 既知の超過は 413、chunked の超過も 413）、loopback と unix socket それぞれの同時接続は 64 本、リクエストヘッダと上流応答ヘッダは各 64 KiB、ヘッダ読込タイムアウトは 10 秒、アイドルは 2 分です。SSE は `FlushInterval: -1` で即時配信します。
- **切断と秘密の扱い:** VM の `service.json` にあるパスワードとプロキシのアクセストークンは別物で、run 終了時に待ち受けと socket を閉じます。既存の opencode セッションへブラウザから渡るのはアクセストークンのみで、実際の LLM API キーやホストの認証情報は従来どおり VM にもブラウザにも渡りません。

## 接続先申請の内部構造: 自前 DNS と透過プロキシで許可ドメインのみを動的に通す

接続の可否は DNS レベルで判定します。子 netns 内の自前 DNS サーバーは、許可ドメイン（完全一致または `*.example.com`）宛ての問い合わせのみを上流へ転送し、解決先 IP アドレスのみを nftables で動的に通過許可します。許可対象は HTTP/HTTPS（TCP 80/443）のみであり、他のポートへの新規接続はできません。

未許可ドメインは名前解決できず、外部 DNS サーバーへの直接通信も遮断されるため、DNS トンネリング等による情報持ち出しを防ぎます。なお、DNS 応答に含まれる CNAME の遷移先ドメインは許可リストに自動追加されません（その応答で得られた IP アドレスのみ一時的に通過します）。

また、許可ドメインであっても、解決先 IP が内部向けアドレス（プライベート LAN、ループバック、クラウド事業者のメタデータ等のリンクローカル、Tailscale 等の CGNAT）の場合は通信を遮断します。これは、DNS 応答の改ざんによる内部ネットワークへの不正アクセスを防止するためです。拒否ログは承認コンソールに表示されます。

許可された IP 宛ての通信は、子 netns 内の透過プロキシを経由します。プロキシは接続開始時のパケットからホスト名（TLS の SNI、HTTP の Host ヘッダー）を読み取り、事前に許可されたドメイン名と一致しない場合は即座に接続を切断します。nftables の許可は IP 単位であるため、透過プロキシを挟むことで、同一 IP を共有する別ホストや共有 CDN への意図しない接続リスクを排除します。SNI や Host ヘッダーが存在しない、または解析できない接続も安全側に倒して切断されます。なお、この段階では TLS 終端を行わないため通信内容の閲覧は行いません。

## VM 内部の多層防御: seccomp・Landlock・PID 検証でサブプロセスの権限を奪う

ホスト側の境界防御に加えて、VM 内部の実行コマンドにもエージェント自身では解除できない制限を適用します。ポリシーはホスト側から cloud-init 経由で `/etc/quagent/sandbox.json`（root 所有、パーミッション 0644）に配置されます。VM 内の受信デーモン（`quagent-guest`）は、すべてのコマンドをサンドボックス起動プロセス（`quagent-guest __sandbox`）経由で実行します。

起動プロセスは `no_new_privs` フラグを設定した上で seccomp および Landlock を適用し、本来のコマンドへ `exec` します。一度適用された制限は昇格・解除できず、すべての子プロセスへ継承されます。VM 内部の作業ユーザーは非 root であるため、エージェントが自力で制限を解除することはできません。

### 1. seccomp による危険システムコールの拒否
- **compat モード (既定):** `bpf`、カーネルモジュール操作 (`init_module` 等)、`kexec`、`reboot`、`ptrace`、`userfaultfd`、カーネル鍵操作 (`add_key` 等)、`name_to_handle_at`、`open_by_handle_at` を EPERM で拒否します。さらに `socket(AF_VSOCK)` の作成を遮断し、VM 内部からホスト側 vsock ポートへの直接接続やポートスキャンを防止します（`deny_vsock: false` で無効化可能）。
- **strict モード:** compat に加え、`mount`、`umount2`、`unshare`、`setns`、`chroot`、`pivot_root`、`io_uring`、`perf_event_open`、`process_vm_readv` などを拒否します。エージェント自身が直接コンテナ隔離ツールや `io_uring` を使用するタスクは制限されます。
- **ABI 詐称の防止:** 異なる ABI からの同一番号システムコール（32bit の `int 0x80`、x32 など）は拒否され、プロセスは強制終了されます。64bit 以外のバイナリは実行できません。

### 2. Landlock によるファイルシステム書き込み制限 (`landlock: true`、既定: 無効)
ファイルやディレクトリの変更（書き込み・作成・削除・リネーム）を `read_write_paths`（既定: ホームディレクトリ、`/work`、`/tmp`、`/var/tmp`、`/run/user/<uid>`、`/dev/shm`）配下に限定します。読み取り操作は制限されません。タイポ等による事故を防ぐため、指定パスが存在しない場合は起動時にエラーを返します。

### 3. プロセス間権限分離 (窓口アクセスの接続元 PID 検証)
ホスト窓口 (`quagent.host:7070`) への中継デーモンは、TCP 接続の受付時に `/proc/net/tcp` と `/proc/<pid>/fd` から接続元 PID を特定し、プロセスツリーを検査します。窓口への接続を許可するのはエージェント本体プロセスのみです。テストコードやビルドスクリプトなどの子孫プロセスからの接続は即座に遮断されます。万一設定ファイルの認証トークンが漏洩した場合でも、サブプロセスから直接 MCP ツールや LLM API を不正利用される心配はありません。

### 4. エージェント設定ファイルの不可視化 (subbox、`mask_agent_config: true` 既定: 有効)
子孫プロセス（テストコード、ビルドツール、シェル等）に対し、`__subbox` で新しい user / mount / PID 名前空間を作り、機密パスを不可視化します。子プロセスからは新しい PID 名前空間内の `/proc` だけが見えるため、親プロセスの `/proc/<pid>/root`・`environ`・メモリ・FD には触れられません。`/proc` は子側でマウントし直し、stdio 以外の継承 FD は `CLOSE_RANGE_CLOEXEC` で閉じます。

- **不可視化するパス:** 既定の `.config/opencode`、`.local/state/opencode`、`.local/share/opencode`、`.cache/opencode`、`.claude`、`.claude.json`、`.gemini`、`.codex`、`.config/quagent` に加え、`XDG_CONFIG_HOME` / `XDG_STATE_HOME` / `XDG_DATA_HOME` / `XDG_CACHE_HOME`、`OPENCODE_CONFIG`、`OPENCODE_CONFIG_DIR`、`OPENCODE_DB` (および `-wal` / `-shm`) が指す先も対象にします。ディレクトリは空の tmpfs、ファイルは `/dev/null` を被せます。将来そこに作られるファイルも読ませないよう、ディレクトリは無ければ 0700 で作ってから被せます。
- **実行時ソケット:** `/run/user/<uid>/bus`、`systemd`、`gnupg`、`varlink`、`p11-kit`、`dockerd-rootless`、`docker`、`runc` と `/run/dbus/system_bus_socket`、`/run/systemd/private` を隠し、systemd user manager や gpg-agent に依頼して subbox の外でコマンドを起動される経路を塞ぎます。`docker.sock` は検査プロキシの入口として残し、Docker daemon の実 socket (`docker-real.sock`) は隠します。Docker daemon 自体の機密隔離は次節の bwrap とプロキシで行います。
- **Landlock:** subbox では常に読み取り・実行・書き込みの allowlist を適用します。許可する読み取りはシステムディレクトリ、`/work`、作業に必要なホーム配下 (スキル、署名鍵、gitconfig、`bin` など) だけで、ホーム全体は許可しません。書き込みは `/work`、`/tmp`、`/var/tmp`、`/dev/shm`、`/run/user/<uid>`、必要なキャッシュ (`.cache` は `.cache/opencode` を隠した上で、`.cargo`、`.npm`、`go`、`.docker`) に限ります。これにより `~/.bashrc` や `~/.cache/opencode` を書き換えて次の実行で外へ出る経路も塞ぎます。
- **seccomp:** subbox では `mode` に関係なく strict 相当の拒否を追加し、`mount` / `umount2` / `pivot_root` / `chroot` / `setns` / `unshare`、`ptrace`、`process_vm_*`、`process_madvise`、`pidfd_getfd`、`io_uring_*`、`perf_event_open` などを拒否します。一度被せたマスクや名前空間を外せません。
- **環境変数:** 子の環境は allowlist から作り直し、`OPENCODE_*` や `ANTHROPIC_*` などの秘密、`DBUS_SESSION_BUS_ADDRESS`、XDG の上書きを継承させません。XDG の設定・状態・キャッシュは `/tmp/quagent-subbox-<uid>` 配下に逃がします。
- **起動点:** opencode の `shell` 設定と `SHELL` を `/usr/local/bin/quagent-subbox-shell` に固定し、opencode の terminal / shell ツールが必ず subbox 経由でシェルを起動するようにします。従来の `/usr/local/bin/bash` / `sh` ラッパーは追加の防御として残しますが、主たる入口は opencode の設定です。opencode 本体の umask は 077 にし、state / log / DB を 0600 / 0700 で作ります。
- **対象外:** コミット署名用の使い捨て鍵 (`~/.ssh`) は署名処理に必要なため不可視化しません。opencode 本体の read / edit ツールは同じ UID のまま動くので、それらは次の節のツールフィルターで守ります。

### 5. 子プロセスにならないツールのフィルター
opencode の read / edit / write / patch / grep / glob などのツールは子プロセスを作らず、opencode 本体 (uid `agent`) の内部でファイルを読み書きします。そのため subbox の名前空間や Landlock の外にあり、プロンプトインジェクションで機密パスを読ませる経路や、opencode の設定・プラグイン・キャッシュを書き換えて subbox の外でコードを実行させる経路が残ります。これを opencode プラグインの `execute.before` / `execute.after` フックで塞ぎます。

- **単一の保護パス定義:** 規則は Go 側 (`internal/sandbox/protected.go`) に置き、subbox のマスク対象と同じ規則から `/etc/quagent/protected-paths.json` (root 所有 0644) を生成します。opencode 側プラグインはこれを読み、`HOME`、`XDG_*`、`OPENCODE_DB`、`OPENCODE_CONFIG*` の実行時値で解決します。subbox のマスクには含めない `~/.ssh` と `~/.quagent/remote-token`、および `/proc/<pid>/environ`・`mem`・`fd`・`root` もツールフィルターでは拒否します。
- **パス正規化:** 相対パスはセッションの作業ディレクトリ (`/work` とプロセスの cwd) 基準で解決し、`..` と `~` を展開し、存在する最深の祖先を `realpath` で解決してから保護パスと比較します。シンボリックリンクを経由して保護パスに入る操作も拒否します。書き込み先がまだ無い場合は親ディレクトリを解決して判定し、保護パス配下のファイルを作らせません。
- **ツールごとのルール:**
  - read / list: 保護パスおよびその配下の読み取りを拒否します。list はルートが保護パスの祖先になる場合も拒否します。
  - edit / write / patch: 保護パス配下への書き込みに加え、書き込み先を `/work`・`/tmp`・`/var/tmp`・`/dev/shm` に限定します。これによりホームの設定・自動実行されるパス (`~/.bashrc`、`~/.profile`、`~/.gitconfig`、`~/.local/bin`、`~/.quagent`、`~/.config`、`~/.docker` など) への書き込みを拒否します。patch 形式はヘッダから `Add/Update/Delete File` と `Move to` の対象を全て抽出して同じ判定を行います。
  - grep / glob: 検索ルートが保護パスの祖先 (`$HOME`、`/`、`/proc` など) になる場合は、結果をフィルタするだけでは走査時に読まれるため、検索自体を拒否します。返却結果も `execute.after` でパスを再判定し、保護パスに一致する要素を落とします。
  - パスを受け取る未知のツールや MCP ツール: `path` / `filePath` / `cwd` などパスらしいキーを含む未登録ツールは既定で拒否します。シェルなど、既知の非ファイル系ツールは明示 allowlist で通します。
- **フックの失敗時:** フィルターの読み込み失敗・例外はツール呼び出しを失敗させる (fail closed) とし、素通りさせません。
- **限界:** このフィルターは opencode 本体のコードを信頼する前提で、subbox のようなカーネル境界ではありません。opencode のプロジェクト設定やプラグイン読み込みを無効化し続けることが前提です。またツール実行とシェルが同じ `/work` を共有するため、シンボリックリンクを挟んだ TOCTOU レースは残ります。必要ならツールのファイル操作自体を `openat2` 相当で行う別実装へ置き換える検討が必要です。Claude Code / agy / Codex へは各ツールのフック形式に合わせて同じ定義を適用します。

### 6. rootless Docker の隔離とサンドボックス制約継承 (`docker_inherit: true`、既定: 有効)
rootless Docker コンテナに対しても、`sandbox.Policy` に基づく seccomp フィルタ（AF_VSOCK 遮断、危険システムコール拒否、64bit ABI 限定）を反映した Docker 既定プロファイルを透過適用します。

rootless Docker daemon は agent と同じ UID で `/work` を操作する必要があるため、UID 分離はせず、**rootlesskit の子プロセス内で bwrap の内側に dockerd を閉じ込める**構成にします。bwrap は既存の rootlesskit user namespace の中で mount / PID 名前空間だけを作り、subbox と同じ機密パスと systemd / gpg などのソケットを tmpfs / `/dev/null` で隠し、`--proc /proc` で新しい PID 名前空間の `/proc` に差し替えます。dockerd とコンテナはこの mount 名前空間を継承するため、`/proc/<opencode>/root` 経由の参照や機密ディレクトリの bind mount はできません。`/work` の所有権は従来どおり `agent` のままです。bwrap は `PR_SET_NO_NEW_PRIVS` を立てるため、コンテナ内の setuid バイナリや file capabilities は無効になります。また bwrap の PID 名前空間下で runc が動くよう、dockerd の cgroup driver は `cgroupfs` にします。

さらに Docker API の socket は直接公開せず、`__docker_proxy` が `/run/user/<uid>/docker.sock` で待ち受けて実 socket (`/run/user/<uid>/docker-real.sock`) へ中継します。プロキシは次を 403 で拒否します。

- `HostConfig.Privileged: true`、`CapAdd`、`Devices`、`PidMode` / `IpcMode` / `UTSMode` / `UsernsMode` の `host`
- `SecurityOpt` の `seccomp=unconfined` / `AppArmor=unconfined`
- `/` や `/run`、`/proc`、`/sys`、`/dev` 配下を bind するマウント、相対パスの bind、危険な volume の bind オプション
- `/plugins`、`/swarm`、`/services`、`/nodes`、`/secrets`、`/configs` 系の API

subbox は実 socket (`docker-real.sock`) を隠し、プロキシの socket だけを通します。これにより shell 子プロセスは Docker API 経由で機密をマウントしたり、`--privileged` で bwrap の tmpfs マスクを外したりできません。bwrap 内の rootlesskit 親プロセスは信頼された転送役だけを持ち、ホストから見える `/work` の所有権やコンテナ内の rootless マッピングは変えません。

VM の rootless Docker は storage driver に `fuse-overlayfs` を使います。linux-hardened のカーネルは非特権 user namespace での overlayfs マウントを許可しないため、Docker 29 以降の既定（containerd image store の overlayfs snapshotter）のままでは複数レイヤーのイメージを展開できません。daemon.json には seccomp プロファイルとレジストリミラーに加えて `"features": {"containerd-snapshotter": false}` と `"storage-driver": "fuse-overlayfs"` を書きます。

```json
"sandbox": {
  "enabled": true,
  "mode": "compat",
  "deny_vsock": true,
  "landlock": false,
  "mask_agent_config": true,
  "docker_inherit": true
}
```

この仕組みはホスト側の境界制御を代替するものではなく、VM 内部における攻撃面を最小化するための追加レイヤーです。作業に必要なシステムコールが遮断されてしまう場合は、`"enabled": false` で無効化できます。

### 7. rootless Docker & 言語パッケージ向け Pull-through Cache（承認制・vsock中継）
使い捨て VM では終了時にストレージが破棄されるため、ベースイメージや言語パッケージの再取得が頻発します。quagent はホスト側に専用の Pull-through Cache プロキシを配備し、vsock 経由（ゲスト側 `127.0.0.1:51337`）で安全にイメージおよびパッケージを中継・キャッシュします。
- **マルチエコシステム対応:**
  - **Docker:** `docker.io` は `registry-mirrors` により透過ミラー、`ghcr.io` はプレフィックス形式で取得。
  - **Go:** `GOPROXY="http://127.0.0.1:51337/go,direct"` による Go モジュールキャッシュ。
  - **Cargo (Rust):** `sparse+http://127.0.0.1:51337/cargo/index/` による crates.io Sparse Index & Crates キャッシュ（`config.json` の `dl` を自動書き換え）。
  - **npm (Node.js):** `registry=http://127.0.0.1:51337/npm/` による npm レジストリ & tarball キャッシュ（メタデータ内の tarball URL を自動書き換え）。
  - **PyPI (Python):** `index-url=http://127.0.0.1:51337/pypi/simple/` による Simple API & Wheel キャッシュ（リンクを自動書き換え）。
  - **Maven / Android:** `/maven/<repo>/<path>` による Maven キャッシュ。`repo` は `google` (Google Maven / `dl.google.com/dl/android/maven2`), `central` (Maven Central / `repo1.maven.org/maven2`), `plugins` (Gradle Plugin Portal / `plugins.gradle.org/m2`), `flutter` (`download.flutter.io`) に対応。
  - **Gradle distribution:** `/gradle/<name>.zip` による `services.gradle.org/distributions/<name>.zip` のキャッシュ。
  - **pub (Flutter / Dart):** `/pub/...` による pub.dev キャッシュ。メタデータ JSON の `https://pub.dev/` を `http://<Host>/pub/` へ書き換え、`/pub/api/archives/...tar.gz` はファイルとして保存。
- **依存関係事前解決とバッチ集約承認 (連打防止):** 言語パッケージマネージャーに対し、上流メタデータを活用した依存関係ツリーの事前解決（Pre-resolution）およびデバウンスウィンドウ（400ms）による集約キューを配備。依存パッケージ一覧をまとめて承認コンソールで一括確認します。さらに、未決の承認ダイアログには後続の取得要求を合流させるため、エコシステムをまたいだ同時取得でも 1 枚にまとまります。1 枚でレビューするのは 10 件までとし、超えた分は次のダイアログに分けます。合流で一覧が変わった場合は版 (revision) を進め、表示時点の版と一致しない承認を拒否するので、人間が見ていない項目だけが承認されることはありません。承認者は `[y]` (今回の一括取得のみ) / `[s]` (ダイアログに含まれるエコシステムをこの run 中まとめて許可) / `[n]` (拒否) を選べます。`[s]` の許可は run のメモリにだけ保持し、永続化しません。まとめて許可した事実は承認コンソールのログに残します。Maven / Gradle distribution / pub の成果物は事前解決せず、取得する成果物ごとに `RequestApprovalItems` で承認を求めます（Maven は `group:artifact` と version、Gradle はファイル名、pub はパッケージ名）。
- **メタデータ参照の承認:** npm / PyPI / Cargo / Maven (`.pom`, `.module`, `maven-metadata.xml`, `.sha1`, `.sha256`, `.md5`, `.asc`) / pub (パッケージ情報 JSON) のメタデータ参照は、パッケージ本体の取得とは別に、最初の 1 回だけ承認を求めます。承認は run のメモリにだけ保持し、以後の参照は確認なしで行います。参照したパッケージ名は承認コンソールのログに残します。メタデータは依存関係の一覧を作るために承認前に必要なため、取得自体を完全に禁止すると事前解決が成立しません。
- **読み取り専用と完全性検証:** キャッシュサーバーは `GET`/`HEAD` のみを許可し、VM からの書き込みは `405 Method Not Allowed` で拒否します。取得したファイルは SHA256 ダイジェスト等を検証した上で保存されます。
- **保存先と構造:** ホスト側の `~/.cache/quagent/proxy/` 配下に全エコシステムを統一して保存します。Docker は `docker/blobs/sha256/`（レイヤー）と `docker/manifests/`（マニフェスト）、言語パッケージは `go/`, `cargo/`, `npm/`, `pypi/`, `maven/<repo>/<path>`, `gradle/<name>.zip`, `pub/...` に格納します。保存先と容量上限は設定ファイルの `cache`（`dir`, `max_size_gib`）で変更できます。
- **ホストリソース保護と管理:** キャッシュ容量（既定 10 GiB）を制限し、LRU で古いファイルを自動パージします。CLI コマンド（`quagent cache ls`, `quagent cache clean [ecosystem]`）および TUI から確認・削除が可能です。
- **Docker コンテナからの利用:** レスポンス内の URL 書き換えは `guest.GuestProxyCacheAddr` 固定ではなく、リクエストの `Host` ヘッダを基準に `http://<Host>/...` を組み立てます（空なら `127.0.0.1:51337` にフォールバック）。VM 直実行では `127.0.0.1:51337`、Docker コンテナ内からはホスト側の NAT アドレス `10.0.2.2:51337` でキャッシュに届くため、コンテナ内の npm / pip / Cargo / pub / Gradle の取得は `10.0.2.2:51337` を向きます。guest には `/etc/quagent/gradle-init.d/quagent.gradle` を起動時に置き、Maven リポジトリ URL を `QUAGENT_PKG_PROXY`（未設定なら `http://127.0.0.1:51337`）配下へ書き換えます。ただし Gradle が自動で読むのは `$GRADLE_USER_HOME/init.d` だけで、`/etc/quagent/gradle-init.d` は自動では読み込まれません。利用するにはこのディレクトリを `$GRADLE_USER_HOME/init.d` へマウントするか、`-I /etc/quagent/gradle-init.d/quagent.gradle` で渡します。コンテナから使うときは `$GRADLE_USER_HOME/init.d` へのマウント（または `-I`）と、`GRADLE_USER_HOME`・`QUAGENT_PKG_PROXY=http://10.0.2.2:51337` を設定します。Gradle wrapper は起動時にバックグラウンドで先取りされ、`$GRADLE_USER_HOME`（既定 `/home/<user>/.gradle`）の `wrapper/dists/<name>/<hash>/` へ展開されます（ハッシュは `distributionUrl` の MD5 を base36 化した Gradle 互換値、`distributionSha256Sum` があれば照合、`.ok` 作成、失敗しても VM 起動は継続）。

## 暴走エージェント対策: 全インターフェースに上限を設けてホスト資源枯渇を防ぐ


VM 内のエージェントがホストのリソースや人間の承認者を過剰に消費（枯渇）させないよう、各インターフェースに上限を設定しています。

### ホストリソースの防衛と監視
- **ディスクとログの動的監視:** 起動前にホスト作業ディレクトリの空き容量を検査し、最低空き容量（既定 10 GiB）未満の場合は起動を拒否します。`--copy` ではコピー元の実データ量＋安全余裕も別に検査します。実行中はホスト側で動的監視を行い、ゲスト仮想ディスク（root の 40 GiB と `--copy` の作業ディスクをそれぞれ個別に）の使用率が 80% に達した際に承認コンソールへ警告を発します。95% 到達時、またはホスト全体の空き容量が安全下限（2 GiB）を切った際には、ACPI 安全停止（SIGTERM）を実行してファイルシステム破損やホスト巻き込みを防ぎます。
- **ログの切詰と cgroups:** `console.log` が上限（50 MiB）を超えた場合は古いログを安全に切り詰めます。利用可能な環境では `systemd-run --user` により cgroups v2（CPUQuota、MemoryMax、TasksMax）を適用します。
- **QEMU のサンドボックス:** ホスト上の QEMU に対しても、cBPF seccomp（31種拒否）、Landlock、ホーム tmpfs 化、FD 上限（2048）、プロセス数上限（512）、nice 10 / OOM スコア 500 を適用し、万が一 VM エスケープが発生してもホストの応答性を守ります。

### 通信と承認インターフェースの上限
- **接続先の申請:** 未承認の申請は最大 1 件のみ保持されます。拒否またはタイムアウトしたドメインは一定期間 (既定 10 分、`approval.deny_cooldown` で変更可能) 再申請できません。1 回の申請あたり最大 20 ドメイン、理由は最大 1000 文字です。
- **承認コンソール:** タブ付き TUI（「承認待ち」「ログ」「履歴」）により、ストリーミングログと承認確認を分離して高い一覧性と操作性を提供します。VM 側から送られる文字列（申請理由、ドメイン名、クリップボード）は、制御文字および Bidi 文字を `\u` 表記にエスケープして画面偽装を防ぎます。通信送信にはタイムアウトを設け、コンソール滞留時もホスト側プロセスをブロックしません。
- **Discord Bot 承認:** 同時に追跡する承認状態は最大 128 件、投稿・編集は 3 回まで、HTTP は 10 秒タイムアウト・応答 1 MiB 上限、429 は `retry_after` を最大 5 秒待って再試行します。embed は title 250 / description 3900 ルーン、モーダル入力は 500 ルーン以内に収めます。nonce は 64bit の乱数で、投稿先チャンネル以外の interaction は処理しません。opencode の入力通知も同じ上限で投稿・編集し、1 件 64 KiB を超える通知や上限を超える同時通知は受け付けません。
- **DNS とプロキシ:** 同時クエリ数は最大 64 件、キャッシュは最大 4096 件です。DNS トンネリング兆候（FQDN 総長 >180、ラベル長 >50、エントロピー >3.8、6階層以上、TXT/ANY クエリ）を検知して即時遮断（REFUSED）します。透過プロキシのヘッダ読込上限は 64 KiB、同時接続数は最大 64 本です。
- **PR とコマンド実行:** PR タイトルは最大 256 文字、本文は最大 60000 バイトで、どちらも空は受け付けません。1 PR あたり最大 500 コミット、PR 作成間隔は 10 秒以上を要求します。コマンド出力は最大 1 MiB、実行タイムアウトは 10 分です。
- **サービス窓口 (LLM/MCP):** run ごとの一時トークンを要求し、該当 VM 以外の接続は即座に切断してホスト監査ログ (`host.log`) に記録します。同時接続数は最大 64 本です。
- **opencode web プロキシ:** 1 リクエストの本文は 64 MiB (chunked 超過も 413)、loopback / unix socket の同時接続は各 64 本、リクエスト/応答ヘッダは各 64 KiB までです。Host / Origin 検査、パス正規化後の静的資産 allowlist、per-run アクセストークン (定数時間比較) で守り、ブラウザの Cookie・Authorization・Referer を上流へ渡しません。hub 本体の `/opencode/` 経路は CSP sandbox で隔離し、別オリジンの opencode 経路は hub と別オリジンになる別ポートで配信して上流の Set-Cookie を信用しません。

> **【運用前提】外部 LLM API の課金クォータ:**
> 現時点では、外部 LLM API の利用量（課金コスト）に対するクォータ制限は設けていません。API キー発行元のダッシュボード等で上限を設定してください。

## LLM API の認証プロキシ: 一時トークンで中継し本物の API キーを VM に渡さない

ホスト側のサービス窓口（LLM プロキシおよび MCP サーバー）は、run ごとに生成される一時認証トークンを要求します。

トークンはエージェントの設定ファイル（パーミッション 0600）にのみ書き込まれます。ゲスト内のサービス中継（`quagent-guest`）が接続元プロセスの PID を検証し、エージェント本体以外のサブプロセスからの窓口接続を遮断します。そのため、エージェントが実行したテストやビルドプロセスからサービスを不正利用することはできません。VM 内の Docker コンテナもホスト側サービスへの通信経路自体を持ちません。

API キー等の認証情報は VM 内には配置しません。VM 内のエージェントは `http://quagent.host:7070/llm/<provider>` を baseURL として利用し、ホスト側のプロキシが正規の API キーを付与して本来の API エンドポイントへ転送します。VM からは上流 API のドメインへ直接アクセスできません（既定のアウトバウンド通信は遮断されています）。

### プロバイダ別のプロキシ中継仕様

- **opencode:** `http://quagent.host:7070/llm/<provider>` 経由で上流へ中継します。プロキシが `secret_command` 等で取得したキーを付与します。OpenCode の API キーは Zen（Free モデルを含む全モデル）と Go（サブスクリプション）で共通であるため、`providers` に `opencode-go` または `opencode` のいずれかを設定すると、ホスト側がもう片方のエンドポイント（Zen: `https://opencode.ai/zen/v1`、Go: `https://opencode.ai/zen/go/v1`）を同一のキーで自動補完し、両方の中継ルート（`/llm/opencode` および `/llm/opencode-go`、ならびに `/zen` および `/zen/go` エイリアス）を登録します。ゲスト側では OpenCode v2 形式（`providers.<id>.settings.baseURL`）および v1 形式（`provider.<id>.options.baseURL`）の設定を生成し、VM 内から Go サブスクモデルと Zen Free モデルをシームレスに切り替えて利用できます。
- **Claude Code:** `ANTHROPIC_BASE_URL` をプロキシに向け、API キーの代わりに認証トークンを `apiKeyHelper` 経由で渡します。サブスクリプション（Pro/Max）利用時は、ホスト側で `claude setup-token` により生成した長期トークンをホスト側のみに保持し、VM 内には一時トークンのみを渡します。なお、`setup-token` は推論専用のため、VM 内の `/usage` は使用できません（ホスト側の Claude Code で確認します）。
- **agy (Antigravity CLI):** API キー利用時は `GOOGLE_GEMINI_BASE_URL` をプロキシに向け、認証トークンを `GEMINI_API_KEY` として渡します。
- **codex (Codex CLI):** API キー利用時は `OPENAI_BASE_URL` をプロキシに向け、認証トークンを `OPENAI_API_KEY` として渡します。サブスクリプション（ChatGPT Plus / Pro 等）利用時は、ホスト側の OAuth ログイン情報から短命トークンを生成してプロキシが付与します。

### agy サブスクリプション利用時の内部制御

ホスト側でログイン済みのサブスクリプションを利用する場合、ホスト側が OAuth ログイン情報から短命トークンを再生成してリクエストに付与します。

- **通信の特例 (一時的な Egress 開放と TLS 素通し):**
  起動直後のユーザー情報確認とプロフィール画像取得はゲストから直接アクセスされるため、その宛先（`www.googleapis.com` および画像ホスト）宛てのみ、`--agent agy` 指定時に一時的に egress を開放します。初回推論が通過した時点で即座に遮断します。この通信は `header_policy` 有効時も TLS 終端せず素通しします（終端すると Authorization ヘッダが落とされて 401 となり、起動できないためです）。
- **リフレッシュトークンの取得元:**
  長期の `refresh_token` は、既定でホストのトークンファイル (`~/.gemini/antigravity-cli/antigravity-oauth-token`) から読み込みます。secret-service（キーリング）や `pass` で別管理している場合は、`agy` の `refresh_token_env`、`refresh_token_file`、`refresh_token_command` で指定します（JSON または素の文字列に対応。secret-service の場合は `["secret-tool", "lookup", ...]` を指定）。
- **起動前の認証事前検証:**
  サブスクで agy を起動する前（および再起動で agy を選び直した際）は、ホスト側で `agy models` を短時間実行して認証が通るか確かめます（推論枠は消費せず、プロセスは即座に終了します）。確認に失敗した場合、初回起動時は VM を作成せずに終了し、再起動時は VM を残したまま選び直し画面へ戻ります。

### codex サブスクリプション利用時の内部制御

ホスト側でログイン済みのサブスクリプションを利用する場合、ホスト側が OAuth ログイン情報から短命トークンを再生成してリクエストに付与します。

- **通信の特例 (一時的な Egress 開放と TLS 素通し):**
  起動直後の通信のため、宛先（`chatgpt.com`, `auth.openai.com`）宛てのみ、`--agent codex` 指定時に一時的に egress を開放します。初回推論が通過した時点で即座に遮断します。この通信は `header_policy` 有効時も TLS 終端せず素通しします。
- **リフレッシュトークンの取得元:**
  既定でホストのトークンファイル (`~/.codex/auth.json`) から読み込みます。secret-service（キーリング）や `pass` で別管理している場合は、`codex` の `refresh_token_env`、`refresh_token_file`、`refresh_token_command` で指定します。
- **起動前の認証事前検証:**
  サブスクで codex を起動する前（および再起動で codex を選び直した際）は、ホスト側で `codex --version` を短時間実行して確認します。確認に失敗した場合、初回起動時は VM を作成せずに終了し、再起動時は VM を残したまま選び直し画面へ戻ります。

### 転送対象エンドポイントの制限

認証プロキシがトークンを付与して転送するのは、推論およびモデル一覧取得の操作に限定されます。

- **許可エンドポイント:** `POST /messages`、`/messages/count_tokens`、`/chat/completions`、`/responses`、`/models/*`、`GET /models`、およびそれぞれの `/v1`、`/v1beta` プレフィックス付きパス。
- **拒否エンドポイント:** ファイルアップロードやバッチ API など、その他のエンドポイントへのアクセスは HTTP 403 で拒否され、承認コンソールに通知されます。
- **許可リストの追加:** provider ごとに `"allow": ["POST /messages", "GET /models/*"]` のように明示指定することで、既定リストを上書き・カスタマイズできます。

## 外部ツール: OpenAPI / MCP サーバーをホスト側で中継する

設定の `tool_servers`（OpenAPI サーバー）と `mcp_servers`（MCP サーバー）は、ホスト側で接続してツールとして中継されます（`internal/toolserver` / `internal/mcpproxy`）。中継されたツールは `internal/exttool` のレジストリに集まり、通常エージェントには組み込み MCP のツールとして、remote login には `/cli/tool/list`・`/cli/tool/call` 経由の CLI として公開されます。どちらも同じレジストリを見るため、後述のセッションごとの選択が両経路へ同時に効きます。

- **セッションごとの選択:** 渡すサーバーはセッションごとに選べます。既定は各サーバーの `enabled`（省略時は有効）で、起動時の TUI・`--tools` / `--with-tool` / `--without-tool` で上書きできます。同じ VM のままエージェントを再起動するときも選び直せ、レジストリの差し替えで MCP のツール一覧と CLI の両方へ反映されます（外したサーバーとの接続は閉じ、実行中の呼び出しも取り消します）。選択はホスト側の人間だけが行い、ゲストからは増やせません。同じ名前を `tool_servers` と `mcp_servers` の両方に書くことはできません。
- **MCP サーバーへの接続:** `url`（Streamable HTTP）、`socket`（Unix domain socket 上の Streamable HTTP）、`command`（ホスト上で起動する stdio）のどれか 1 つです。`socket` は絶対パス、`~/...`、`@名前` の抽象ソケットだけを受け付け、相対パスは起動ディレクトリ依存になるため拒否します。socket 接続では環境変数のプロキシを使わず、`Host` ヘッダーは `localhost`、`path` はエンドポイントのパス（既定 `/mcp`）として使います。ツール一覧は接続時に取得して固定します（上流のツールが増減しても追随しません）。ツール名は `<設定キー>__<ツール名>` で、使えない文字は `_` に寄せ、最大 64 文字に収めます。中継するのはツール呼び出しだけで、resources / prompts は公開しません。sampling / roots / elicitation はクライアント能力として広告しないため、上流からホストの LLM やファイルへ触る経路は生まれません。`command` はホストのユーザー権限でそのまま実行されます（設定を書けるのは利用者本人だけですが、信頼できるコマンドだけを書く前提です）。`env` の `${VAR}` はホストの環境変数で展開します。
- **上限と検査:** MCP は 1 台あたり 128 ツール、OpenAPI は 1 台あたり 256 operation、セッション全体で 256 ツールまでです。入力スキーマは 1 件 256 KiB までとし、MCP では合計 4 MiB、OpenAPI では `$ref` 展開の作業量にも上限を設けます。タイトルは 256 バイト、説明は 16 KiB で切り詰めます。同時呼び出しは 16 件までで、各呼び出しは 2 分で打ち切り、結果は 4 MiB を超えたら返しません。Content Guard が有効な場合、呼び出し引数の生 JSON と復号後の文字列を DLP パターンで検査してから上流へ送ります（外部ツールも egress の一種のため）。呼び出しの記録（ツール名・成否・所要時間）はホスト側ログに残り、上流由来の制御文字は無害化します。引数そのものは記録しません。
- **失敗の扱い:** 接続できない・仕様を読めないサーバーは警告を出して飛ばし、他のサーバーや run そのものは止めません。セッションの途中で上流との接続が切れた場合は呼び出しエラーとして返り、自動では再接続しません（再起動時の選び直しで張り直せます）。

### OpenAPI ツールサーバーの変換

- **仕様取得と変換:** VM 起動時にホストが OpenAPI 3.x 仕様を取得し、各 operation を個別の MCP ツールとして構築します。ツール名は `<設定キー>__<operationId>` です（operationId 未定義時は HTTP メソッドとパスから自動生成し、最大 64 文字に制限）。スキーマ内の `$ref` 参照はインライン展開し、循環参照と展開量の上限超過は自動で打ち切ります。
- **引数とリクエスト構築:** パス・クエリ・ヘッダー引数は同名のツール引数となり、リクエストボディは `body` 引数に割り当てられます。ボディ形式は JSON を優先します。
- **プロキシ転送:** エージェントによる呼び出しは、ホスト側ネットワークからツールサーバーへ直接 HTTP リクエストとして転送されます。そのため、VM 内の egress 制限やプライベート IP 遮断ルールの影響を受けません。`socket` 指定時はホスト上の Unix domain socket へ直接接続し、環境変数のプロキシは使いません（`Host` ヘッダーは `localhost`、`path` は base path として仕様取得と呼び出しの両方に前置きされます）。なお、意図しない宛先変更による認証情報漏洩を防ぐため、リダイレクトには追従しません。
- **認証と機密情報の保護:** `secret_env`、`secret_file`、`secret_command` のいずれかが設定されている場合のみ、ホストが転送直前に正規の認証ヘッダーを付与します。秘密はサーバー読み込み時に 1 回だけ取り出すため、guest の呼び出しごとに `secret_command` は実行されません（秘密を入れ替えたら選び直して読み込み直します）。URL への認証情報の埋め込みは受け付けません。エージェント側から指定された `Authorization` や `Cookie` 引数は無視され、機密情報が VM 内に渡ることはありません。
- **レスポンス処理:** レスポンス本文は最大 1 MiB までテキスト形式でエージェントへ返却され、超過分は切り詰められます。バイナリデータ等についてはデータサイズのみを通知します。HTTP 2xx 以外はツール実行エラーとして扱います。

> **【脅威モデル】外部ツールの信頼境界:**
> 外部ツールサーバーおよびその仕様・ツール一覧は、ユーザーが信頼して設定したものとして扱われます。ツールの説明文やスキーマ定義はそのままエージェントのプロンプト文脈に注入されるため、悪意あるサードパーティ製サーバーを登録した場合はプロンプトインジェクションの侵入経路となり得ます。信頼できるサーバーのみを登録してください。

## ヘッダの制限 (header_policy): 動的 CA による決定論的 TLS 終端と不要ヘッダの除去

許可済みドメイン宛ての通信であっても、ヘッダ（User-Agent への機密埋め込み、Cookie、独自ヘッダ等）やリクエストボディは持ち出しの経路になります。`header_policy` を有効にすると、VM から外へ出る HTTP リクエストのヘッダを絞り、User-Agent を固定します（既定: 無効）。

```json
"header_policy": {
  "enabled": true,
  "user_agent": "quagent",
  "allow": ["Accept-Language"],
  "deny_request_body": true,
  "allowed_methods": ["GET", "HEAD"],
  "passthrough_https": ["*.pinned.example"],
  "hosts": {
    "*.example.com": { "allow": ["X-Example-*"] },
    "registry.example.org": { "allow_request_body": true, "allowed_methods": ["POST", "PUT"] }
  }
}
```

### 1. 通過ヘッダの制限と構文バリデーション
- **通過を認めるヘッダ:** `Accept`、`Accept-Encoding`、`Content-Length`、`Content-Type`、`Range`、`If-Modified-Since` のみです。Cookie、Referer、Authorization、独自の `X-*` などは転送前に除去します。
- **構文検証:** 残すヘッダに対しても値の厳格な検証を行います（RFC 1123 日時形式、数字のみの Content-Length、制御文字混入防止等）。不正な値や余計なパラメータが埋め込まれたヘッダは落とされます。
- **User-Agent 固定:** 常に指定値（既定 `quagent`）で置き換えます。
- **ボディとメソッドの制限:** `deny_request_body: true` を指定すると、リクエストボディを持つ通信を HTTP 400 で遮断します。`allowed_methods` により許可メソッドを制限できます。

### 2. 決定論的 TLS 終端 (動的使い捨て CA)
HTTPS のヘッダを検査・除去するため、ホスト側で使い捨て CA による TLS 終端（MITM）を行います。

- **証明書の検証:** 許可宛先への通信をホスト側で TLS 終端し、ヘッダを絞った後、本来の宛先サーバーへ TLS 接続を再確立して転送します。再接続時も上流サーバーの証明書はシステムのルート証明書ストアで検証されるため、セキュリティ検証が緩むことはありません。HTTP/2 受信時も適切にストリームごとにヘッダを絞り、上流へ中継します。
- **証明書ピニング対応 (`passthrough_https`):** 証明書ピニングを行うクライアントは動的 CA を拒否するため通信できません。対象ホストを `passthrough_https` に指定することで、その宛先のみ TLS 終端を行わずに透過させることが可能です（SNI / Host ヘッダーの検証は継続されます）。
- **適用範囲と制約:** 透過プロキシで TLS 終端した HTTPS、平文 HTTP、およびツールサーバー経由の呼び出しが対象です。**LLM 認証プロキシは対象外**です（プロバイダ固有のヘッダを保つため）。上流サーバーが HTTP/2 に対応していない場合は通信を中継できません（HTTP/1.1 への自動フォールバックは行いません）。また、HTTP/3 (QUIC / UDP) は透過プロキシの対象外です。

### 3. 宛先別の静的緩和と動的申請 (MCP)
- **静的緩和 (`hosts` / `allow`):** 特定宛先でのヘッダ追加、User-Agent 維持 (`keep_user_agent`)、ボディ許可 (`allow_request_body`)、メソッド緩和を指定できます。
- **動的申請 (MCP):** エージェントは MCP の `request_header_relaxation` を通じて動的に緩和を申請できます。承認コンソール上で対話的に許可し、不要になった緩和は `release_header_relaxation` で解放できます。

## データ持ち出し防止: パターン検査 (DLP) と DNS トンネリング検知で外部密輸を阻止する

quagent は VM から外部への意図しない機密情報持ち出しや、不正な外部通信チャネルの確立を多層で防止します。

### 1. コンテンツ検査エンジン (Content Guard / DLP)
Web 透過プロキシを通過するすべての HTTP リクエスト（URL、ヘッダ、リクエストボディ）を透過的かつ決定論的に走査し、機密情報のパターンを検出します。

- **検査対象パターン:**
  - **秘密鍵:** RSA、EC、DSA、OPENSSH の PRIVATE KEY ブロック
  - **クラウド認証情報:** AWS アクセスキー (`AKIA...`)、Google API キー (`AIza...`)
  - **開発プラットフォーム:** GitHub Personal Access Token (`ghp_...`、`gho_...` 等)
  - **チャット・SaaS トークン:** Slack トークン (`xox[baprs]-...`)
  - **LLM API キー:** OpenAI/LLM API キー (`sk-...`)
  - **トークン・認証ヘッダ:** JSON Web Token (JWT)
- **検知時の遮断動作:** 機密情報が検知された場合、上流サーバーへは転送せず即座に HTTP 403 Forbidden（JSON レスポンス）で遮断し、承認コンソールおよび `host.log` に遮断イベントを通知します。
- **設定:** `config.json` の `content_guard`（既定で有効、`"enabled": false` で無効化可能）により制御されます。

### 2. DNS トンネリング検知
許可済みドメイン配下の不正なサブドメインを用いた DNS トンネリング攻撃（FQDN ラベルへのデータエンコードによる外部密輸）を阻止するため、自前 DNS リゾルバにおいて以下をリアルタイム監視します。

- **検知基準:**
  - FQDN 総長: 180 文字超
  - 単一ラベル長: 45 文字超
  - シャノンエントロピー: ラベルのエントロピーが 3.8 超（Base64/Hex エンコードされた高エントロピー文字列の検出）
  - 深層サブドメイン: 6 階層以上の深層ドメイン
  - 不審なクエリタイプ: TXT、NULL、ANY 等、データの送受信に悪用されやすいレコードタイプ
- **検知時の動作:** 疑わしいクエリは上流リゾルバへフォワードせず即座に REFUSED 応答で遮断し、承認コンソールに通知します。

## PR 作成とコミット再署名: 一時鍵とホスト正規鍵の連携で安全に公開する

エージェントは `/work` の保護されていないブランチにコミットを作成し、MCP の `create_pull_request` ツールを通じてプルリクエストの作成を依頼します。PR サービスの認証トークン (GitHub / Gitea) やコミット署名鍵は VM 内には配置されません。

### コミット取り込みと再署名の流れ

1. **VM 内での一時署名:** VM 内で作成されたコミットは、run ごとに生成される使い捨て SSH 鍵によって自動的に署名されます。これが「当該 VM 内で生成された正当なコミットである」ことの証明となります。
2. **vsock 経由のブランチ取り込み:** ホスト側が vsock 経由（Git の `ext::` リモートヘルパー）でゲスト OS の `/work` からブランチを取り込みます。run 専用のベアリポジトリを使用し、フックは無効化され、Git オブジェクトはホスト側リポジトリを参照します。また `transfer.fsckObjects=true` により不正・破損した Git オブジェクトの取り込みを遮断します。
   - 複数リポジトリのときは、`create_pull_request` の `repo`（CLI では `--repo`）で `/work/<名前>` のリポジトリを選び、そのリポジトリの host 側 path と個別の bare リポジトリで取り込み・再署名・push を行います。
3. **ホスト正規鍵によるコミットの再署名:** マージ先ベースブランチと差分を照合し、正当なコミットのみをホスト側の正規鍵で再署名します。
   - **再署名対象:** マージ先ベースブランチに存在しないコミットのうち、一時使い捨て鍵による有効な署名が存在するもののみを対象とします。ホスト側の Git 設定に基づいた正規の署名鍵（対象リポジトリで有効な `gpg.*` / `user.signingkey`、`.git/config` や `includeIf` の設定を含む）で再署名します。
   - **属性の維持:** コミットの内容、コミットログ、author 情報（利用者の名義）は一切変更せず、committer のみ利用者の情報に設定されます。
   - **既存コミットの保護:** ホスト側リポジトリに既に存在するコミット（他者が作成したコミットや未 push のコミット）は、ハッシュ値も署名も変更せずに維持されます。既に push 済みのコミットがゲスト側に残っている場合も内容の一致を確認してそのまま利用します。そのため、同一 PR への追加コミットによって過去のコミットハッシュが改変されることはありません。
   - **拒否条件:** 署名が存在しないコミットや、ホスト側にも存在しない不正なコミット（VM 内で署名を無効化して作成されたものなど）が含まれている場合は処理を拒否します。
4. **push と PR 作成:** ホスト側リポジトリの `origin` リモートへブランチを push し、PR を作成します。GitHub は `gh` CLI、Gitea / Forgejo は REST API を使います。既に PR が存在する場合はブランチを更新し、依頼されたタイトル・本文が現在の PR と違えば更新します。ドラフト状態は依頼の `draft` で変更できます。

### 対応する PR サービス (GitHub / Gitea)

PR 作成は forge (GitHub / Gitea) の違いを吸収する形に抽象化されています。`config.json` の `pr.forge` で切り替え、既定は GitHub (`gh` CLI) です。`"gitea"` を指定すると Gitea / Forgejo の REST API で PR を作成・更新します (`gh` も `tea` も不要)。`"auto"` にすると origin のホスト名で選ぶため、GitHub と Gitea のリポジトリを 1 つの設定で併用できます。

| キー | 内容 |
| --- | --- |
| `pr.forge` | `"github"` (既定) / `"gitea"` / `"auto"`。`"auto"` は origin のホスト名が `pr.gitea.url` と同じなら Gitea、それ以外は GitHub |
| `pr.gitea.url` | Gitea の base URL。API は `<url>/api/v1` を使う。サブパス設置なら `https://example.com/gitea` |
| `pr.gitea.token_env` / `token_file` / `token_command` | API トークンの取得方法。いずれか 1 つだけ指定する |
| `pr.gitea.owner` / `pr.gitea.repo` | 任意。origin の URL から owner/repo を解釈できないリモートのときだけ指定する |

- **forge の自動選択:** `pr.forge` が `"auto"` のとき、run の開始時に origin の URL からホスト名を取り出し、`pr.gitea.url` のホスト名と一致すれば Gitea、一致しなければ GitHub を選びます。判定に使うのはホスト名だけで、ポートとパス (サブパス設置) は見ません。origin を持たないリポジトリでは push も PR もできないため、この時点でエラーにします。
- **トークンの非保持:** トークンは PR の作成・更新の直前にホスト側で取得し、VM には渡しません。取得に失敗した場合は push を済ませたままエラーを返します (PR は作られません)。API がエラーを返した場合も push は取り消さずエラーを返します。
- **トークンのスコープ:** Gitea の API トークンには、対象リポジトリで PR を作成・更新できる権限が必要です。repository の read/write に相当し、Gitea のスコープ表記では `write:repository` です。読み取り専用のトークンでは PR を作成・更新できません。
- **TLS 信頼:** Gitea クライアントはホストの既定の TLS 検証を使い、証明書検証を無効化する設定を持ちません。自己署名証明書の Gitea へ接続するには、ホストの信頼ストアに CA を追加します。
- **push 認証:** push は従来どおりホスト側 Git の設定 (SSH 鍵や credential helper) で行います。PR 用のトークンを push には使いません。
- **既存 PR の判定:** 開いている PR を API のページを進めて取得し、head ブランチ名と head リポジトリ (owner/repo) の両方が一致するものを対象にします。閉じた・マージ済みの PR は使い回しません。
- **更新:** 対象の PR があれば、タイトル・本文が依頼と違うときだけ PATCH で更新します。無ければ作成します。
- **ドラフト:** `draft: true` で新規作成をドラフトにし、既存 PR はドラフトに戻します。`draft: false` で既存のドラフトをレビュー可能にします。`draft` 省略時は既存 PR の状態を変えず、新規作成は通常の PR です。GitHub は `gh pr ready` (ドラフトに戻すときは `--undo`、gh 2.32 以降) を使い、Gitea は作成時と PATCH の `draft` フィールドを使います。
- **forge 非依存の制御:** 再署名、保護ブランチ、force push の防止、承認フロー (`--pr-approval`) は forge によらず同じように動作します。

### 署名鍵と認証情報の隔離

SSH 署名で ssh-agent を利用している場合は、quagent 起動時の環境変数 `SSH_AUTH_SOCK` が参照されます。SSH エージェント転送経由で接続している環境では、転送元のセッションが切断されると以降のコミット署名に失敗します（tmux にアタッチし直しても quagent 本体の実行環境変数は変更されません）。

コミットの author は利用者の名義で作成されます。VM にはホスト側 Git の `user.name` / `user.email` のみが渡され、署名秘密鍵や PR サービスの認証トークン (GitHub / Gitea) は渡されません。

### プッシュ制御と保護ブランチ

- **プッシュ先の固定:** push 先のリモートは `origin` に固定されています。保護されたブランチ（既定: `main` / `master` / `develop`、`config.json` の `pr.protected_branches` でカスタマイズ可能）への直接 push は拒否されます。
- **force push の防止:** リモートに同名ブランチが存在する場合、先端までのコミットがすべてゲスト側のコミットと一致していれば（以前に quagent が push した PR ブランチであれば）追加コミットを正常に push できます。一致しないコミットが含まれている場合は強制上書き（force push）を行わずエラーとします。
- **未 push コミットの混入防止:** VM に同期されるコミットは既定で origin に公開済みのものに限定されるため、ホスト側の未 push コミットが意図せず PR に混入することはありません。`--local-head` を指定した場合は現在チェックアウト中のブランチの未 push コミットも VM に同期され、PR として origin へ公開対象となり得ます（前述の通り、ホスト側の既存コミットは再署名されずそのまま維持されます）。

### 承認フロー (`--pr-approval`)

PR 作成は既定で承認制（`--pr-approval`、TUI の起動設定「PR を承認制にする」が既定有効）です。ホスト側がブランチを取り込んで push する直前に、承認コンソール上でブランチ名、マージ先、タイトル、本文を提示して `y` / `n` の確認を求めます。承認者が判断の代わりに質問を返すと、PR は作成されず質問文がエージェントへ戻ります。エージェントは回答を `note` に添えて `create_pull_request`（CLI では `quagent pr create --note`）を再実行し、何度でも質問・リテイクできます。

- `n` が入力された場合や応答がない場合 (既定 10 分、`approval.decision_timeout` で変更可能) は、push および PR 作成は中止されます。
- 自動 push に戻す場合は `--pr-approval=false` を指定します。
- 承認フローを有効にした場合でも、PR 作成後に PR サービス上で内容を最終確認することを推奨します。

## remote login モード: ホスト側 ephemeral Tailscale ノードと vsock SSH 橋渡し

remote login (`--remote`、エージェントの選択とは独立した起動オプション) は、外部エージェント (Muse など) が Tailscale 経由の SSH で VM を操作するための機能です。`--agent none` と組み合わせると、VM 内でコーディングエージェントを自動起動しません。隔離の主体をホスト側に置く原則を保つため、Tailscale ノードはゲストではなくホスト側の per-run sidecar (`internal/remote`) として動かします。

```text
外部エージェント ──SSH over Tailscale──► ephemeral node (host 側 userspace tailscaled)
                                             │ tailscale serve --tcp=22 → 127.0.0.1:<bridge>
                                             ▼
                                      quagent (host) ──vsock :7001──► guest 127.0.0.1:22 (sshd)
                                                                         │
guest quagent CLI ──127.0.0.1:7070──► host 窓口 (/cli/) ──► access.Manager / PR publisher
```

- **Tailscale 認証:** auth key はホスト側で `config.remote` または環境変数 `TS_AUTHKEY` から取得し、0600 の一時ファイルに書いて `tailscale up --auth-key=file:...` に渡します (argv や環境変数には載せず、起動後にすぐ削除)。ゲストの cloud-init・ディスク・環境には置きません。ノードは run ごとに一意なホスト名で登録され、終了時に `tailscale logout` します。ノードが ephemeral になるのは auth key の ephemeral 属性によるもので、auth key 側でタグ (例: `tag:quagent-vm`) と ephemeral 属性を付け (ephemeral な auth key を使い)、ACL で SSH ポートのみを許可する運用を前提とします。
- **SSH の経路:** ゲストの sshd は cloud-init で `ListenAddress 127.0.0.1` / `AllowUsers agent` / 鍵認証のみ / root 不可 / ポート・エージェント・ソケット転送とトンネル無効に設定し、`sshd-vsock.socket` などの不要なソケットは mask します。`ForceCommand` で SSH セッションのシェル・コマンドも `quagent-guest __sandbox` を経由させ、seccomp / Landlock の対象にします。ホストは `sshd` の 22 番待ち受けが 127.0.0.1 のみであることを確認してから公開します。ホスト sidecar とゲストの間は新設した vsock ポート 7001 の生ストリーム中継だけで、ゲストから tailnet への経路はありません。
- **MCP 相当 CLI:** ゲストには `/usr/local/bin/quagent` (既存バイナリの `__cli`) を置き、`control` パッケージがホスト窓口の `/cli/` に公開する HTTP API を叩きます。対象は既存 MCP ツールと同じネットワーク許可・動的ヘッダ緩和・PR 作成と、このセッションへ渡された外部ツールの呼び出し (`quagent tool list/call`) です。認証は従来の run ごとの一時トークン (`~/.quagent/remote-token`, 0600) のみで、実際の許可・PR は人間の承認コンソールを必ず通ります。remote モードではエージェント本体プロセスが存在しないため、ゲストの窓口リレーは PID による本体プロセス検証を行わず、トークンを持つ CLI 要求を受け付けます。組み込み MCP のエンドポイント自体も同じトークンで公開しますが (中身は CLI と同じ操作と外部ツールだけです)、LLM 認証プロキシは公開しません。どの外部ツールを渡すかはホスト側がセッションごとに決め、ゲストからは増やせません。
- **スキル:** スキル本文はバイナリに埋め込み、`~/.quagent/skills/remote-agent/SKILL.md` に配置するとともに `quagent help` / `quagent skill` で表示します。CLI のコマンド体系と常に同じ版になります。
- **上ペインと承認:** tmux の下ペイン (承認コンソール) は通常モードと同じです。上ペインは接続先 (Tailscale ノード名・IP・SSH コマンド) と、SSH で実行されたコマンド履歴 (最新 20 件、時刻付き) を表示します。非対話の `ssh host command` は `quagent-remote-command` が、対話シェルのコマンドは `/etc/profile.d/quagent-remote-history.sh` が `PS0` (実行直前) で `~/.quagent/ssh-commands.log` (0600) に追記し、ホストは vsock 経由で末尾を読んで制御文字を無害化して表示します。
- **ライフサイクル:** SSH 切断では停止せず、ユーザーが明示的に終了したときだけ sidecar のログアウト・停止と VM 破棄を行います。`tailscaled` には `Pdeathsig` を設定し、親が異常終了しても孤児として残らないようにします。remote モードから通常エージェントへ切り替えた場合は CLI トークンを削除し、Tailscale ノードも停止します。

## Web 遠隔操作 (hub): ワンタイム URL と tmux control mode で Tailscale 越しに操作する

`quagent hub` はホスト側に常駐するデーモンで、登録された run セッションの**端末 (エージェント TUI)** と**承認コンソール**をブラウザへ中継します。スマートフォンからの利用を想定し、Tailscale 越しのアクセスを前提とします。VM 側には新しい通信経路を追加せず、ホスト側の既存の制御点（`console.sock` と tmux）を再利用します。

```
[スマホ / ブラウザ]
      │  HTTP / WebSocket (Tailscale が WireGuard で暗号化)
      ▼
[quagent hub (ホスト常駐)]
      ├── unix socket: hub.sock        … run からの登録 (既存の経路、生存確認を兼ねる)
      ├── unix socket: run.sock        … hub が run の state を走査して接続し直す経路
      ├── unix socket: console.sock    … 承認コンソール (既存プロトコルの ui クライアント)
      └── tmux -C attach-session       … 端末の中継 (control mode)
               │
               ▼
      [quagent run / tmux セッション] ── vsock ──► [VM (エージェント)]
```

### 1. セッションの登録 (hub.sock と run.sock)

hub と run の境界は**寛容 (lenient)** です。hub は run を探しに行って接続する側で、古い run を理由に拒否せず吸収します。接続・再接続のたびに互いの登録プロトコルの版を申告して確認し、結果をセッション情報に残します。厳格な境界 (run とイメージの版確認) とは別の扱いです。

`quagent hub` は `~/.local/state/quagent/hub.sock`（パーミッション 0600）で待ち受けます。`quagent run` で「hub に登録する」を有効にすると、従来どおり run プロセスがこの socket へ新行区切り JSON でセッション情報（run の ID、表示名、リポジトリ、エージェント、tmux セッション名、`console.sock` のパス）を送り、**接続を保持**します (古い hub との互換のため残す)。

同時に run は自身の作業ディレクトリ `~/.local/state/quagent/runs/<work>/run.sock`（0600）で hub からの接続を待ち受けます。hub は起動時と一定間隔 (既定 2 秒、`console.sock` の再接続と同じ間隔) で `RunsDir` を走査し、`run.sock` があって登録されていない run へ能動的に接続します。run は接続されたら同じ `register` メッセージを送り、hub が `registered` を返して登録を復元します。これにより **hub を再起動しても、動き続ける run は state から再発見されて orphan にならない**。再発見した接続でも URL の再発行 (`reissue`) を使えます。

- **生存確認:** 登録は接続そのものが生存の根拠です。登録接続がすべて切れると hub は登録を破棄します（ハートビート用の別メッセージは不要）。同じ run が dial 登録と hub からの再発見で二重に接続しても、run が送る `instance` で同じ run と識別し、1 つのセッションに接続を紐づけます。接続が 1 つでも残っていれば登録は維持されます。
- **応答と再発行:** hub は登録に対してワンタイム URL（後述）を返し、run はログに表示します。run は同じ接続で URL の再発行（`reissue`）を要求でき、hub は新しいワンタイム URL（`reissued`）を返します。起動は承認コンソール TUI の `r` キーから行います。
- **版の確認:** 登録プロトコルの版は `ProtocolVersion`（現在 1）として定義し、`register` と `registered` の任意項目 `version` で申告し合います。hub は相手の版を `Session.RunVersion` に、確認結果を `Session.VersionStatus`（`match` / `mismatch` / `unknown`）に保持し、`/api/session` の `run_version` / `version_status` / `hub_version` で参照できます。申告の無い古い run は `unknown` として吸収し、不一致も拒否せず `mismatch` としてログとセッション状態に残します。
- **信頼境界:** socket は 0600 のため、登録できるのは同一ユーザーのプロセスだけです。登録の有無は run ごとのオプトインです。
- **上限:** 同時登録数（既定 32）を超える登録は拒否します。

### 2. 認証: ワンタイム URL を Cookie に交換する

登録時に hub は 32 バイトの乱数シークレットを発行し、`{base_url}/s/{secret}` を run へ返します。

1. ブラウザが `GET /s/{secret}` を開くと、hub は生存するセッションに一致し、かつ**未交換**の場合に限り、セッション束縛の別トークンを持つ `HttpOnly` / `SameSite=Lax` の Cookie を発行し、`/` へリダイレクトします。
2. 交換に使った URL のシークレットは消費され、以降その URL は無効になります（再アクセスには再発行が必要）。URL を共有しても、最初に開いた者だけが入れます。
3. Cookie のトークンは hub のメモリにのみ保持し、セッション終了または hub の再起動で失効します。

- **再発行:** 承認コンソール TUI から URL を再発行すると新しいシークレットが発行され、以前の URL は使えなくなります。一方、発行済みの Cookie（1 セッションあたり最大 8 個）は有効なまま残るため、接続済みの端末は切れず、新しい端末を追加できます。
- **総当たり対策:** シークレットは定数時間比較し、交換試行はレート制限します。不一致時は一律同じ応答を返し、シークレットをログに残しません。
- **DNS リバインディング対策:** 許可したホスト名（`base_url` のホスト）以外の `Host` ヘッダのリクエストは拒否します。
- **WebSocket の Origin:** `Origin` があれば、`base_url`（または実際の待ち受け）の `scheme://host:port` と一致するものだけを許します。Cookie はポートに紐づかないため、ホスト名だけで比べると同一ホストの別ポートのページから Cookie 付きで接続できてしまいます。
- **状態を変更する POST の Origin:** 運用者 Cookie に依拠して状態を変更する POST (セッション終了、パスキーの削除・名前変更、パスキー登録の開始) は、WebSocket と同じ基準で `Origin` があれば許可した基点とポートまで照合し、一致しなければ拒否します。ログイン前の経路 (パスキーログインの開始、パスワードログイン) は認証 Cookie に依拠しないため対象外です。WebAuthn の finish (ログイン・登録) は、ライブラリが clientData の Origin を RPOrigins と照合するため重ねません (許可する基点の集合が異なります)。
- **待ち受け:** 既定では Tailscale の IP にだけバインドし、`0.0.0.0` にはバインドしません。トランスポートは Tailscale (WireGuard) が暗号化します。`tailscale serve` で HTTPS を前置する構成も可能で、その場合は `base_url` を `https://…` にし、Cookie に `Secure` を付けます。

### 3. 端末の中継: tmux control mode

run の tmux セッションは、ペイン 0 がエージェント（`quagent __attach` → vsock → ゲスト PTY）、ペイン 1 が承認コンソールです（`runTmux`）。hub は `tmux -C attach-session -t <session>` を子プロセスとして起動し、control mode の制御行を解釈して、エージェントのペイン分だけをブラウザへ送ります。

control mode のワイヤ仕様は実機（tmux 3.5）で確認済みです。

- **出力:** `%output %<pane-id> <data>` の形で全ペイン分が届きます。hub は `tmux list-panes -t <session> -F '#{pane_index} #{pane_id}'` で解決したペイン 0 の ID（例 `%0`）に一致する行だけを抽出します。
- **エスケープ:** `<data>` は非可印バイトと `\` を 3 桁八進 `\ooo`（例: `\033`、`\007`、`\134`）でエスケープします。UTF-8 の高位バイトはそのまま流れます。デコーダは `\ooo` のみを戻し、それ以外は素通しします。
- **入力 (打鍵):** ブラウザの打鍵（xterm.js が生成するエスケープシーケンスを含む）を、`send-keys -t <pane> -H <hex...>` で生バイトのまま送ります。
- **入力 (貼り付け):** まとまった入力は tmux のバッファ経由で送ります。0600 の一時ファイルに書いて `load-buffer` でバッファへ読み込み、`paste-buffer -d -r` でペインへ一括して書き込みます。`send-keys` は 512 バイトごとに 1 コマンドを流し、各バイトをキー入力として 1 つずつ注入するため、長い貼り付けほど遅くなります（実測で `paste-buffer` の 2〜5 倍）。`paste-buffer` はバッファの中身をまとめてペインへ書くため、長い文字列でも速く流せます。ブラウザが付けたブラケットペーストのマーカーはそのまま通し、tmux 側では付け直しません（`-p` なし）。tmux 3.7 以降はバッファを
`vis(3)` に通すため ESC が `^[` に置き換わり、ブラケットペーストのマーカーも壊れます。
`list-commands paste-buffer` のフラグに `-S` があるときだけ `-S` を付け、元のバイト列の
まま流します（3.6 以前は変換自体が無いので付けません）。打鍵との判別は入力の大きさ（`pasteThreshold`）とブラケットペーストの開始マーカー（`ESC[200~`）で行います。ブラウザは 1 メッセージが WebSocket の読み込み上限（1 MiB）を超えないよう、貼り付けを分割して送ります。
- **リサイズ:** `refresh-client -C <cols>x<rows>` で control クライアントのサイズを伝えます。セッションには `window-size smallest` を設定し、複数のクライアント（ブラウザの hub と実端末）が同時に見るときは小さい方の大きさに合わせます。大きい方（`largest`）に合わせると、小さい方の端末が大きい方の描画に引きずられて見切れます。
- **フロー制御:** 出力が追いつかないと tmux は `%pause` を送ります。hub は上限付きのキューで滞留させ、溢れたら `refresh-client -A` で `%pause`/`%continue` を制御します。ブラウザが遅い間も run 本体はブロックしません。
- **画面偽装と OSC 52:** エージェントのペインは `__attach` が OSC 52 を除去してから tmux に渡しているため、ブラウザへは流れません。xterm.js にはクリップボード連携を付けません。
- **配色 (テーマ):** ブラウザ UI は CSS カスタムプロパティでダーク (既定) とライト (白磁色基調) の 2 配色を持つ。`data-theme` 属性が無ければ `prefers-color-scheme` に追従し、ヘッダのボタンが `data-theme="light|dark"` を付けて固定する (選択はブラウザの `localStorage` に保存)。描画前に配色を確定するため、CSP の `script-src 'self'` の範囲で `assets/theme.js` を `<head>` から同期読み込みする。端末 (xterm.js) は CSS 変数を読まないため、同じ配色を JS 側にも定義し、切り替え時に `term.options.theme` を差し替える。エージェント TUI 側の配色は、端末への OSC 10/11/12 (前景・背景・カーソル色) の問い合わせで決まる。tmux はクライアントの接続状況で問い合わせの転送先を変える (実端末が付いていればその実端末、外れるとハブの制御クライアント) ため、答える主体が揺れると配色が変わる。そこで `__attach` (`internal/guest` の oscFilter) が色問い合わせに直接答え、応答をエージェントの入力へ差し込む。配色は `quagent run` が起動時の端末の背景色 (OSC 11) から判定し、`--term-theme light|dark` で固定できる。hub の起動フォームはブラウザの現在の配色を `POST /api/launch` の `theme` に載せ、hub が子プロセスへ `--term-theme light|dark` を渡すので、hub からの起動はブラウザの配色に従う (TUI からの起動は従来どおり TUI 端末の依存になる)。判定できなかったときは、run が作る作業ディレクトリの `theme` ファイルを読む。hub はブラウザの配色を端末の WebSocket で受け取り、そのファイルへ書く (`Session.SetTheme`)。これで run 側が配色を判定できない環境でも、答える主体が tmux クライアントの接続状況で揺れない。ファイルのパスは run が `--theme-file` で `__attach` に、登録で hub に伝え、hub は RunsDir 配下の `theme` に限定して書き込む。どちらの配色も無ければ問い合わせは従来どおり素通しする。
- **端末モードの同期と初期画面:** control mode は接続後の新しい出力しか流さないため、繋いだ直後は `capture-pane` の現在画面に加えて、ペインが有効にしている端末モード (代替画面・マウス報告の種別と SGR/UTF-8・ブラケットペースト・カーソル表示・キーパッド・折り返し) とカーソル位置を tmux の表示フォーマットから取り出し、対応するエスケープシーケンスを xterm.js へ送ります。これで起動時に有効化されたマウス操作や貼り付けが、後から接続したブラウザでも効きます。スナップショットに反映済みの出力 (tmux の応答時点までの `%output`) は番号で区別して流し直さないため、スナップショットと古い出力が混ざって TUI の画面が乱れるのを防ぎます。
- **スクロールの制限:** 端末の中継は接続時の可視画面と以降の出力だけで、tmux の history は通常画面の分しか持たない。エージェント TUI は代替画面を使うため tmux 側にスクロールバックが無く、xterm.js のローカルスクロールバックにも履歴が溜まらない。ホイールは、アプリがマウス報告を有効にしていればマウスホイールとして、無効なら代替画面では上下キーとしてペインへ送られる。タッチのスワイプは xterm.js がローカルスクロールバックの操作にしか使わず、代替画面では動かない (既知の制限)。

### 4. 承認コンソールの中継

hub はセッションの `console.sock` へ `{"type":"ui"}` として接続し、既存プロトコル（`request`/`settled`、`relaxrequest`、`prrequest`、`dockerrequest`、`batchrequest`、`clip`）を受信してブラウザへ配信します。ブラウザからの判断は `decide` / `relaxdecide` / `prdecide` / `dockerdecide` / `batchdecide` / `clipdecide` として返します。URL 再発行（`hubreissue` / `hubreissued`）は承認コンソール TUI だけが使い、hub はブラウザからの `hubreissue` を受け付けず、`hubreissued`（新しいワンタイム URL）もブラウザへ中継しません。

- 端末側の承認コンソール TUI と hub は**並立**します。申請の決着はどちらからでも行え、二重決着は冪等に処理されます（既存の `claim`/settle 実装）。
- ブラウザの承認パネルは TUI と同じ「承認待ち / ログ / 履歴」の 3 タブを持ちます。進行中の申請は承認待ちに、`log` はログに、決着した申請は履歴に表示します。ログと履歴はブラウザ側で保持し、それぞれ古いものから捨てます（ログ 1000 件、履歴 200 件）。
- `console.sock` が切れた場合は hub が再接続します（既存の UI クライアントと同じ挙動）。

### 5. 画面の導線・セッション操作画面・終了操作

- **共通ヘッダ:** ログイン後の画面 (セッション一覧 `/`、設定 `/settings`、端末 `/session/<ID>`、セッション操作画面 `/sessions/<ID>`、起動ログ `/sessions/<ID>/startup`) に共通のナビゲーションを置き、セッション一覧と設定へのリンク、現在位置 (`active` / `aria-current="page"`) を示します。旧 `/account` は同じ設定画面を返す別名として残します。既存の Cookie・WebAuthn (RP ID / Origin)・tsnet の `base_url` 導出は変えません。
- **設定画面:** `/settings` は運用者認証を必須にし、`<section>` と見出しで区切ったセクションを縦に並べます (将来のセクション追加は `<section>` を足すだけ)。現在のセクションはパスキーのみで、登録・一覧・名前変更・削除をここに集約します。削除は行に常時表示せず、行の「操作」を開いて「削除…」を選び、パスキー名を示す確認ダイアログ (`<dialog>`) で確定してから `POST /api/passkeys/delete` を呼びます。
- **端末画面と詳細:** 端末画面 `/session/<ID>` をセッションの基本画面にし、一覧の「詳細」リンクは廃止します。端末画面の「詳細」ボタンは同じ画面の native `<dialog>` を開き、既存の `GET /api/sessions/<ID>` (既存の `/api/session?session=<ID>` も同じ内容) を JS が取得して、リポジトリ、状態 (`running` / `terminating`)、開始時刻 (`started_at`)、run の識別子、エージェント種別、登録プロトコルの版と確認結果 (`hub_version` / `run_version` / `version_status`)、remote login の接続情報、起動ログへのリンクを textContent で描画します。リポジトリの表示は、run が登録時に渡す表示用文字列 (origin の URL を資格情報を除いて使い、取れなければディレクトリ名) を使い、ホスト側のローカルパスは画面に出しません。ダイアログは読み込み中・対象なし (404)・取得失敗 (通信エラー/5xx) を出し分けます。旧 `/session/<ID>/detail` は `/session/<ID>` へ 302 転送します (agent=none のセッションは `/sessions/<ID>` へ)。セッション一覧の行リンクは端末画面を指し、agent=none と OpenCode セッション (`OpenCode` socket を持つ run) は `/sessions/<ID>` を指します。
- **セッション操作画面:** `/sessions/<ID>` (ワンタイム URL 交換後の `/`) は端末一色ではなく、概要 (メタデータと状態)、操作 (既存の終了操作と端末画面へのリンク)、エージェント表示、承認パネル (既存の承認待ち / ログ / 履歴) をセクションに分けた構造化 Web 画面です。通常のセッションは xterm.js の端末コンポーネントを埋め込み、OpenCode セッションは xterm を埋め込まず OpenCode セクションと「端末を開く」(`/session/<ID>`)・「OpenCode を開く」の両方のリンクを表示します。詳細は画面内に表示し、端末画面の詳細ダイアログと同じ項目を持ちます。操作画面は運用者とそのセッションの Cookie だけが開けます。
- **remote login:** remote login が有効なセッションでは操作画面に xterm を強制せず、承認パネルと接続情報 (既存の `remote.json` があれば `remote_hostname` / `remote_dns` / `remote_ips` / `remote_ssh` を API に含める) を表示し、既存の状態表示 TUI は端末画面へのリンクから開けるようにします。セッション一覧からは `/sessions/<ID>` の操作画面へ入ります。`remote.json` が無い古い run では接続情報の項目を出さないだけでエラーにしません。
- **端末の排他利用:** agent=none 以外のセッションの端末 (xterm.js) は 1 つのブラウザセッション (Cookie) だけが保持します。同じブラウザの複数タブは同じ保持者として扱いますが、別のブラウザセッションから接続した場合は WebSocket をカスタムコード `4001` と理由で閉じ、画面に「別のブラウザで使用中」の案内と再接続ボタンを出します (無言で失敗させません)。既存の同時接続数の上限 (`maxViewersPerSession`) は従来どおり併用します。
- **起動ログ:** hub は起動ログをメモリに保持し、`GET /api/startup/<ID>` (運用者認証限定・GET のみ) で状態 (`starting` / `running` / `failed` / `unavailable`)・ログ・失敗理由を返します。`GET /api/startup/<ID>/events` (別名 `/stream`) は同じ状態を Server-Sent Events で流し、初回の現在値に続いて追記・完了・失敗を配信し、terminal な状態を送ったら接続を閉じます。`POST /api/launch` の `startup_url` は API ではなく起動ログ画面 (`/startup/<launchID>`) を返し、画面は SSE でログを流します。run の登録で `running` になったら `session_url` (`/sessions/<ID>`) の操作画面へ自動的に移り、失敗時は画面に留まって「起動に失敗しました」の見出し・理由とログ全文を読める・コピーできる状態にします。ログの無い古い run はエラーにせず `unavailable` (「起動ログはありません」) とします。
- **終了操作:** `POST /api/sessions/<ID>/terminate` は、状態を変更する要求として `Origin` があれば許可した基点 (基点 URL と実際の待ち受け、ポートまで比較) と照合し、一致しなければ拒否します (Cookie はポートに紐づかないため、同一ホストの別ポートのページからの要求も拒否します)。そのうえで run の `console.sock` へ既存のコンソール終了操作と同じ `{"type":"quit"}` を送ります。run は `runTmux` の `waitSession` で tmux セッションを閉じ、`run` 本体が終了して VM を破棄します (エージェントのプロセス終了だけでなく VM の停止まで含む)。一覧・端末画面・構造化された操作画面の終了ボタンは共通の native `<dialog>` による確認モーダルを開き、確定したときだけ `POST /api/sessions/<ID>/terminate` を呼びます。キャンセルと Esc は何もせず閉じ、通信中は確定とキャンセルを無効にして二重送信を防ぎます。要求後は状態 (`terminating`) を反映して登録が消える (404) までポーリングし、消えたらセッション一覧 (`/`) へ戻します。端末の WebSocket がセッション終了で閉じた場合や、構造化画面を開いている間に別経路でセッションが終了した場合も、404 を確認してから一覧へ戻します (切断のまま再接続を繰り返しません)。hub が `run.sock` 経由で再発見した接続でも、登録時に受け取った `console.sock` を使うため同じように終了できます。既に終了要求済みのセッションへの再要求は 2 回目の `quit` を送らず状態だけ返します。

### 6. 設定と起動

```json
"hub": {
  "enabled": false,
  "listen": "tailscale",
  "port": 8787,
  "base_url": "",
  "tsnet": {
    "enabled": false,
    "hostname": "quagent-hub",
    "port": 443
  },
  "operator": {
    "username": "",
    "password_hash": ""
  }
}
```

- `enabled` は既定 false（オプトイン）。`quagent hub` で起動します。
- `operator` はパスワードログインの運用者。`password_hash` は Argon2id の PHC 文字列で、`quagent hub set-password USERNAME` が対話入力 (確認のため 2 回) から作って保存します。平文は argv にも設定ファイルにも置かず、`password_hash` が空ならパスワードログインの経路 (`POST /api/password/login`) は登録しません。ログインは同じ送信元 + ユーザー名の連続失敗 5 回まで許し、5 分間 (最初の失敗から) 拒否します。ユーザー名違いでも設定済みハッシュでダミーの Argon2id 検証を行い、失敗応答は一律 401 です。
- `listen` は `"tailscale"`（既定。`tailscale ip -4` の IP にバインド）または `"127.0.0.1:PORT"` のような明示アドレス。`tailscale serve` で HTTPS を前置する場合は `127.0.0.1` を使います。
- `base_url` は URL 生成に使う外部からの基点。未指定なら `http://<tailscale-ip>:<port>`（tsnet 有効時は `https://<ノードの DNS 名>`）。
- `tsnet` はホストの Tailscale とは別のノードとして内蔵 Tailscale で待ち受ける設定（既定は無効）。有効時は `hostname`（既定 `quagent-hub`）と `port`（既定 `443`）で tailnet 上の HTTPS を待ち受けます。認証キーは付けず、未ログイン時はログに出力されるログイン URL でログインします。state は `~/.local/state/quagent/tsnet` に 0700 で永続化し、終了時にも消しません。`base_url` が未指定ならノードの DNS 名から `https://<DNS名>` を導出し、WebAuthn の RP ID / Origin もそこから導出されます。
- run 側は `quagent run --hub` または TUI の「hub に登録する」でオプトインします。hub が起動していない場合は警告して登録せずに続行します（run を失敗させません）。
- **端末からの切り離し:** `--hub` 付きで対話的に起動した run は、VM の起動と hub 登録 (再発見用の `run.sock` の用意を含む) が済んだ時点でバックグラウンドへ移り、前景の TUI は終了します。Go に fork() が無いため、起動時に同じ実行ファイルを `QUAGENT_HUB_FORK_CHILD=1` を付けて re-exec し、子が起動状態を専用パイプ (fd 3) で親へ返す方式にしています。親は状態を受け取るまで待ち、成功 (`ready`) なら子を切り離して終了し、登録できず前景の TUI を続ける (`stay`) なら子の終了を待ちます。子は成功時に setsid と標準入出力の `run.log` への付け替えを行い、tmux セッションには attach せずその終了だけを待ちます。hub が起動した子 (`QUAGENT_LAUNCH_ID` あり) は既に Setsid で切り離されているので再フォークせず、同じ headless の待ち方にします。登録できなければ run は終了し、hub 側で起動失敗として扱われます。

### 6. 上限と脅威モデル

| 項目 | 上限 / 方針 |
| --- | --- |
| 登録セッション数 | 既定 32 |
| セッションあたりの閲覧クライアント | 既定 4 |
| WebSocket フレーム / バッファ | 1 MiB、溢れたら停止（`%pause`） |
| シークレット交換の試行 | レート制限（総当たり防止）、失敗応答は一律 |
| 待ち受け | Tailscale IP のみ（既定）、`Host` ヘッダ許可リスト |
| ブラウザの CSP | `default-src 'none'`、`script-src 'self'`（eval・inline 不可）、`style-src 'self' 'unsafe-inline'`（後述） |

- **CSP とヘッダ:** 配信するページには `default-src 'none'` を土台にした CSP を付け、`script-src 'self'` で自前のスクリプトだけを許します（`eval` もインライン `<script>` も使いません）。`style-src` だけは `'unsafe-inline'` を許します。端末表示の xterm.js はターミナルごとに `<style>` を注入するため、これが無いと描画できないためです（xterm.js は `eval` / `new Function` を使わないことを同梱物で確認済み）。自前の CSS は外部ファイルに置き、`'unsafe-inline'` が要る理由を xterm.js だけに限定しています。ほかに `X-Content-Type-Options: nosniff`、`Referrer-Policy: no-referrer`（ワンタイム URL の Referer 漏洩防止）、`X-Frame-Options: DENY` を付けます。

- **ブラウザの権限 = そのセッションの操作権:** 認証された閲覧者は、そのセッションの承認判断と端末入力を行えます（ローカルの承認コンソールと同等）。したがって URL/Cookie の漏洩はセッションの乗っ取りに等しく、Tailscale のネットワーク境界とワンタイム URL が主要な防御です。
- **VM の攻撃面は増えない:** hub はホスト側で完結し、VM からの新しい経路や権限を追加しません。既存の `console.sock` と tmux を読むだけです。
- **非特権:** hub も他のホスト側処理と同様に非 root で動作します。

## Discord Bot 承認: ホスト側ブリッジで Discord API v10 と Gateway を使う

`discord` 設定があるとき、`quagent run` は承認コンソール (`internal/console`) の `ApprovalObserver` に `internal/notify` の Bridge を登録します。Bridge は承認待ちの発生・更新・決着を非同期キューで受け取り、ホスト側から Discord Bot として投稿・編集します。Bot を設定しない場合は従来どおり承認コンソールだけで動作します。

- **接続先の既定は本物の Discord:** API の基点は既定で `https://discord.com/api/v10` です。noticord などの Discord 互換サービスは `api_base_url` を明示したときだけ使います。実装は Discord 公式 API v10 / Gateway v10 の仕様に合わせ、互換サービス固有の癖は quagent 側で吸収しません。
- **投稿と編集:** 承認依頼は embed (`title` / `description` / `color`) と action row のボタン (`type: 2`, `style: 3/1/4/2`) で投稿します。ボタンの `custom_id` は推測できない 64bit nonce (`qg:<nonce>:<action>`) とし、Bot が投稿したチャンネル ID 以外の interaction は無視します。決着時は `PATCH /channels/{channel_id}/messages/{message_id}` で結果を追記し、`components: []` を明示してボタンを消します。
- **interaction の応答:** ボタン押下は `POST /interactions/{id}/{token}/callback` (Bot 認証ヘッダなし) に `type: 6` (DEFERRED_UPDATE_MESSAGE) を返し、結果の編集はメッセージ編集で行います。質問ボタンは `type: 9` (MODAL) を返します。モーダル送信 (`type: 5`, `data.custom_id`, `data.components[].components[].value`) は回答を取り出して承認フローへ渡し、`type: 4` ephemeral で受領を返します。`channel_id` が投稿先と違う interaction は処理しません。
- **承認種別:** 接続先申請は承認 (今回のみ / このセッション / 以後確認しない) / 拒否 / 質問、ヘッダ緩和は承認 (今回のみ / このセッション) / 拒否 / 質問に対応し、質問はモーダルで受けます。パッケージ一括取得は承認 (今回のみ / このセッション) / 拒否、バッチのメタデータ参照は承認 (このセッション) / 拒否、Docker イメージ取得・クリップボードは承認 / 拒否、PR 作成は承認 / 拒否 / 質問に対応します。承認スコープはコンソールと同じ選択肢で、`custom_id` の action (`a`: 今回のみ、`s`: このセッション、`w`: 以後確認しない、`d`: 拒否、`q`: 質問) から判定します。バッチは合流で表示内容が変わるたびに `BatchRevision` と nonce を更新し、古い版の承認を拒否します。
- **コンソールとの並立と後着無効:** Discord からの判断は `console.Server.ApplyDecision` を通して既存の `access.Manager` の `claim`/settle と各承認キューへ渡します。コンソールと Discord のどちらが先でも、決着済みの申請に対する後着は `applied=false` となり、Discord には「既に処理済み」の ephemeral 応答を返します。決着時は nonce を無効化してから結果を編集するため、編集前に押された旧ボタンも二重決着しません。
- **秘密の隔離:** Bot トークンは `bot_token_env` / `bot_token_file` / `bot_token_command` でホスト側だけが取り出し、VM には渡しません。ログには接続先とチャンネル ID だけを出し、トークンを含みません。interaction callback の URL に含まれる interaction token も、エラー文字列から URL 層を剥がして出しません。
- **Gateway クライアント:** `internal/notify/gateway.go` と `internal/ws` の最小クライアント実装で、`GET /gateway/bot` の URL を `v=10&encoding=json` に正規化して接続します。Identify (`intents: 0`)、Heartbeat (op 1/11、未 ACK で切断)、Resume (op 6)、Reconnect (op 7)、Invalid Session (op 9)、READY の `resume_gateway_url` を使った再接続と指数バックオフを行います。WebSocket クライアントはフレームをマスクし、サーバーからのマスク付きフレームを拒否します。
- **opencode の入力通知と回答:** 質問 (`kind: question`) や Web 検索の許可・プロバイダー選択 (`kind: websearch.provider`) のフォームを Discord の「通知」カードとして投稿し、5 項目までの回答可能なフォームには「回答」ボタンを付けてモーダルで項目ごとに入力させます。選択肢付きの単一項目には文字列セレクトメニュー (type 3) も付け、セレクトメニューの `custom_id` の action は `v` とし、interaction の `values` で届く選択肢の位置 (0 始まり) を元の値へ戻します。セレクトメニューはラベル・説明を Discord の上限 (100 ルーン) に収め、複数選択は `max_values` で選べる数まで選べます。モーダルの入力は 1 項目 500 ルーン以内・5 項目まで、同時に回答待ちにできるフォームは 8 件までで、それを超えるフォームや外部確認項目を含むフォームは通知のみになります。検証済みの回答は `console.Msg` の `noticeanswer` で run へ返し、プラグインが `ctx.session.form.reply` を呼びます。回答待ちは host 窓口の `/agent/opencode/events/wait` への long-poll (25 秒ごとに pending を返して張り直す) で、画面側で先に回答・キャンセルされた場合は run が待ち手を起こします。host 側で項目数・文字数を切り詰め、表示時に制御文字・Bidi を無害化します。
- **入力の無害化と上限:** VM 由来の文字列 (理由・ドメイン・PR 本文・クリップボード・質問の回答) は embed へ載せる前に制御文字・Bidi を `\u` 表記に無害化します。embed は title 250 ルーン・description 3900 ルーン以内 (結果が切り詰められないよう本文側を先に収めます)、モーダル入力は 500 ルーン以内です。同時に追跡する承認状態は 128 件、投稿・編集の試行は 3 回、HTTP は 10 秒タイムアウト・応答 1 MiB 上限、429 は `retry_after` を最大 5 秒待って再試行します。Gateway の読み込み上限は 1 MiB です。

### noticord 実物との E2E と仕様差

本物の Discord には結合テストできないため、Discord 互換サービスの noticord をテスト用 DB・テスト用 Bot トークンで起動して通し検証する E2E を別枠で用意しています (`e2e/noticord_test.go`、build tag `e2e`、`scripts/e2e-noticord.sh`、手順は [development.md](development.md#e2e-noticord-実物との-discord-承認フロー))。

検証した noticord (`6c1539abaff914f7025033407c74d5b371786caa`) には、quagent の実装とは別に次の仕様差がありました。

- noticord のクライアント API (`POST /api/messages/{id}/interact`) は `MESSAGE_COMPONENT` (type 3) の interaction しか作れず、モーダル送信 (`MODAL_SUBMIT`, type 5) を送れません。PWA もモーダルを表示しません。
- このため E2E では noticord の一時コピーにテスト用の `type: 5` クライアント経路を足すパッチ (`e2e/noticord-modal-submit.patch`) を当てて実行します。quagent 側は Discord 公式仕様の type 5 のまま実装しており、noticord の癖に合わせた分岐はありません。noticord 側のクライアント API が type 5 に対応したらパッチは不要になります。

## 環境構築手順のコード化: レシピディレクトリによるベースイメージ管理

各 OS の環境構築手順は `internal/image/recipes/<名前>/` ディレクトリ配下に独立して定義されています（`recipe.json` にクラウドイメージの取得元 URL や検証情報、`user-data.yaml` にビルド用の cloud-init 設定を記述）。レシピを新規追加・修正する際の詳細な仕様や規約については、skill `recipe-authoring` を参照してください。

### ベースイメージと run の版数確認 (厳格な境界)

run と焼いた cloud-init イメージの境界は**厳格 (strict)** です。イメージの中身と run の期待が食い違ったまま起動すると、症状が分かりにくい失敗になるため、run は VM を作る前に版数を照合し、一致しなければ起動を拒否してイメージの更新を促します。

- **版数の置き場所:** イメージの付帯情報 `base-*.json` (`internal/image` の `imageMeta`、既存の `firmware` と同じ仕組み) に `version` を書きます。焼いた qcow2 の隣にあり、run が QEMU を起動する前にそのまま読めます。ゲスト内の識別ファイルはホストから読むためにマウントや qemu-nbd が要り、非 root の原則にも反するため採りません。cloud-init の seed は起動ごとに run が作るもので、焼いたイメージ側の識別子にはなりません。
- **run 側の期待値:** `internal/image` の定数 `ImageVersion` (現在 `1`) を、`cmd/quagent` の `expectedImageVersion` が参照します。`image.Build` は焼いたイメージの付帯情報に同じ `ImageVersion` を書きます。run は `image.Latest` の直後 (`checkImageVersion`) に照合し、不一致または版数が無い (古い) イメージを拒否します。エラーには `quagent image build <recipe> --refresh` で更新する旨を含めます。
- **版数を上げる手順:** イメージの同梱物や cloud-init 設定と run の期待が変わる破壊的な変更を入れたら、`internal/image.ImageVersion` を上げてコミットし、すべてのベースイメージを `quagent image build <recipe> --refresh` で焼き直します。古いイメージは版数が合わないため run が拒否します (run 側に別の定数はありません)。利用者には更新を促すエラーが出ます。
- **hub と run の境界との違い:** hub と run は寛容 (lenient) なままです。hub は古い run を拒否せず、登録プロトコルの版を確認した結果をセッション情報に残します。

## 今後の課題とアーキテクチャの展望

現状のアーキテクチャにおいて、さらなる堅牢化や運用の利便性向上のために検討されている主な課題です。

- **Egress 通信の統計・監査レポートの出力強化:** 許可済みドメイン宛ての通信量やプロトコル種別、ブロックされた通信イベント（DLP、DNS トンネリング、未許可接続）のサマリーをセッション終了時にレポートとして出力・永続化する機能。
- **外部 LLM API の利用量・課金クォータ管理:** 現在の LLM 認証プロキシは透過的な認証付与と安全なエンドポイント絞り込みに特化しており、トークン数や利用金額の制限機能は持ちません。エージェントの暴走による課金超過を防ぐための利用枠上限設定やレートリミット機能の追加が検討されています。
- **TLS 終端時の HTTP/1.1 自動フォールバック:** 決定論的 TLS 終端において、上流サーバーが HTTP/2 に対応していない場合は通信を中継できません。HTTP/1.1 への自動フォールバックを安全に実装し、中継可能な宛先の幅を広げる余地があります。
- **DNS over HTTPS (DoH) / TLS (DoT) 迂回の完全遮断:** 通常の 53 番ポートに対する DNS トンネリングは自前リゾルバで遮断していますが、許可済み Web サーバー上で動作する DoH/DoT エンドポイントを利用したトンネリングに対する監視・遮断機構の検討。
- **opencode 以外のエージェント向けツールフィルター:** 子プロセスにならない read / edit ツールのフィルターは opencode v2 を対象に設計しましたが、Claude Code / agy / Codex にも同等の保護を適用する必要があります。
