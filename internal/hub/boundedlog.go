package hub

// boundedLog は上限付きのログバッファ。上限を超えた分は捨てる。
type boundedLog struct {
	max       int
	buf       []byte
	truncated bool
}

// newBoundedLog は max バイトを上限とするログバッファを作る。
func newBoundedLog(max int) boundedLog {
	return boundedLog{max: max}
}

// Append は p を追記する。上限を超えた分は捨てて truncated を立てる。
// 追記できた場合 (room > 0) は true、すでに上限に達していた場合は false を返す。
func (l *boundedLog) Append(p []byte) bool {
	room := l.max - len(l.buf)
	if room <= 0 {
		l.truncated = true
		return false
	}
	n := min(len(p), room)
	l.buf = append(l.buf, p[:n]...)
	if n < len(p) {
		l.truncated = true
	}
	return true
}

// String は現在のログを文字列で返す。
func (l *boundedLog) String() string {
	return string(l.buf)
}

// Truncated は上限を超えて切り詰められたかを返す。
func (l *boundedLog) Truncated() bool {
	return l.truncated
}
