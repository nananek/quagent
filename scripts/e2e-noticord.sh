#!/usr/bin/env bash
# quagent の Discord Bot 承認フローを、Discord 互換サービスの noticord 実物と
# rootless Docker 内で通し検証する E2E。通常の go test ./... には含めない。
#
# 使い方:
#   git clone https://github.com/nananek/noticord /path/to/noticord
#   NOTICORD_DIR=/path/to/noticord scripts/e2e-noticord.sh
#
# 環境変数:
#   NOTICORD_DIR  noticord のチェックアウト (必須)
#   GO_IMAGE      Go の Docker イメージ (既定: golang:latest)
#   DOCKER        Docker コマンド (既定: docker)
#
# パッチ e2e/noticord-modal-submit.patch は、noticord のクライアント API が
# まだ MODAL_SUBMIT (type 5) を送れない仕様差を、テスト用に補うためのもの。
# quagent 側は noticord の癖に合わせず、Discord API v10 の仕様どおりに動く。
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
noticord_dir="${NOTICORD_DIR:-}"
if [ -z "$noticord_dir" ]; then
  echo "usage: NOTICORD_DIR=/path/to/noticord $0" >&2
  exit 2
fi
if [ ! -f "$noticord_dir/go.mod" ]; then
  echo "NOTICORD_DIR が noticord のチェックアウトではない: $noticord_dir" >&2
  exit 2
fi
noticord_dir="$(cd "$noticord_dir" && pwd)"
patch="$root/e2e/noticord-modal-submit.patch"
docker_bin="${DOCKER:-docker}"
go_image="${GO_IMAGE:-golang:latest}"

# 動作確認した noticord の commit。ずれていてもパッチが当たれば実行する。
tested_commit="6c1539abaff914f7025033407c74d5b371786caa"
if git -C "$noticord_dir" rev-parse --git-dir >/dev/null 2>&1; then
  actual_commit="$(git -C "$noticord_dir" rev-parse HEAD 2>/dev/null || true)"
  if [ -n "$actual_commit" ] && [ "$actual_commit" != "$tested_commit" ]; then
    echo "note: noticord HEAD=$actual_commit (tested with $tested_commit)" >&2
  fi
fi

work="$(mktemp -d "${TMPDIR:-/tmp}/quagent-e2e-XXXXXX")"
trap 'rm -rf "$work"' EXIT
cp -a "$noticord_dir/." "$work/noticord/"
if ! git -C "$work/noticord" apply --whitespace=nowarn "$patch"; then
  echo "noticord にテスト用パッチを適用できない (noticord の変更に追随が必要): $patch" >&2
  exit 1
fi

docker_args=(
  --rm --network=host
  -v "$root:/work"
  -v "$work/noticord:/noticord"
  -w /work
  -e NOTICORD_BIN=/tmp/noticord-bin
)
if [ -n "${GOPROXY:-}" ]; then
  docker_args+=(-e "GOPROXY=$GOPROXY")
fi

"$docker_bin" run "${docker_args[@]}" "$go_image" sh -c '
  set -eu
  cd /noticord
  CGO_ENABLED=0 go build -o /tmp/noticord-bin ./cmd/admin
  cd /work
  go test -tags=e2e -count=1 -v ./e2e
'
