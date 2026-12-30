package main

import (
	"fmt"
	"strings"

	"github.com/nananek/quagent/internal/guest"
)

// guestRulesTemplate は使い捨て VM 上で動く各コーディングエージェントに共通で
// 遵守させる基本制約と行動規範。プロキシの中継アドレスは {{PROXY_CACHE_ADDR}}
// プレースホルダにしておき、guestRulesContent で実値へ展開する。
const guestRulesTemplate = `# quagent VM 実行環境の制約と運用ルール

本環境は、外向き通信をホスト側で厳格に遮断した使い捨て QEMU VM 上で動作しています。
エージェントは以下の原則を厳守して作業を行ってください。

## 1. 使い捨てVMと知識・成果物の永続化（メモリーへの依存禁止）
- **完全使い捨て環境**: セッション終了時に VM は破棄されます。成果物として残るのは「Git のプルリクエスト (PR) として提出したコミット」およびホストと同期される .tmp/ 配下のファイルのみです。
- **メモリー機能の利用禁止**: Claude Code の auto-memory (~/.claude.json や CLAUDE.md 内メモリー等) などのセッション記憶に知識を溜め込まないでください。VM 破棄時にすべて消失します。
- **プロジェクト知識の集約**: プロジェクトに必要な知識、ワークフロー、手順は、メモリーではなくリポジトリの skill (skills/<名前>/SKILL.md 等) やリポジトリ内のドキュメントとして作成し、コミット・PR化してください。
- **グローバル規範の提案**: プロジェクトを問わずユーザーが共通して要求する行動規範やコーディング規約は、グローバルスキル (ホスト側 ~/.config/quagent/skills) への追加をユーザーに提案してください。
- **スキルのスクリプト実行**: quagent 内では `~/.quagent/skills/` を見てください。スキル付属のスクリプトは `~/.quagent/skills/<スキル名>/scripts/...` を実行します。`~/.config/opencode/skills/` などはサンドボックスのシェルからは見えません。

## 2. コミットの署名（一時 SSH 鍵の必須利用）
- **署名の必須**: コミットは必ず ~/.ssh/quagent-mark の一時 SSH 署名鍵 (Git 設定で commit.gpgsign=true として構成済み) で署名してください。--no-gpg-sign などで署名を省略してはいけません。
- **ホスト側での再署名**: ホスト側の quagent は「この一時鍵で正しく署名されたコミット」のみを検証し、利用者の正規の鍵で再署名して origin の Git サーバー (GitHub / Gitea など) へ提出します。一時鍵で署名されていないコミットは PR 化されません。

## 3. 常に再現可能な検証手順（マシン固有事情の完全排除）
- **rootless Docker の原則利用**: 動作検証やビルド・テスト環境の構築には、原則として rootless Docker を使用してください。
- **マシン固有事情を作らない**: ゲスト OS に ad-hoc にパッケージを追加したり、手動でマシン固有の設定を行ったりして「この VM 上でしか動かない」状態を一切作らないでください。
- **再現性の担保**: CI や別の使い捨て VM、他の開発者の環境でも全く同じ手順で再現・実行できる検証手順 (Dockerfile、docker compose、スクリプトなど) を常に用いてください。

## 4. Docker イメージのキャッシュと利用方法
- **Docker Hub (docker.io)**: daemon.json の registry-mirrors により自動的にホスト側のローカルキャッシュ ({{PROXY_CACHE_ADDR}}) へ問い合わせます。通常通り docker pull <image> や docker run 等を実行してください（初回のみホスト側で取得承認を求められます）。
- **GitHub Container Registry (ghcr.io)**: docker pull {{PROXY_CACHE_ADDR}}/ghcr.io/<owner>/<repo>:<tag> のプレフィックス形式で指定することで、ホスト側のキャッシュプロキシ経由で取得できます。

## 5. 言語パッケージのキャッシュとバッチ集約承認 (Go, Cargo, npm, PyPI)
- 環境変数および設定ファイル (GOPROXY, config.toml, .npmrc, pip.conf) により、各パッケージマネージャーは自動的にローカルキャッシュ ({{PROXY_CACHE_ADDR}}) を参照します。
- **依存関係事前解決とバッチ集約承認**: 初回の未キャッシュ依存関係ダウンロード時は、プロキシが事前に依存関係ツリーを解決し、必要なパッケージ一覧をまとめて承認コンソールで一括確認を求められます。
- **キャッシュヒット**: 一度キャッシュされたパッケージは完全オフラインかつ承認不要で即座に高速返却されます。
- **コンテナ内でのキャッシュ利用**: VM 内で Docker コンテナを起動してパッケージダウンロードを伴うビルド・テストを行う場合は、コンテナからローカルプロキシを参照できるようエージェントが実行時引数として --net=host や環境変数（例: GOPROXY="http://{{PROXY_CACHE_ADDR}}/go,direct"、Makefile 実行時なら DOCKER_ARGS="--net=host -e GOPROXY=http://{{PROXY_CACHE_ADDR}}/go,direct"）を付与してください。リポジトリの Makefile や Dockerfile 等に 127.0.0.1 などの VM 固有設定をハードコードしてはなりません。

## 6. ドラフト PR の早期提出
- **早期のドラフト作成**: 変更が大きくコミット数が多くなる見込みで、レビューできる状態まで時間がかかる場合は、完成を待たずに最初のまとまったコミットで create_pull_request に draft=true を渡し、ドラフト PR を早めに提出してください。レビュアーが作業の進行と方針を早期に把握できます。
- **更新と完成**: 追加のコミットは同じブランチに積み、同じブランチで create_pull_request を呼び直して PR を更新します。レビュー可能な状態になったら draft=false でドラフトを解除してください。
- **小さな変更**: すぐに完成する小さな変更ではドラフトを作らず、通常の PR として提出してかまいません。

## 7. 環境・ルールの不備の積極的な報告
- **不備を黙って回避しない**: ベースイメージに必要なツールが入っていない（例: docker buildx が無い）、共通ルールや環境の記述と実態が食い違う、sandbox の制約で想定の手順が実行できない、といった環境・ルール側の不備に気づいたら、黙って回避・放置せず積極的に報告してください。
- **報告先と内容**: 作業の最終報告（および該当するなら PR 本文）で「環境・ルールの不備」と明記し、再現手順（実行したコマンド）・エラーメッセージ・回避策・あると助かる改善を添えてください。
- **作業は止めない**: 作業は止めず、回避できるなら回避して進めてかまいません（ただし第 3 節のマシン固有事情を作らない原則は守ってください）。
- **改善提案も同じ枠で**: システムプロンプトや共通ルール自体への改善提案も同じ枠で報告してかまいません。
`

// guestRulesContent は中継アドレスを実際の値に展開した共通ルール本文。
var guestRulesContent = strings.ReplaceAll(guestRulesTemplate, "{{PROXY_CACHE_ADDR}}", guest.GuestProxyCacheAddr)

// linkRulesScript は VM 内の ~/.quagent/rules.md を各エージェント
// (opencode, claude, agy, codex) のグローバル指示・ルール探索パスへシンボリックリンクするシェルスクリプト。
func linkRulesScript() string {
	return `mkdir -p ~/.config/opencode ~/.claude ~/.gemini/config/rules ~/.gemini/antigravity-cli/rules ~/.codex
ln -sfn ~/.quagent/rules.md ~/.config/opencode/AGENTS.md
ln -sfn ~/.quagent/rules.md ~/.claude/CLAUDE.md
ln -sfn ~/.quagent/rules.md ~/.gemini/config/GEMINI.md
ln -sfn ~/.quagent/rules.md ~/.gemini/antigravity-cli/GEMINI.md
ln -sfn ~/.quagent/rules.md ~/.gemini/config/rules/quagent.md
ln -sfn ~/.quagent/rules.md ~/.gemini/antigravity-cli/rules/quagent.md
ln -sfn ~/.quagent/rules.md ~/.codex/instructions.md
ln -sfn ~/.quagent/rules.md ~/.codex/CODEX.md`
}

// setupRules は VM 内の ~/.quagent/rules.md に共通ルールを書き込み、
// 各エージェントの探索パスへシンボリックリンクを展開する。
func setupRules(g vmGuest) error {
	if err := g.writeFile("~/.quagent/rules.md", []byte(guestRulesContent)); err != nil {
		return fmt.Errorf("共通ルールを VM へ配置できない: %w", err)
	}
	if outBytes, err := g.sh(linkRulesScript(), nil); err != nil {
		return fmt.Errorf("共通ルールのシンボリックリンク作成に失敗: %v: %s", err, outBytes)
	}
	logf("共通ルールを VM へ配置した")
	return nil
}
