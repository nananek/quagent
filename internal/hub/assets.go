package hub

import (
	"embed"
	"html/template"
)

//go:embed assets
var assetsFS embed.FS

// indexTemplate はブラウザに返す HTML。セッション名と ID だけを差し込む。
var indexTemplate = template.Must(template.ParseFS(assetsFS, "assets/index.html"))

// sessionListTemplate はパスキーでログインした運用者に見せるセッション一覧。
var sessionListTemplate = template.Must(template.ParseFS(assetsFS, "assets/sessions.html"))

// loginTemplate は未ログインのブラウザに見せるログイン画面。
var loginTemplate = template.Must(template.ParseFS(assetsFS, "assets/login.html"))

// accountTemplate はログイン済みの運用者に見せるアカウント・パスキー設定画面。
var accountTemplate = template.Must(template.ParseFS(assetsFS, "assets/account.html"))

// sessionDetailTemplate はセッション詳細画面 (読み込み中・未存在・エラー表示を含む)。
var sessionDetailTemplate = template.Must(template.ParseFS(assetsFS, "assets/session_detail.html"))
