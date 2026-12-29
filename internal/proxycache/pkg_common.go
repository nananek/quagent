package proxycache

import (
	"net/http"

	"github.com/nananek/quagent/internal/guest"
)

// requestProxyBase はレスポンス内に埋め込むローカルプロキシのベース URL を返す。
// VM 直実行なら Host は 127.0.0.1:51337、Docker コンテナ内からは 10.0.2.2:51337 になる。
// Host が空のときは従来どおり guest.GuestProxyCacheAddr にフォールバックする。
func requestProxyBase(r *http.Request) string {
	host := r.Host
	if host == "" {
		host = guest.GuestProxyCacheAddr
	}
	return "http://" + host
}
