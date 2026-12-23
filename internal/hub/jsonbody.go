package hub

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// decodeJSONBody は JSON のリクエスト本文を、サイズ上限・未知フィールド拒否・
// 末尾データ拒否つきで dst へ読み込む。エラー応答への変換は呼び出し側が行う。
func decodeJSONBody(w http.ResponseWriter, r *http.Request, limit int64, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("JSON 本文の後に余分なデータがある")
		}
		return err
	}
	return nil
}
