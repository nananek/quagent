package guestcli

import _ "embed"

// Skill は remote agent として VM を操作する外部エージェントに読ませるスキル文書。
// 実体は skill.md (外部エージェント側のスキルとしてそのまま登録できる)。
// 実行中の quagent バイナリに埋め込まれるので、CLI の実装とバージョンがずれない。
//
//go:embed skill.md
var Skill string
