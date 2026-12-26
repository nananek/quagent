package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nananek/quagent/internal/access"
	"github.com/nananek/quagent/internal/headerpolicy"
	"github.com/nananek/quagent/internal/netns"

	tea "github.com/charmbracelet/bubbletea"
)

type noApply struct{}

func (noApply) SetGrants([]netns.Grant) error                         { return nil }
func (noApply) SetRelaxations(map[string]headerpolicy.HostRule) error { return nil }

func TestSanitize(t *testing.T) {
	cases := map[string]string{
		"pip install":                 "pip install",
		"a\x1b[2J\x1b]52;c;aGk=\x07b": `a\u001b[2J\u001b]52;c;aGk=\u0007b`,
		"line1\nline2":                "line1\nline2",
		"\u202eevil":                  `\u202eevil`,
		"\u009b31m":                   `\u009b31m`,
		"日本語の理由":                      "日本語の理由",
		"bad\xffutf8":                 `bad\ufffdutf8`,
	}
	for in, want := range cases {
		if got := Sanitize(in); got != want {
			t.Errorf("Sanitize(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestNotifyCommandHelper は notify_command のテスト用に、自分自身へ渡された
// 引数をファイルへ 1 行ずつ追記して終了するサブプロセス。
func TestNotifyCommandHelper(t *testing.T) {
	if os.Getenv("QUAGENT_NOTIFY_HELPER") != "1" {
		return
	}
	out := os.Getenv("QUAGENT_NOTIFY_OUT")
	b, err := json.Marshal(os.Args[1:])
	if err != nil {
		os.Exit(2)
	}
	f, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		os.Exit(3)
	}
	_, werr := f.Write(append(b, '\n'))
	cerr := f.Close()
	if werr != nil || cerr != nil {
		os.Exit(4)
	}
	os.Exit(0)
}

func readNotifyCalls(t *testing.T, path string) [][]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var args []string
		if err := json.Unmarshal([]byte(line), &args); err != nil {
			t.Fatalf("通知ログの行が壊れている: %q: %v", line, err)
		}
		calls = append(calls, args)
	}
	return calls
}

func waitNotifyCalls(t *testing.T, path string, want int) [][]string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		calls := readNotifyCalls(t, path)
		if len(calls) >= want {
			return calls
		}
		if time.Now().After(deadline) {
			t.Fatalf("notify_command が %d 回実行されない (今 %d 回)", want, len(calls))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestServerNotifyCommand は新しい承認待ちでコマンドが引数配列のまま 1 回だけ
// 実行され、batch の合流 (同じ ID の再送) では増えず、決着後は次の申請で
// また実行されることを確かめる。
func TestServerNotifyCommand(t *testing.T) {
	out := filepath.Join(t.TempDir(), "notify.log")
	t.Setenv("QUAGENT_NOTIFY_HELPER", "1")
	t.Setenv("QUAGENT_NOTIFY_OUT", out)
	const helperFlag = "-test.run=^TestNotifyCommandHelper$"
	sock := filepath.Join(t.TempDir(), "console-notify.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.SetNotifyCommand([]string{os.Args[0], helperFlag, "arg with space", "a;b"})

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	if err := enc.Encode(Msg{Type: "ui"}); err != nil {
		t.Fatal(err)
	}

	type batchAnswer struct {
		kind access.Kind
		err  error
	}
	start := func(name string) chan batchAnswer {
		ch := make(chan batchAnswer, 1)
		go func() {
			kind, err := s.AskBatchDownload(BatchDownloadInfo{
				Ecosystem: "npm",
				Items:     []BatchItem{{Ecosystem: "npm", Name: name}},
			})
			ch <- batchAnswer{kind: kind, err: err}
		}()
		return ch
	}
	readBatch := func() Msg {
		for {
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			var msg Msg
			if err := dec.Decode(&msg); err != nil {
				t.Fatal(err)
			}
			if msg.Type == "batchrequest" {
				return msg
			}
		}
	}
	waitAnswer := func(ch chan batchAnswer, wantErr bool) {
		t.Helper()
		select {
		case ans := <-ch:
			if (ans.err != nil) != wantErr {
				t.Fatalf("batch の結果が違う: kind=%q err=%v", ans.kind, ans.err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("AskBatchDownload が返らない")
		}
	}

	first := start("pkg-a")
	req := readBatch()
	calls := waitNotifyCalls(t, out, 1)
	if len(calls) != 1 {
		t.Fatalf("通知回数 = %d, want 1: %v", len(calls), calls)
	}
	last := calls[0][len(calls[0])-2:]
	if len(calls[0]) != 3 || last[0] != "arg with space" || last[1] != "a;b" {
		t.Fatalf("引数配列のまま渡っていない: %v", calls[0])
	}

	// 合流 (同じ ID で再送) では通知が増えない。
	second := start("pkg-b")
	merged := readBatch()
	for merged.ID == req.ID && merged.BatchRevision <= req.BatchRevision {
		merged = readBatch()
	}
	if merged.ID != req.ID || len(merged.BatchItems) != 2 {
		t.Fatalf("合流していない: first=%+v merged=%+v", req, merged)
	}
	time.Sleep(300 * time.Millisecond)
	if got := readNotifyCalls(t, out); len(got) != 1 {
		t.Fatalf("batch の再送で通知が増えた: %v", got)
	}
	if err := enc.Encode(Msg{
		Type: "batchdecide", ID: merged.ID, Status: access.Approved,
		Kind: access.Once, BatchRevision: merged.BatchRevision,
	}); err != nil {
		t.Fatal(err)
	}
	waitAnswer(first, false)
	waitAnswer(second, false)

	// 決着後は次の承認待ちでまた 1 回鳴る。
	third := start("pkg-c")
	next := readBatch()
	calls = waitNotifyCalls(t, out, 2)
	if len(calls) != 2 {
		t.Fatalf("決着後の通知回数 = %d, want 2", len(calls))
	}
	if err := enc.Encode(Msg{
		Type: "batchdecide", ID: next.ID, Status: access.Denied,
		Kind: access.Once, BatchRevision: next.BatchRevision,
	}); err != nil {
		t.Fatal(err)
	}
	waitAnswer(third, true)
}

// TestServerNotifyCommandUnset は notify_command が未設定なら何も実行しないことを確かめる。
func TestServerNotifyCommandUnset(t *testing.T) {
	out := filepath.Join(t.TempDir(), "notify-unset.log")
	t.Setenv("QUAGENT_NOTIFY_HELPER", "1")
	t.Setenv("QUAGENT_NOTIFY_OUT", out)
	sock := filepath.Join(t.TempDir(), "console-notify-unset.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.Clipboard = func([]byte) error { return nil }

	s.onClipboard(Msg{Data: []byte("copy")})
	if s.clip.pending == nil {
		t.Fatal("クリップボードの承認待ちが作られていない")
	}
	s.clipDecide(s.clip.pending.id, true)
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("未設定なのに通知コマンドが実行された (stat err=%v)", err)
	}
}

// AskPR は承認コンソールの y/n で決着し、承認なら nil、拒否ならエラーを返す。
func TestAskPR(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	if err := enc.Encode(Msg{Type: "ui"}); err != nil {
		t.Fatal(err)
	}

	// ID は単調に増える。UI の接続と申請の送信が競合すると同じ申請が二度
	// 届くことがある (実 UI も onMsg で重複を捨てる) ので、処理済みの ID は読み飛ばす。
	lastID := 0
	ask := func(info PRInfo) (chan error, Msg) {
		errCh := make(chan error, 1)
		go func() { errCh <- s.AskPR(info) }()
		for {
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			var msg Msg
			if err := dec.Decode(&msg); err != nil {
				t.Fatal(err)
			}
			if msg.Type == "prrequest" && msg.ID > lastID {
				lastID = msg.ID
				return errCh, msg
			}
		}
	}
	wait := func(errCh chan error) error {
		select {
		case err := <-errCh:
			return err
		case <-time.After(3 * time.Second):
			t.Fatal("AskPR が返らない")
			return nil
		}
	}

	errCh, req := ask(PRInfo{Repo: "api", Branch: "feature", Base: "main", Title: "t", Body: "b"})
	if req.Repo != "api" || req.Branch != "feature" || req.Base != "main" || req.Title != "t" {
		t.Fatalf("承認に渡す内容が違う: %+v", req)
	}
	if err := enc.Encode(Msg{Type: "prdecide", ID: req.ID, Status: access.Approved}); err != nil {
		t.Fatal(err)
	}
	if err := wait(errCh); err != nil {
		t.Fatalf("承認したのに %v", err)
	}

	// 拒否はエラーになり、push はされない
	errCh, req = ask(PRInfo{Branch: "feature", Base: "main", Title: "t"})
	if err := enc.Encode(Msg{Type: "prdecide", ID: req.ID, Status: access.Denied}); err != nil {
		t.Fatal(err)
	}
	if err := wait(errCh); err == nil {
		t.Fatal("拒否したのに nil が返った")
	}

	// 質問は PR を作らず質問文つきで返り、答えを添えて何度でも再申請できる。
	for _, q := range []string{"タイトルを変えて", "本文に理由を足して"} {
		errCh, req = ask(PRInfo{Branch: "feature", Base: "main", Title: "t", Note: "回答"})
		if req.Note != "回答" {
			t.Fatalf("承認に備考が渡っていない: %+v", req)
		}
		if err := enc.Encode(Msg{Type: "prdecide", ID: req.ID, Status: access.Question, Question: q}); err != nil {
			t.Fatal(err)
		}
		err := wait(errCh)
		var qe *PRQuestionError
		if !errors.As(err, &qe) || qe.Question != q {
			t.Fatalf("質問の決着 = %v, want %q", err, q)
		}
	}
	errCh, req = ask(PRInfo{Branch: "feature", Base: "main", Title: "t", Note: "直しました"})
	if err := enc.Encode(Msg{Type: "prdecide", ID: req.ID, Status: access.Approved}); err != nil {
		t.Fatal(err)
	}
	if err := wait(errCh); err != nil {
		t.Fatalf("再申請を承認したのに %v", err)
	}
}

func TestAskDockerDownload(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	if err := enc.Encode(Msg{Type: "ui"}); err != nil {
		t.Fatal(err)
	}

	var lastID int
	ask := func(info DockerImageInfo) (chan error, Msg) {
		errCh := make(chan error, 1)
		go func() { errCh <- s.AskDockerDownload(info) }()
		for {
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			var msg Msg
			if err := dec.Decode(&msg); err != nil {
				t.Fatal(err)
			}
			if msg.Type == "dockerrequest" && msg.ID > lastID {
				lastID = msg.ID
				return errCh, msg
			}
		}
	}
	wait := func(errCh chan error) error {
		select {
		case err := <-errCh:
			return err
		case <-time.After(3 * time.Second):
			t.Fatal("AskDockerDownload が返らない")
			return nil
		}
	}

	// 承認されるケース
	errCh, req := ask(DockerImageInfo{Registry: "docker.io", Repository: "library/golang", Reference: "1.24"})
	if req.DockerRegistry != "docker.io" || req.DockerRepository != "library/golang" || req.DockerReference != "1.24" {
		t.Fatalf("承認に渡す内容が違う: %+v", req)
	}
	if err := enc.Encode(Msg{Type: "dockerdecide", ID: req.ID, Status: access.Approved}); err != nil {
		t.Fatal(err)
	}
	if err := wait(errCh); err != nil {
		t.Fatalf("承認したのに %v", err)
	}

	// 拒否されるケース
	errCh, req = ask(DockerImageInfo{Registry: "ghcr.io", Repository: "astral-sh/uv", Reference: "latest"})
	if err := enc.Encode(Msg{Type: "dockerdecide", ID: req.ID, Status: access.Denied}); err != nil {
		t.Fatal(err)
	}
	if err := wait(errCh); err == nil {
		t.Fatal("拒否したのに nil が返った")
	}
}

func TestAskBatchDownload(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console-batch.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	if err := enc.Encode(Msg{Type: "ui"}); err != nil {
		t.Fatal(err)
	}

	type batchAnswer struct {
		kind access.Kind
		err  error
	}
	var lastID int
	ask := func(info BatchDownloadInfo) (chan batchAnswer, Msg) {
		resCh := make(chan batchAnswer, 1)
		go func() {
			kind, err := s.AskBatchDownload(info)
			resCh <- batchAnswer{kind: kind, err: err}
		}()
		for {
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			var msg Msg
			if err := dec.Decode(&msg); err != nil {
				t.Fatal(err)
			}
			if msg.Type == "batchrequest" && msg.ID > lastID {
				lastID = msg.ID
				return resCh, msg
			}
		}
	}

	// 1. 承認 (access.Approved)
	resCh, req := ask(BatchDownloadInfo{
		Ecosystem: "cargo",
		Items:     []BatchItem{{Ecosystem: "cargo", Name: "serde", Version: "1.0.197"}},
	})
	if req.BatchEcosystem != "cargo" || len(req.BatchItems) != 1 || req.BatchItems[0].Name != "serde" {
		t.Fatalf("バッチリクエスト内容が違う: %+v", req)
	}
	if err := enc.Encode(Msg{Type: "batchdecide", ID: req.ID, Status: access.Approved, Kind: access.Once, BatchRevision: req.BatchRevision}); err != nil {
		t.Fatal(err)
	}
	if ans := <-resCh; ans.err != nil || ans.kind != access.Once {
		t.Fatalf("承認期待だが got kind=%q err=%v", ans.kind, ans.err)
	}

	// 2. 拒否 (access.Denied)
	resCh, req = ask(BatchDownloadInfo{
		Ecosystem: "pypi",
		Items:     []BatchItem{{Ecosystem: "pypi", Name: "malicious-pkg", Version: "0.1.0"}},
	})
	if err := enc.Encode(Msg{Type: "batchdecide", ID: req.ID, Status: access.Denied, BatchRevision: req.BatchRevision}); err != nil {
		t.Fatal(err)
	}
	if ans := <-resCh; ans.err == nil {
		t.Fatal("拒否したのに nil が返った")
	}
}

// TestAskBatchDownloadMergesAndSessions は、未決のダイアログに後続の取得が
// 合流して 1 枚にまとまることと、session 承認が呼び出し側へ伝わることを確かめる。
func TestAskBatchDownloadMergesAndSessions(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console-batch-merge.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	if err := enc.Encode(Msg{Type: "ui"}); err != nil {
		t.Fatal(err)
	}

	type batchAnswer struct {
		kind access.Kind
		err  error
	}
	fast := func(ecosystem, name string) chan batchAnswer {
		resCh := make(chan batchAnswer, 1)
		go func() {
			kind, err := s.AskBatchDownload(BatchDownloadInfo{
				Ecosystem: ecosystem,
				Items:     []BatchItem{{Ecosystem: ecosystem, Name: name}},
			})
			resCh <- batchAnswer{kind: kind, err: err}
		}()
		return resCh
	}
	readRequest := func() Msg {
		for {
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			var msg Msg
			if err := dec.Decode(&msg); err != nil {
				t.Fatal(err)
			}
			if msg.Type == "batchrequest" {
				return msg
			}
		}
	}

	// 1 つ目 (cargo) が未決のまま、2 つ目 (npm) を送る。
	first := fast("cargo", "serde")
	req := readRequest()
	if req.Type != "batchrequest" || req.BatchEcosystem != "cargo" {
		t.Fatalf("1 枚目の内容が違う: %+v", req)
	}
	second := fast("npm", "express")
	merged := readRequest()
	for merged.ID == req.ID && merged.BatchRevision <= req.BatchRevision {
		merged = readRequest()
	}
	if merged.ID != req.ID {
		t.Fatalf("合流したら同じ ID のはず: first=%d merged=%d", req.ID, merged.ID)
	}
	if merged.BatchEcosystem != "cargo, npm" {
		t.Fatalf("エコシステムがまとまっていない: %+v", merged.BatchEcosystem)
	}
	if len(merged.BatchItems) != 2 {
		t.Fatalf("項目が合流していない: %+v", merged.BatchItems)
	}

	// 1 回の判断で両方の待ち手が返る。session はまとめて許可として伝わる。
	if err := enc.Encode(Msg{Type: "batchdecide", ID: req.ID, Status: access.Approved, Kind: access.Session, BatchRevision: merged.BatchRevision}); err != nil {
		t.Fatal(err)
	}
	for _, resCh := range []chan batchAnswer{first, second} {
		if ans := <-resCh; ans.err != nil || ans.kind != access.Session {
			t.Fatalf("session 承認が伝わっていない: kind=%q err=%v", ans.kind, ans.err)
		}
	}

	// 決着後は新しいダイアログになり、ID が進む。
	third := fast("go", "example.com/pkg")
	next := readRequest()
	if next.ID <= req.ID {
		t.Fatalf("決着後の ID が進んでいない: %d", next.ID)
	}
	if err := enc.Encode(Msg{Type: "batchdecide", ID: next.ID, Status: access.Denied, BatchRevision: next.BatchRevision}); err != nil {
		t.Fatal(err)
	}
	if ans := <-third; ans.err == nil {
		t.Fatal("拒否したのに nil が返った")
	}
}

func TestClipboardPreview(t *testing.T) {
	// 1. 通常テキスト
	if got := preview([]byte("hello world")); got != "hello world" {
		t.Errorf("preview(hello) = %q, want 'hello world'", got)
	}

	// 2. 非UTF-8
	invalidUTF8 := []byte{0xff, 0xfe, 0xfd}
	if got := preview(invalidUTF8); got != "(テキストではないデータ 3 バイト)" {
		t.Errorf("preview(invalid) = %q", got)
	}

	// 3. 400文字超え
	longText := make([]rune, 500)
	for i := range longText {
		longText[i] = 'a'
	}
	got := preview([]byte(string(longText)))
	if len([]rune(got)) != 401 || got[len(got)-3:] != "…" { // 400 runes + "…" (1 rune)
		t.Errorf("preview(500 runes) length = %d runes, want 401 runes ending with …", len([]rune(got)))
	}
}

func TestCommandClipboard(t *testing.T) {
	// cat コマンドは入力をそのまま受け取って正常終了する
	sink := CommandClipboard([]string{"cat"})
	if err := sink([]byte("clipboard data")); err != nil {
		t.Fatalf("CommandClipboard cat failed: %v", err)
	}

	// 存在しないコマンドはエラー
	sinkFail := CommandClipboard([]string{"/nonexistent/command/quagent"})
	if err := sinkFail([]byte("test")); err == nil {
		t.Fatal("expected error for nonexistent command")
	}
}

func TestOSC52Clipboard(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "tty.txt")
	if err := os.WriteFile(tmp, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sink := OSC52Clipboard(tmp)
	if err := sink([]byte("hello")); err != nil {
		t.Fatalf("OSC52Clipboard failed: %v", err)
	}
}

func TestServerClipboardHandling(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console-clip.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	var copiedData []byte
	s.Clipboard = func(b []byte) error {
		copiedData = b
		return nil
	}

	// 1. 警告ログ (Text != "")
	s.onClipboard(Msg{Text: "read request blocked"})

	// 2. 大きすぎるデータ (>64KiB)
	tooBig := make([]byte, 65<<10)
	s.onClipboard(Msg{Data: tooBig})
	if s.clip.pending != nil {
		t.Fatal("pending should be nil for too big clipboard data")
	}

	// 3. 正常な書き込み要求
	s.onClipboard(Msg{Data: []byte("test copy")})
	if s.clip.pending == nil {
		t.Fatal("expected pending clip request")
	}
	clipID := s.clip.pending.id

	// 4. すぐ次の要求が来た場合 (dropped)
	s.onClipboard(Msg{Data: []byte("dropped copy")})
	if s.clip.dropped != 1 {
		t.Errorf("expected dropped count 1, got %d", s.clip.dropped)
	}

	// 5. 承認
	s.clipDecide(clipID, true)
	if string(copiedData) != "test copy" {
		t.Errorf("copiedData = %q, want 'test copy'", string(copiedData))
	}
	if s.clip.pending != nil {
		t.Fatal("pending should be nil after settle")
	}

	// 6. 再度要求して拒否
	s.clip.last = time.Time{} // interval をリセット
	s.onClipboard(Msg{Data: []byte("reject copy")})
	if s.clip.pending == nil {
		t.Fatal("expected pending clip request")
	}
	clipID2 := s.clip.pending.id
	s.clipDecide(clipID2, false)
	if s.clip.pending != nil {
		t.Fatal("pending should be nil after settle")
	}
}

func TestServerBacklog(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console-backlog.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	// クライアント未接続時の Log
	s.Log("initial test log")
	s.mu.Lock()
	backlogCount := len(s.backlog)
	s.mu.Unlock()
	if backlogCount != 1 {
		t.Errorf("expected backlog count 1, got %d", backlogCount)
	}
}

func TestConsoleClient(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console-client.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	enc := json.NewEncoder(c)
	dec := json.NewDecoder(c)

	if err := enc.Encode(Msg{Type: "ui"}); err != nil {
		t.Fatal(err)
	}

	// サーバーからログを送信すると受信できること
	s.Log("test message")
	var msg Msg
	if err := dec.Decode(&msg); err != nil {
		t.Fatal(err)
	}
	if msg.Type != "log" || !strings.HasSuffix(msg.Text, "test message") {
		t.Fatalf("unexpected received msg: %+v", msg)
	}
}

// TestServerHubReissue は hubreissue 要求で hubreissued が返ることを確かめる。
func TestServerHubReissue(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console-hub.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	// hub に登録していないときはエラーを返す。
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	if err := enc.Encode(Msg{Type: "ui"}); err != nil {
		t.Fatal(err)
	}
	if err := enc.Encode(Msg{Type: "hubreissue"}); err != nil {
		t.Fatal(err)
	}
	if got := waitForType(t, dec, "hubreissued"); got.Error == "" {
		t.Fatalf("hub 未登録なのにエラーが無い: %+v", got)
	}

	// 登録済みなら再発行した URL を返す。URL はログに残さない (ログは hub 経由で
	// ブラウザにも届くため)。
	s.SetHubReissue(func() (string, error) { return "http://host:8787/s/newsecret", nil })
	if err := enc.Encode(Msg{Type: "hubreissue"}); err != nil {
		t.Fatal(err)
	}
	var got Msg
	leaked := false
	for i := 0; i < 20; i++ {
		var m Msg
		if err := dec.Decode(&m); err != nil {
			t.Fatal(err)
		}
		if m.Type == "log" && strings.Contains(m.Text, "newsecret") {
			leaked = true
		}
		if m.Type == "hubreissued" {
			got = m
			break
		}
	}
	if got.URL != "http://host:8787/s/newsecret" {
		t.Fatalf("hubreissued = %+v", got)
	}
	if leaked {
		t.Error("再発行 URL がログに残っている")
	}
}

// waitForType は dec から msgType のメッセージが届くまで読み飛ばす。
func waitForType(t *testing.T, dec *json.Decoder, msgType string) Msg {
	t.Helper()
	for i := 0; i < 20; i++ {
		var got Msg
		if err := dec.Decode(&got); err != nil {
			t.Fatal(err)
		}
		if got.Type == msgType {
			return got
		}
	}
	t.Fatalf("%s が届かない", msgType)
	return Msg{}
}

func TestClipboardSinkFailure(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console-clip-fail.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	// sink が失敗する場合
	s.Clipboard = func([]byte) error {
		return fmt.Errorf("copy failed")
	}

	s.onClipboard(Msg{Data: []byte("fail test")})
	if s.clip.pending == nil {
		t.Fatal("expected pending clip request")
	}
	clipID := s.clip.pending.id
	s.clipDecide(clipID, true)

	if s.clip.pending != nil {
		t.Fatal("pending should be nil after settle")
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := truncateRunes("short", 10); got != "short" {
		t.Errorf("truncateRunes(short) = %q, want short", got)
	}
	if got := truncateRunes("1234567890", 5); got != "12345…" {
		t.Errorf("truncateRunes(1234567890, 5) = %q, want 12345…", got)
	}
}

func TestTUIModelDecisions(t *testing.T) {
	m := newModel("test.sock")

	// 1. 空のキューでの終了確認
	newM, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	m = newM.(model)
	if !m.quiting {
		t.Fatalf("expected quiting=true")
	}
	// y で終了
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	select {
	case out := <-m.outChan:
		if out.Type != "quit" {
			t.Errorf("expected quit Msg, got %+v", out)
		}
	default:
		t.Fatal("expected quit Msg on outChan")
	}

	// 2. clip 要求
	m.quiting = false
	newM, _ = m.Update(socketMsg(Msg{Type: "clip", ID: 1, Text: "clip test"}))
	m = newM.(model)
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "clipdecide" || out.Status != access.Approved {
			t.Errorf("expected approved clipdecide, got %+v", out)
		}
	default:
		t.Fatal("expected clipdecide on outChan")
	}
	// clip の決着
	newM, _ = m.Update(socketMsg(Msg{Type: "clipsettled", ID: 1, Status: access.Approved}))
	m = newM.(model)

	// 3. prrequest 要求
	newM, _ = m.Update(socketMsg(Msg{Type: "prrequest", ID: 2, Title: "PR Title"}))
	m = newM.(model)
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "prdecide" || out.Status != access.Denied {
			t.Errorf("expected denied prdecide, got %+v", out)
		}
	default:
		t.Fatal("expected prdecide on outChan")
	}
	// prrequest の決着
	newM, _ = m.Update(socketMsg(Msg{Type: "prsettled", ID: 2, Status: access.Denied}))
	m = newM.(model)

	// prrequest の質問 (q で入力して prdecide question を送る)
	newM, _ = m.Update(socketMsg(Msg{Type: "prrequest", ID: 20, Title: "PR Question"}))
	m = newM.(model)
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	m = newM.(model)
	if !m.asking {
		t.Fatal("expected asking for prrequest question")
	}
	for _, r := range "根拠は?" {
		newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = newM.(model)
	}
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "prdecide" || out.ID != 20 || out.Status != access.Question || out.Question != "根拠は?" {
			t.Errorf("expected question prdecide, got %+v", out)
		}
	default:
		t.Fatal("expected question prdecide on outChan")
	}
	newM, _ = m.Update(socketMsg(Msg{Type: "prsettled", ID: 20, Status: access.Question, Question: "根拠は?"}))
	m = newM.(model)
	if len(m.history) == 0 || !strings.Contains(m.history[0].Result, "質問") {
		t.Errorf("履歴に質問の決着が残っていない: %+v", m.history)
	}

	// 3.5 dockerrequest 要求
	newM, _ = m.Update(socketMsg(Msg{Type: "dockerrequest", ID: 3, DockerRegistry: "docker.io", DockerRepository: "library/golang", DockerReference: "1.24"}))
	m = newM.(model)
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "dockerdecide" || out.Status != access.Approved {
			t.Errorf("expected approved dockerdecide, got %+v", out)
		}
	default:
		t.Fatal("expected dockerdecide on outChan")
	}
	// dockerrequest の決着
	newM, _ = m.Update(socketMsg(Msg{Type: "dockersettled", ID: 3, Status: access.Approved}))
	m = newM.(model)

	// 3.6 batchrequest 要求 (y/1 で Approved, n/d で Denied)
	newM, _ = m.Update(socketMsg(Msg{
		Type:           "batchrequest",
		ID:             4,
		BatchEcosystem: "cargo",
		BatchRevision:  1,
		BatchItems:     []BatchItem{{Ecosystem: "cargo", Name: "serde", Version: "1.0.197"}},
	}))
	m = newM.(model)
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "batchdecide" || out.Status != access.Approved || out.Kind != access.Once {
			t.Errorf("expected Approved batchdecide with key '1', got %+v", out)
		}
	default:
		t.Fatal("expected batchdecide on outChan")
	}
	newM, _ = m.Update(socketMsg(Msg{Type: "batchsettled", ID: 4, Status: access.Approved, Kind: access.Once}))
	m = newM.(model)

	// 3.7 batchrequest に s で「この run 中まとめて許可」
	newM, _ = m.Update(socketMsg(Msg{
		Type:           "batchrequest",
		ID:             5,
		BatchEcosystem: "go",
		BatchRevision:  1,
		BatchItems:     []BatchItem{{Ecosystem: "go", Name: "example.com/a"}},
	}))
	m = newM.(model)
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "batchdecide" || out.Status != access.Approved || out.Kind != access.Session {
			t.Errorf("expected Session batchdecide with key 's', got %+v", out)
		}
	default:
		t.Fatal("expected batchdecide on outChan")
	}
	newM, _ = m.Update(socketMsg(Msg{Type: "batchsettled", ID: 5, Status: access.Approved, Kind: access.Session}))
	m = newM.(model)

	// 4. request 申請と決定 (1, 2, 3, d, q)

	newM, _ = m.Update(socketMsg(Msg{Type: "request", ID: 3, Domains: []string{"example.com"}}))
	m = newM.(model)

	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "decide" || out.Kind != access.Once {
			t.Errorf("expected decide Once, got %+v", out)
		}
	default:
		t.Fatal("expected decide on outChan")
	}
	// request 3 の決着
	newM, _ = m.Update(socketMsg(Msg{Type: "settled", ID: 3, Status: access.Approved, Kind: access.Once}))
	m = newM.(model)

	// 質問
	newM, _ = m.Update(socketMsg(Msg{Type: "request", ID: 4, Domains: []string{"example.com"}}))
	m = newM.(model)
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	m = newM.(model)
	if !m.asking {
		t.Fatal("expected asking=true")
	}
	// 文字列入力
	for _, r := range "何に使うの?" {
		newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = newM.(model)
	}
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "decide" || out.Status != access.Question || out.Question != "何に使うの?" {
			t.Errorf("expected question decision, got %+v", out)
		}
	default:
		t.Fatal("expected question on outChan")
	}
}

func TestTUIModelOnMsg(t *testing.T) {
	m := newModel("test.sock")

	// 1. log メッセージ
	newM, _ := m.Update(socketMsg(Msg{Type: "log", Text: "some log"}))
	m = newM.(model)
	if len(m.logs) != 1 {
		t.Fatalf("expected 1 log, got %d", len(m.logs))
	}

	// 2. request 追加
	newM, _ = m.Update(socketMsg(Msg{Type: "request", ID: 10, Domains: []string{"test.com"}, Reason: "fetch"}))
	m = newM.(model)
	if len(m.pending) != 1 {
		t.Fatalf("expected 1 pending item, got %d", len(m.pending))
	}

	// 重複追加は無視される
	newM, _ = m.Update(socketMsg(Msg{Type: "request", ID: 10}))
	m = newM.(model)
	if len(m.pending) != 1 {
		t.Fatalf("expected duplicate to be ignored, got %d", len(m.pending))
	}

	// 3. settled でキューから削除され履歴に追加される
	newM, _ = m.Update(socketMsg(Msg{Type: "settled", ID: 10, Status: access.Approved}))
	m = newM.(model)
	if len(m.pending) != 0 {
		t.Fatalf("expected pending to be empty after settled, got %d", len(m.pending))
	}
	if len(m.history) != 1 {
		t.Fatalf("expected 1 history item, got %d", len(m.history))
	}
}

// TestTUIModelHubReissue は r キーで再発行要求を送り、結果を URL モーダルに出すことを
// 確かめる。
func TestTUIModelHubReissue(t *testing.T) {
	m := newModel("test.sock")
	newM, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = newM.(model)

	// r キーで再発行要求が送られる。
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	m = newM.(model)
	select {
	case msg := <-m.outChan:
		if msg.Type != "hubreissue" {
			t.Fatalf("送ったメッセージ: %+v", msg)
		}
	default:
		t.Fatal("r キーで再発行要求が送られていない")
	}

	// hubreissued で URL モーダルが開く。
	newM, _ = m.Update(socketMsg(Msg{Type: "hubreissued", URL: "http://h:1/s/abc"}))
	m = newM.(model)
	if !m.showHubURL || m.hubURL != "http://h:1/s/abc" {
		t.Fatalf("showHubURL=%v hubURL=%q", m.showHubURL, m.hubURL)
	}
	if view := m.View(); !strings.Contains(view, "http://h:1/s/abc") {
		t.Errorf("URL モーダルに URL が出ていない: %q", view)
	}

	// 任意のキーで閉じる。
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	m = newM.(model)
	if m.showHubURL {
		t.Error("キーで URL モーダルが閉じない")
	}

	// エラーはログに出し、モーダルは開かない。
	newM, _ = m.Update(socketMsg(Msg{Type: "hubreissued", Error: "hub に登録されていない"}))
	m = newM.(model)
	if m.showHubURL {
		t.Error("エラーで URL モーダルが開いた")
	}
}

func TestServerTriggerQuit(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console-quit.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	s.TriggerQuit()
	select {
	case <-s.Quit:
		// OK
	default:
		t.Fatal("expected s.Quit channel to be closed by TriggerQuit")
	}

	// 2 回呼んでも panic しない
	s.TriggerQuit()
}

func TestRelaxationConsoleIntegration(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console-relax.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	if err := enc.Encode(Msg{Type: "ui"}); err != nil {
		t.Fatal(err)
	}

	// 申請を提出
	relReq, err := m.SubmitRelaxation(access.Relaxation{
		Host:      "api.github.com",
		Headers:   []string{"Authorization"},
		Methods:   []string{"POST"},
		AllowBody: true,
	}, "Testing relaxation in console")
	if err != nil {
		t.Fatal(err)
	}

	// UI に relaxrequest が届くのを待つ。Decode のタイムアウト後に
	// 同じ Decoder を続けて使うと壊れるので、期限は 1 回だけ設定する。
	var reqMsg Msg
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		var msg Msg
		if err := dec.Decode(&msg); err != nil {
			break
		}
		if msg.Type == "relaxrequest" && msg.ID == relReq.ID {
			reqMsg = msg
			break
		}
	}
	if reqMsg.ID != relReq.ID || reqMsg.RelaxHost != "api.github.com" {
		t.Fatalf("expected relaxrequest for api.github.com, got: %+v", reqMsg)
	}

	// UI から relaxdecide (Approved, Once) を返す
	if err := enc.Encode(Msg{Type: "relaxdecide", ID: reqMsg.ID, Status: access.Approved, Kind: access.Once}); err != nil {
		t.Fatal(err)
	}

	// UI に relaxsettled が届くのを待つ。
	var settledMsg Msg
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		var msg Msg
		if err := dec.Decode(&msg); err != nil {
			break
		}
		if msg.Type == "relaxsettled" && msg.ID == relReq.ID {
			settledMsg = msg
			break
		}
	}
	if settledMsg.ID != relReq.ID || settledMsg.Status != access.Approved {
		t.Fatalf("expected relaxsettled approved, got: %+v", settledMsg)
	}
}

// TestConcurrentDecideIsIdempotent は TUI と hub (ctl も同じ) が同じ申請に
// 同時に判断を送っても、決着が 1 回だけで壊れないことを確かめる。
func TestConcurrentDecideIsIdempotent(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	req, err := m.Submit([]string{"pypi.org"}, "concurrent decide")
	if err != nil {
		t.Fatal(err)
	}

	u1, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer u1.Close()
	u2, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer u2.Close()
	for _, c := range []net.Conn{u1, u2} {
		if err := json.NewEncoder(c).Encode(Msg{Type: "ui"}); err != nil {
			t.Fatal(err)
		}
	}

	// 2 つの UI から別々の判断をほぼ同時に送る。
	errCh := make(chan error, 2)
	go func() {
		errCh <- json.NewEncoder(u1).Encode(Msg{Type: "decide", ID: req.ID, Status: access.Approved, Kind: access.Once})
	}()
	go func() {
		errCh <- json.NewEncoder(u2).Encode(Msg{Type: "decide", ID: req.ID, Status: access.Denied})
	}()
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	}

	res, err := m.Wait(context.Background(), req.ID, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// 先に決着した方だけが残る (決着が二度起きない)。
	if res.Status != access.Approved && res.Status != access.Denied {
		t.Fatalf("決着: %+v", res)
	}
	settled, ok := m.Settled(req.ID)
	if !ok || settled.Status != res.Status {
		t.Fatalf("決着後の結果が変わった: wait=%+v settled=%+v ok=%v", res, settled, ok)
	}
}

func TestTUIModelRelaxation(t *testing.T) {
	m := newModel("test.sock")

	// 1. relaxrequest の受信
	newM, _ := m.Update(socketMsg(Msg{
		Type:         "relaxrequest",
		ID:           42,
		RelaxHost:    "api.openai.com",
		RelaxHeaders: []string{"Authorization"},
		RelaxMethods: []string{"POST"},
		AllowBody:    true,
		Reason:       "call LLM",
		Deadline:     "12:00:00",
	}))
	m = newM.(model)
	if len(m.pending) != 1 {
		t.Fatalf("expected 1 in pending, got %d", len(m.pending))
	}

	// 2. "1" (今回のみ)
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "relaxdecide" || out.Status != access.Approved || out.Kind != access.Once {
			t.Errorf("expected relaxdecide Approved Once, got %+v", out)
		}
	default:
		t.Fatal("expected relaxdecide on outChan")
	}

	// 3. relaxsettled の受信
	newM, _ = m.Update(socketMsg(Msg{Type: "relaxsettled", ID: 42, Status: access.Approved, Kind: access.Once}))
	m = newM.(model)
	if len(m.pending) != 0 {
		t.Fatalf("expected empty pending after settled, got %d", len(m.pending))
	}
	if len(m.history) != 1 {
		t.Fatalf("expected 1 history item, got %d", len(m.history))
	}

	// 4. "2", "d", "q"
	newM, _ = m.Update(socketMsg(Msg{Type: "relaxrequest", ID: 43, RelaxHost: "api.slack.com"}))
	m = newM.(model)
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'2'}})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "relaxdecide" || out.Kind != access.Session || out.ID != 43 {
			t.Errorf("expected session relaxation, got %+v", out)
		}
	default:
		t.Fatal("expected session relaxation on outChan")
	}
	newM, _ = m.Update(socketMsg(Msg{Type: "relaxsettled", ID: 43, Status: access.Approved, Kind: access.Session}))
	m = newM.(model)

	newM, _ = m.Update(socketMsg(Msg{Type: "relaxrequest", ID: 44, RelaxHost: "api.slack.com"}))
	m = newM.(model)
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "relaxdecide" || out.Status != access.Denied || out.ID != 44 {
			t.Errorf("expected denied relaxation, got %+v", out)
		}
	default:
		t.Fatal("expected denied relaxation on outChan")
	}
	newM, _ = m.Update(socketMsg(Msg{Type: "relaxsettled", ID: 44, Status: access.Denied}))
	m = newM.(model)

	newM, _ = m.Update(socketMsg(Msg{Type: "relaxrequest", ID: 45, RelaxHost: "api.slack.com"}))
	m = newM.(model)
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	m = newM.(model)
	if !m.asking {
		t.Error("expected asking state")
	}
	for _, r := range "何のエンドポイント?" {
		newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = newM.(model)
	}
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "relaxdecide" || out.Status != access.Question || out.Question != "何のエンドポイント?" || out.ID != 45 {
			t.Errorf("expected question relaxation, got %+v", out)
		}
	default:
		t.Fatal("expected question relaxation on outChan")
	}
}

func TestTUIModelTabSwitching(t *testing.T) {
	m := newModel("test.sock")
	if m.activeTab != tabPending {
		t.Errorf("initial tab = %d, want tabPending", m.activeTab)
	}

	// Tab キーで tabLogs へ
	newM, _ := m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = newM.(model)
	if m.activeTab != tabLogs {
		t.Errorf("after tab = %d, want tabLogs", m.activeTab)
	}

	// Tab キーで tabHistory へ
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = newM.(model)
	if m.activeTab != tabHistory {
		t.Errorf("after tab = %d, want tabHistory", m.activeTab)
	}

	// Tab キーで tabPending へ一巡
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyTab})
	m = newM.(model)
	if m.activeTab != tabPending {
		t.Errorf("after tab = %d, want tabPending", m.activeTab)
	}

	// Shift+Tab で tabHistory へ逆順
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
	m = newM.(model)
	if m.activeTab != tabHistory {
		t.Errorf("after shift+tab = %d, want tabHistory", m.activeTab)
	}

	// 数字キー 1 で tabPending へジャンプ
	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}})
	m = newM.(model)
	if m.activeTab != tabPending {
		t.Errorf("after '1' = %d, want tabPending", m.activeTab)
	}
}

func TestTUIModelView(t *testing.T) {
	m := newModel("test.sock")
	// 初期化前
	if view := m.View(); !strings.Contains(view, "初期化中") {
		t.Errorf("unready view = %q", view)
	}

	// WindowSizeMsg でリサイズ
	newM, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = newM.(model)

	// 1. 空の承認待ちタブ
	view := m.View()
	if !strings.Contains(view, "承認待ち") || !strings.Contains(view, "承認待ちの申請はありません") {
		t.Errorf("empty pending view unexpected: %q", view)
	}

	// 2. 申請あり
	newM, _ = m.Update(socketMsg(Msg{Type: "request", ID: 1, Domains: []string{"example.com"}, Reason: "fetch"}))
	m = newM.(model)
	view = m.View()
	if !strings.Contains(view, "ドメイン接続申請 #1") || !strings.Contains(view, "example.com") {
		t.Errorf("pending view unexpected: %q", view)
	}

	// 3. ログタブ
	newM, _ = m.Update(socketMsg(Msg{Type: "log", Text: "DNS で拒否: test.org"}))
	m = newM.(model)
	m.activeTab = tabLogs
	view = m.View()
	if !strings.Contains(view, "DNS で拒否: test.org") {
		t.Errorf("logs view unexpected: %q", view)
	}

	// 4. 履歴タブ
	newM, _ = m.Update(socketMsg(Msg{Type: "settled", ID: 1, Status: access.Approved, Kind: access.Once}))
	m = newM.(model)
	m.activeTab = tabHistory
	view = m.View()
	if !strings.Contains(view, "決着履歴") || !strings.Contains(view, "example.com") {
		t.Errorf("history view unexpected: %q", view)
	}

	// 5. 終了確認モーダル
	m.quiting = true
	view = m.View()
	if !strings.Contains(view, "VM を破棄して終了しますか?") {
		t.Errorf("quit modal view unexpected: %q", view)
	}
}

func TestTUIModelMouseTabSwitching(t *testing.T) {
	m := newModel("test.sock")
	newM, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = newM.(model)

	if m.activeTab != tabPending {
		t.Fatalf("expected initial tab tabPending, got %d", m.activeTab)
	}

	// タブ2 (ログ) の位置 (X: 40, Y: 0) をクリック
	newM, _ = m.Update(tea.MouseMsg{X: 40, Y: 0, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(model)
	if m.activeTab != tabLogs {
		t.Fatalf("expected tabLogs after click, got %d", m.activeTab)
	}

	// タブ3 (履歴) の位置 (X: 52, Y: 0) をクリック
	newM, _ = m.Update(tea.MouseMsg{X: 52, Y: 0, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(model)
	if m.activeTab != tabHistory {
		t.Fatalf("expected tabHistory after click, got %d", m.activeTab)
	}

	// タブ1 (承認待ち) の位置 (X: 28, Y: 0) をクリック
	newM, _ = m.Update(tea.MouseMsg{X: 28, Y: 0, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(model)
	if m.activeTab != tabPending {
		t.Fatalf("expected tabPending after click, got %d", m.activeTab)
	}
}

func TestTUIModelMouseDecisions(t *testing.T) {
	m := newModel("test.sock")
	newM, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = newM.(model)

	// 1. request 申請に対するマウスクリック ([1] 今回のみ)
	newM, _ = m.Update(socketMsg(Msg{Type: "request", ID: 10, Domains: []string{"example.com"}}))
	m = newM.(model)

	newM, _ = m.Update(tea.MouseMsg{X: 10, Y: 5, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "decide" || out.Kind != access.Once {
			t.Errorf("expected decide Once on mouse click, got %+v", out)
		}
	default:
		t.Fatal("expected decide on outChan after mouse click")
	}

	// 決着
	newM, _ = m.Update(socketMsg(Msg{Type: "settled", ID: 10, Status: access.Approved, Kind: access.Once}))
	m = newM.(model)

	// 2. clip 要求に対するマウスクリック ([y] コピー許可)
	newM, _ = m.Update(socketMsg(Msg{Type: "clip", ID: 11, Text: "clip test"}))
	m = newM.(model)

	newM, _ = m.Update(tea.MouseMsg{X: 10, Y: 5, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "clipdecide" || out.Status != access.Approved {
			t.Errorf("expected clipdecide Approved on mouse click, got %+v", out)
		}
	default:
		t.Fatal("expected clipdecide on outChan after mouse click")
	}

	// clip 決着
	newM, _ = m.Update(socketMsg(Msg{Type: "clipsettled", ID: 11, Status: access.Approved}))
	m = newM.(model)

	// 3. batchrequest 要求に対するマウスクリック ([y] 承認して取得 / [n] 拒否)
	newM, _ = m.Update(socketMsg(Msg{
		Type:           "batchrequest",
		ID:             12,
		BatchEcosystem: "pypi",
		BatchRevision:  1,
		BatchItems:     []BatchItem{{Ecosystem: "pypi", Name: "jupyterlab", Version: "4.6.4"}},
	}))
	m = newM.(model)

	// [y] 承認して取得 (左端)
	newM, _ = m.Update(tea.MouseMsg{X: 10, Y: 5, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "batchdecide" || out.Status != access.Approved || out.Kind != access.Once {
			t.Errorf("expected batchdecide Approved on mouse click, got %+v", out)
		}
	default:
		t.Fatal("expected batchdecide on outChan after mouse click")
	}

	newM, _ = m.Update(socketMsg(Msg{Type: "batchsettled", ID: 12, Status: access.Approved, Kind: access.Once}))
	m = newM.(model)

	// [s] この run 中まとめて許可 (中央)
	newM, _ = m.Update(socketMsg(Msg{
		Type:           "batchrequest",
		ID:             13,
		BatchEcosystem: "cargo",
		BatchRevision:  1,
		BatchItems:     []BatchItem{{Ecosystem: "cargo", Name: "serde", Version: "1.0.197"}},
	}))
	m = newM.(model)
	newM, _ = m.Update(tea.MouseMsg{X: 30, Y: 5, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "batchdecide" || out.Status != access.Approved || out.Kind != access.Session {
			t.Errorf("expected batchdecide Session on mouse click, got %+v", out)
		}
	default:
		t.Fatal("expected batchdecide on outChan after mouse click")
	}

	newM, _ = m.Update(socketMsg(Msg{Type: "batchsettled", ID: 13, Status: access.Approved, Kind: access.Session}))
	m = newM.(model)

	// [n] 拒否 (右端)
	newM, _ = m.Update(socketMsg(Msg{
		Type:           "batchrequest",
		ID:             14,
		BatchEcosystem: "pypi",
		BatchRevision:  1,
		BatchItems:     []BatchItem{{Ecosystem: "pypi", Name: "jupyterlab", Version: "4.6.4"}},
	}))
	m = newM.(model)
	newM, _ = m.Update(tea.MouseMsg{X: 70, Y: 5, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "batchdecide" || out.Status != access.Denied {
			t.Errorf("expected batchdecide Denied on mouse click, got %+v", out)
		}
	default:
		t.Fatal("expected batchdecide Denied on outChan after mouse click")
	}

	newM, _ = m.Update(socketMsg(Msg{Type: "batchsettled", ID: 14, Status: access.Denied}))
	m = newM.(model)
}

func TestTUIModelMouseScrollAndModals(t *testing.T) {
	m := newModel("test.sock")
	newM, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = newM.(model)

	// ログタブに切り替えてスクロール
	m.activeTab = tabLogs
	newM, _ = m.Update(tea.MouseMsg{Button: tea.MouseButtonWheelUp})
	m = newM.(model)
	if m.logAutoScroll {
		t.Error("expected logAutoScroll=false after wheel up")
	}

	// フッターで [?] ヘルプをクリック (X: 80, Y: 23)
	newM, _ = m.Update(tea.MouseMsg{X: 80, Y: 23, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(model)
	if !m.showHelp {
		t.Error("expected showHelp=true after clicking help in footer")
	}

	// 画面クリックでヘルプを閉じる
	newM, _ = m.Update(tea.MouseMsg{X: 50, Y: 10, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(model)
	if m.showHelp {
		t.Error("expected showHelp=false after clicking screen")
	}

	// フッターで [Q] 終了をクリック (X: 95, Y: 23)
	newM, _ = m.Update(tea.MouseMsg{X: 95, Y: 23, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(model)
	if !m.quiting {
		t.Error("expected quiting=true after clicking quit in footer")
	}

	// キャンセル (右半分をクリック)
	newM, _ = m.Update(tea.MouseMsg{X: 80, Y: 10, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
	m = newM.(model)
	if m.quiting {
		t.Error("expected quiting=false after clicking cancel on quit modal")
	}
}

func TestTUIModelMouseHoverMarking(t *testing.T) {
	m := newModel("test.sock")
	newM, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = newM.(model)

	// 1. ヘッダー タブ2 (ログ) にマウスホバー (X: 40, Y: 0)
	newM, _ = m.Update(tea.MouseMsg{X: 40, Y: 0, Action: tea.MouseActionMotion})
	m = newM.(model)
	if m.mouseX != 40 || m.mouseY != 0 || !m.mouseIn {
		t.Errorf("expected mouse coords (40, 0, true), got (%d, %d, %v)", m.mouseX, m.mouseY, m.mouseIn)
	}
	view := m.View()
	// 非アクティブタブ2のホバーハイライト (styleInactiveTabHover の背景色が適用されていること)
	hoverTab2 := styleInactiveTabHover.Render("2: ログ")
	if !strings.Contains(view, hoverTab2) {
		t.Errorf("expected tab 2 to have hover background marking, view does not contain expected snippet")
	}

	// 2. 申請カードのアクションボタン ([1] 今回のみ) にマウスホバー (X: 10, Y: 5)
	newM, _ = m.Update(socketMsg(Msg{Type: "request", ID: 10, Domains: []string{"example.com"}}))
	m = newM.(model)
	newM, _ = m.Update(tea.MouseMsg{X: 10, Y: 5, Action: tea.MouseActionMotion})
	m = newM.(model)
	view = m.View()
	hoverBtn1 := styleBtnHoverSuccess.Render("[1] 今回のみ (5分)")
	if !strings.Contains(view, hoverBtn1) {
		t.Errorf("expected action button [1] to have hover success background marking")
	}

	// 3. フッターの [Q] 終了ボタンにマウスホバー (X: 95, Y: 23)
	newM, _ = m.Update(tea.MouseMsg{X: 95, Y: 23, Action: tea.MouseActionMotion})
	m = newM.(model)
	view = m.View()
	hoverQuit := styleBtnHoverDanger.Render("[Q] 終了")
	if !strings.Contains(view, hoverQuit) {
		t.Errorf("expected footer [Q] button to have hover danger background marking")
	}
}

func TestTUIModelViewExactDimensions(t *testing.T) {
	sizes := []struct {
		w, h int
	}{
		{40, 8},
		{60, 10},
		{80, 15},
		{100, 24},
		{160, 40},
	}

	for _, s := range sizes {
		m := newModel("test.sock")
		newM, cmd := m.Update(tea.WindowSizeMsg{Width: s.w, Height: s.h})
		m = newM.(model)
		if cmd == nil {
			t.Errorf("expected WindowSizeMsg to return tea.ClearScreen cmd")
		}

		// 申請なし状態の View 行数検証
		v := m.View()
		lines := strings.Split(v, "\n")
		if len(lines) != s.h {
			t.Errorf("size (%d, %d): expected %d lines, got %d", s.w, s.h, s.h, len(lines))
		}

		// 申請あり状態の View 行数検証
		newM, _ = m.Update(socketMsg(Msg{Type: "request", ID: 1, Domains: []string{"test.com"}}))
		m = newM.(model)
		v = m.View()
		lines = strings.Split(v, "\n")
		if len(lines) != s.h {
			t.Errorf("size (%d, %d) with request: expected %d lines, got %d", s.w, s.h, s.h, len(lines))
		}

		// モーダル表示時の View 行数検証
		m.quiting = true
		v = m.View()
		lines = strings.Split(v, "\n")
		if len(lines) != s.h {
			t.Errorf("size (%d, %d) with quit modal: expected %d lines, got %d", s.w, s.h, s.h, len(lines))
		}
	}
}

func TestRequestMsg(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	r := &access.Request{
		ID:      7,
		Domains: []string{"example.com", "api.example.com"},
		Reason:  "テスト",
		Created: created,
	}
	config := &Server{decisionTimeout: access.DecisionTimeout}
	msg := config.requestMsg(r)
	if msg.Type != "request" || msg.ID != 7 || len(msg.Domains) != 2 || msg.Reason != "テスト" {
		t.Fatalf("requestMsg = %+v", msg)
	}
	want := created.Add(access.DecisionTimeout).Format("15:04:05")
	if msg.Deadline != want {
		t.Fatalf("Deadline = %q, want %q", msg.Deadline, want)
	}
	if wantUnix := created.Add(access.DecisionTimeout).Unix(); msg.DeadlineUnix != wantUnix {
		t.Fatalf("DeadlineUnix = %d, want %d", msg.DeadlineUnix, wantUnix)
	}
}

// TestConsoleCustomDecisionTimeout は構築時に渡したタイムアウトがメッセージの
// 期限と実際の待機タイマーに使われることを確かめる。
func TestConsoleCustomDecisionTimeout(t *testing.T) {
	const custom = 2 * time.Minute
	sock := filepath.Join(t.TempDir(), "console-custom.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock, WithDecisionTimeout(custom))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if s.decisionTimeout != custom {
		t.Fatalf("decisionTimeout = %s, want %s", s.decisionTimeout, custom)
	}

	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	msg := s.requestMsg(&access.Request{ID: 1, Domains: []string{"example.com"}, Reason: "x", Created: created})
	want := created.Add(custom)
	if msg.Deadline != want.Format("15:04:05") || msg.DeadlineUnix != want.Unix() {
		t.Fatalf("Deadline = %q (%d), want %q (%d)", msg.Deadline, msg.DeadlineUnix, want.Format("15:04:05"), want.Unix())
	}

	// AskPR は既定の 10 分ではなくサーバーの設定値で時間切れになり、
	// エラーにタイムアウトの数値を出さない (テストでは待ち時間を短縮する)。
	const fast = 80 * time.Millisecond
	s.decisionTimeout = fast
	start := time.Now()
	err = s.AskPR(PRInfo{Branch: "feat/x", Base: "main", Title: "t"})
	if err == nil {
		t.Fatal("無応答なのに AskPR が成功した")
	}
	if strings.Contains(err.Error(), fast.String()) || strings.Contains(err.Error(), custom.String()) {
		t.Fatalf("エラーに設定したタイムアウトが露出している: %v", err)
	}
	if !strings.Contains(err.Error(), "時間切れ") {
		t.Fatalf("時間切れのエラーになっていない: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("AskPR が設定したタイムアウトで返らなかった: %s", elapsed)
	}
}

func TestConsoleDecisionTimeoutOptionRejectsOutOfRange(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console-invalid.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []time.Duration{0, -time.Second, 30 * time.Second, 25 * time.Hour} {
		s, err := NewServer(m, sock, WithDecisionTimeout(bad))
		if err != nil {
			t.Fatal(err)
		}
		if got := s.decisionTimeout; got != access.DecisionTimeout {
			t.Errorf("WithDecisionTimeout(%s) が範囲外なのに反映された: %s", bad, got)
		}
		s.Close()
	}
}

// TestSanitizeBidiControls は、書字方向を入れ替える制御文字 (U+061C を含む) が
// エスケープされることを確かめる。
func TestSanitizeBidiControls(t *testing.T) {
	in := "a\u061Cb\u202Ec\u200Fd\u2066e"
	got := Sanitize(in)
	for _, raw := range []string{"\u061C", "\u202E", "\u200F", "\u2066"} {
		if strings.ContainsRune(got, []rune(raw)[0]) {
			t.Fatalf("Sanitize に生の制御文字が残る: %q", got)
		}
	}
	for _, want := range []string{"\\u061c", "\\u202e", "\\u200f", "\\u2066"} {
		if !strings.Contains(got, want) {
			t.Errorf("Sanitize に %s が無い: %q", want, got)
		}
	}
}

// TestAskBatchDownloadRejectsStaleRevision は、合流で一覧が更新された後に
// 古い版の承認が届いても決着しないことを確かめる。
func TestAskBatchDownloadRejectsStaleRevision(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console-batch-revision.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	if err := enc.Encode(Msg{Type: "ui"}); err != nil {
		t.Fatal(err)
	}

	type answer struct {
		kind access.Kind
		err  error
	}
	start := func(name string) chan answer {
		ch := make(chan answer, 1)
		go func() {
			kind, err := s.AskBatchDownload(BatchDownloadInfo{
				Ecosystem: "npm",
				Items:     []BatchItem{{Ecosystem: "npm", Name: name}},
			})
			ch <- answer{kind: kind, err: err}
		}()
		return ch
	}
	read := func() Msg {
		for {
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			var msg Msg
			if err := dec.Decode(&msg); err != nil {
				t.Fatal(err)
			}
			if msg.Type == "batchrequest" {
				return msg
			}
		}
	}

	firstCh := start("pkg-a")
	first := read()
	secondCh := start("pkg-b")
	merged := read()
	for merged.ID == first.ID && merged.BatchRevision <= first.BatchRevision {
		merged = read()
	}
	if merged.ID != first.ID || merged.BatchRevision <= first.BatchRevision {
		t.Fatalf("合流で版が進んでいない: first=%+v merged=%+v", first, merged)
	}

	// 1 枚目を見た時点の版で承認する。合流後の内容は通してはならない。
	if err := enc.Encode(Msg{
		Type: "batchdecide", ID: first.ID, Status: access.Approved,
		Kind: access.Once, BatchRevision: first.BatchRevision,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-firstCh:
		t.Fatal("古い版の承認で決着した")
	case <-secondCh:
		t.Fatal("古い版の承認で後着項目まで決着した")
	case <-time.After(200 * time.Millisecond):
	}

	// 最新の版なら決着する。
	if err := enc.Encode(Msg{
		Type: "batchdecide", ID: merged.ID, Status: access.Approved,
		Kind: access.Once, BatchRevision: merged.BatchRevision,
	}); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []chan answer{firstCh, secondCh} {
		select {
		case ans := <-ch:
			if ans.err != nil {
				t.Fatalf("承認期待だが got %v", ans.err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("最新の版で決着しない")
		}
	}
}

// TestAskBatchDownloadMetadata は、メタデータ参照の許可が run 単位の Session として
// 返り、パッケージ項目を持たないことを確かめる。
func TestAskBatchDownloadMetadata(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console-batch-metadata.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	if err := enc.Encode(Msg{Type: "ui"}); err != nil {
		t.Fatal(err)
	}

	resCh := make(chan error, 1)
	var kind access.Kind
	go func() {
		k, err := s.AskBatchDownload(BatchDownloadInfo{Metadata: true, Ecosystem: "npm"})
		kind = k
		resCh <- err
	}()
	var req Msg
	for {
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		if err := dec.Decode(&req); err != nil {
			t.Fatal(err)
		}
		if req.Type == "batchrequest" {
			break
		}
	}
	if !req.BatchMetadata || req.BatchEcosystem != "npm" || len(req.BatchItems) != 0 {
		t.Fatalf("メタデータ要求の内容が違う: %+v", req)
	}
	if err := enc.Encode(Msg{Type: "batchdecide", ID: req.ID, Status: access.Approved, Kind: access.Once, BatchRevision: req.BatchRevision}); err != nil {
		t.Fatal(err)
	}
	if err := <-resCh; err != nil {
		t.Fatalf("承認期待だが got %v", err)
	}
	if kind != access.Session {
		t.Fatalf("メタデータ参照は Session で返るべき: %q", kind)
	}
}

// TestAskBatchDownloadSplitsReviewBatches は、11 件以上の要求が 1 枚 10 件までに
// 分かれ、1 枚ずつ判断できることを確かめる。
func TestAskBatchDownloadSplitsReviewBatches(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "console-batch-split.sock")
	m, err := access.NewManager(noApply{}, filepath.Join(t.TempDir(), "always.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(m, sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	enc, dec := json.NewEncoder(c), json.NewDecoder(c)
	if err := enc.Encode(Msg{Type: "ui"}); err != nil {
		t.Fatal(err)
	}

	items := make([]BatchItem, 11)
	for i := range items {
		items[i] = BatchItem{Ecosystem: "npm", Name: fmt.Sprintf("pkg-%02d", i)}
	}
	resCh := make(chan error, 1)
	var kind access.Kind
	go func() {
		k, err := s.AskBatchDownload(BatchDownloadInfo{Ecosystem: "npm", Items: items})
		kind = k
		resCh <- err
	}()

	read := func() Msg {
		for {
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			var msg Msg
			if err := dec.Decode(&msg); err != nil {
				t.Fatal(err)
			}
			if msg.Type == "batchrequest" {
				return msg
			}
		}
	}
	first := read()
	if len(first.BatchItems) != maxBatchReview {
		t.Fatalf("1 枚目の件数が違う: %d", len(first.BatchItems))
	}
	if err := enc.Encode(Msg{Type: "batchdecide", ID: first.ID, Status: access.Approved, Kind: access.Once, BatchRevision: first.BatchRevision}); err != nil {
		t.Fatal(err)
	}
	second := read()
	for second.ID == first.ID {
		// 登録直後の pending 送信と broadcast が重なると同じ要求が 2 回届く。
		second = read()
	}
	if len(second.BatchItems) != 1 {
		t.Fatalf("2 枚目の件数が違う: %d", len(second.BatchItems))
	}
	if err := enc.Encode(Msg{Type: "batchdecide", ID: second.ID, Status: access.Approved, Kind: access.Once, BatchRevision: second.BatchRevision}); err != nil {
		t.Fatal(err)
	}
	if err := <-resCh; err != nil {
		t.Fatalf("承認期待だが got %v", err)
	}
	if kind != access.Once {
		t.Fatalf("Once で返るべき: %q", kind)
	}
}

// TestTUIModelBatchMetadata は、メタデータ参照の専用カードとショートカットを
// 確かめる。
func TestTUIModelBatchMetadata(t *testing.T) {
	m := newModel("test.sock")
	newM, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 24})
	m = newM.(model)

	newM, _ = m.Update(socketMsg(Msg{
		Type:           "batchrequest",
		ID:             1,
		BatchEcosystem: "npm",
		BatchMetadata:  true,
		BatchRevision:  1,
	}))
	m = newM.(model)
	if view := m.View(); !strings.Contains(view, "メタデータ参照の承認") {
		t.Fatalf("メタデータ参照のカードが出ていない: %s", view)
	}

	newM, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	m = newM.(model)
	select {
	case out := <-m.outChan:
		if out.Type != "batchdecide" || out.Status != access.Approved || out.Kind != access.Session || out.BatchRevision != 1 {
			t.Errorf("expected metadata batchdecide Session rev=1, got %+v", out)
		}
	default:
		t.Fatal("expected batchdecide on outChan")
	}
}
