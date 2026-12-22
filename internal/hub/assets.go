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

// settingsTemplate はログイン済みの運用者に見せる設定画面。
var settingsTemplate = template.Must(template.ParseFS(assetsFS, "assets/settings.html"))

// sessionDetailTemplate はセッション詳細 (構造化された操作画面) のテンプレート。
var sessionDetailTemplate = template.Must(template.ParseFS(assetsFS, "assets/session_detail.html"))

// startupTemplate は起動ログの画面 (成功時はセッション操作画面へ移る)。
var startupTemplate = template.Must(template.ParseFS(assetsFS, "assets/startup.html"))

// imagesTemplate はベースイメージの管理画面。
var imagesTemplate = template.Must(template.ParseFS(assetsFS, "assets/images.html"))

// approvalsTemplate は全セッションの承認待ちを並べる画面。
var approvalsTemplate = template.Must(template.ParseFS(assetsFS, "assets/approvals.html"))

// resourcesTemplate はホストのリソース状況を表示する画面。
var resourcesTemplate = template.Must(template.ParseFS(assetsFS, "assets/resources.html"))
